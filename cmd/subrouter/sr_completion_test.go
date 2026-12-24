package main

// Tab completion (PATCHES §136): `sr completion zsh|bash` prints a shim, and
// the hidden `sr __complete <words…>` answers it from the dispatch's own
// tables, behind the filters "did you mean" uses. It must be boring: no
// prompt, no file, no daemon start, no Keychain, nothing on stderr, exit 0.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// complete is what `sr __complete <words…>` prints, one candidate a line.
func (m *grammarMachine) complete(words ...string) []string {
	m.t.Helper()
	out, err := m.run("sr", append([]string{"__complete"}, words...)...)
	if err != nil {
		m.t.Fatalf("sr __complete %q: %v\n%s", words, err, out)
	}
	return strings.Fields(out)
}

// The script is for the program typed: it registers for that name and asks
// that name's __complete, and it is the whole output.
func TestCompletionPrintsAScriptForTheProgramTyped(t *testing.T) {
	for _, tc := range []struct {
		program, shell string
		want           []string
	}{
		{"sr", "zsh", []string{"#compdef sr\ncompdef _sr sr\n", `sr __complete "${(@Q)words[2,CURRENT]}"`, "\n  _sr \"$@\"\n"}},
		{"sr", "bash", []string{"\n_sr() {\n", `< <(sr __complete "${COMP_WORDS[@]:1:COMP_CWORD}"`, "\ncomplete -F _sr sr\n"}},
		{"subrouter", "zsh", []string{"#compdef subrouter\ncompdef _subrouter subrouter\n", `subrouter __complete "${(@Q)words[2,CURRENT]}"`}},
		{"subrouter", "bash", []string{`< <(subrouter __complete "${COMP_WORDS[@]:1:COMP_CWORD}"`, "\ncomplete -F _subrouter subrouter\n"}},
	} {
		t.Run(tc.program+" "+tc.shell, func(t *testing.T) {
			m := newGrammarMachine(t, false)
			out, err := m.run(tc.program, "completion", tc.shell)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("the script lacks %q:\n%s", want, out)
				}
			}
			if tc.program == "subrouter" && (strings.Contains(out, "sr __complete") || strings.Contains(out, "_sr")) {
				t.Errorf("subrouter's script names sr:\n%s", out)
			}
			if first := strings.SplitN(out, "\n", 2)[0]; !strings.HasPrefix(first, "#") {
				t.Errorf("the output does not start with the script: %q", first)
			}
			m.requireDaemonUntouched()
		})
	}
}

// `sr completion` with no shell, another word or more words is a usage error
// that names the two shells, and prints nothing else.
func TestCompletionWithoutOneOfItsShellsIsAUsageError(t *testing.T) {
	m := newGrammarMachine(t, false)
	for _, tc := range []struct {
		program string
		args    []string
	}{
		{"sr", nil},
		{"sr", []string{"fish"}},
		{"sr", []string{"zsh", "bash"}},
		{"sr", []string{"Zsh"}},
		{"subrouter", nil},
		{"subrouter", []string{"powershell"}},
	} {
		out, err := m.run(tc.program, append([]string{"completion"}, tc.args...)...)
		if want := "usage: " + tc.program + " completion zsh|bash"; err == nil || err.Error() != want || out != "" {
			t.Errorf("%s completion %q: %v, printed %q; want the error %q and nothing printed", tc.program, tc.args, err, out, want)
		}
	}
	out, err := m.run("sr", "completion", "--help")
	if err != nil || out != "usage: sr completion zsh|bash\n" {
		t.Errorf("sr completion --help: %v\n%q", err, out)
	}
}

// A mistyped `completion` is answered as every other mistyped command is,
// under the programs that have it; `cx` does not dispatch it, so it is not
// offered there.
func TestMistypedCompletionNamesIt(t *testing.T) {
	m := newGrammarMachine(t, false)
	for _, program := range []string{"sr", "subrouter"} {
		_, err := m.run(program, "completoin", "zsh")
		if want := `unknown command "completoin". Did you mean: ` + program + ` completion`; err == nil || err.Error() != want {
			t.Errorf("%s completoin zsh: %v\nwant %s", program, err, want)
		}
	}
	if _, err := m.runCX("completoin"); err == nil || strings.Contains(err.Error(), "Did you mean") {
		t.Errorf("cx completoin: %v", err)
	}
}

// `sr codex completion` is the real Codex CLI's own command, as before.
func TestCodexCompletionStaysTheRealCodexCLIs(t *testing.T) {
	m := newGrammarMachine(t, false)
	if out, err := m.run("sr", "codex", "completion", "zsh"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	runs := m.codexInvocations()
	if len(runs) != 1 || !strings.Contains(runs[0], "completion zsh") {
		t.Fatalf("the real Codex CLI did not get `completion zsh`: %v", runs)
	}
}

// Each shell that is here accepts its script. Nothing runs it: the Go tests
// never drive a shell's completion machinery.
func TestCompletionScriptsParse(t *testing.T) {
	m := newGrammarMachine(t, false)
	for _, shell := range []string{"bash", "zsh"} {
		t.Run(shell, func(t *testing.T) {
			path, err := exec.LookPath(shell)
			if err != nil {
				t.Skipf("no %s here", shell)
			}
			script, runErr := m.run("sr", "completion", shell)
			if runErr != nil {
				t.Fatal(runErr)
			}
			file := filepath.Join(t.TempDir(), "_sr")
			if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(path, "-n", file).CombinedOutput(); err != nil {
				t.Fatalf("%s -n refuses the script: %v\n%s\n%s", shell, err, out, script)
			}
		})
	}
}

// completionMachine is a machine holding Claude profiles work and personal,
// a Codex account whose stored key is not its email (PATCHES §87), and a
// daemon that serves one more of each, with servers box and home when keyed.
func completionMachine(t *testing.T, keyed bool) *grammarMachine {
	t.Helper()
	var m *grammarMachine
	if keyed {
		m = newGrammarMachine(t, true, "box", "home")
	} else {
		m = newGrammarMachine(t, false)
	}
	m.addSetupTokenProfile("work")
	m.addSetupTokenProfile("personal")
	if err := accounts.DefaultCodexStore().SaveStored(accounts.StoredCodexAccount{
		Email: "codex-owner-0123456789abcdef", Provider: accounts.ProviderCodex,
		Auth: testCodexAuth("alice@example.com", "acct-alice"),
	}); err != nil {
		t.Fatal(err)
	}
	m.daemon.plant("daemon-only")
	m.daemon.plantCodex(t, "codex-owner-fedcba9876543210", "bob@example.com")
	return m
}

var (
	claudeNamesHere = []string{"daemon-only", "personal", "work"}
	codexNamesHere  = []string{"alice@example.com", "bob@example.com"}
	serverNamesHere = []string{"box", "home"}
)

// Each position offers what the command typed takes there, by the name the
// command takes, filtered by the word being completed; a position it does not
// know offers nothing.
func TestCompleteOffersWhatEachPositionTakes(t *testing.T) {
	keyed := completionMachine(t, true)
	for _, tc := range []struct {
		words []string
		want  []string
	}{
		{[]string{"stat"}, []string{"status"}},
		{[]string{"comp"}, []string{"completion"}},
		{[]string{"completion", ""}, []string{"bash", "zsh"}},
		{[]string{"completion", "z"}, []string{"zsh"}},
		{[]string{"claude", "mo"}, []string{"move"}},
		{[]string{"claude", "re"}, []string{"remove", "rename", "reset"}},
		{[]string{"codex", "re"}, []string{"remove", "reset"}},
		{[]string{"codex", "isolation"}, []string{"isolation-check"}},
		{[]string{"add", ""}, []string{"claude", "codex", "grok"}},
		{[]string{"addr", ""}, []string{"claude"}},
		{[]string{"agent", ""}, []string{"claude", "codex", "list", "resume", "stop", "wait"}},
		// Claude profiles, this machine's and its daemon's.
		{[]string{"claude", "remove", ""}, claudeNamesHere},
		{[]string{"claude", "rm", "w"}, []string{"work"}},
		{[]string{"claude", "addr", ""}, claudeNamesHere},
		{[]string{"claude", "add", "p"}, []string{"personal"}},
		{[]string{"add", "claude", ""}, claudeNamesHere},
		{[]string{"addr", "claude", ""}, claudeNamesHere},
		{[]string{"claude", "reset", "d"}, []string{"daemon-only"}},
		{[]string{"claude", "env", ""}, claudeNamesHere},
		{[]string{"claude", "rename", ""}, claudeNamesHere},
		{[]string{"claude", "move", ""}, claudeNamesHere},
		{[]string{"remove", "claude", "p"}, []string{"personal"}},
		// Codex accounts, by login email.
		{[]string{"remove", ""}, codexNamesHere},
		{[]string{"codex", "remove", ""}, codexNamesHere},
		{[]string{"switch", "b"}, []string{"bob@example.com"}},
		{[]string{"g", ""}, codexNamesHere},
		{[]string{"codex", "add", ""}, codexNamesHere},
		{[]string{"add", "codex", "a"}, []string{"alice@example.com"}},
		{[]string{"codex", "addr", ""}, codexNamesHere},
		{[]string{"codex", "add", "--email", ""}, codexNamesHere},
		{[]string{"codex", "reset", ""}, codexNamesHere},
		{[]string{"reset", "codex", ""}, codexNamesHere},
		{[]string{"remove", "codex-owner"}, nil},
		// Servers, after --server and in the server slot of move and push.
		{[]string{"claude", "move", "work", ""}, serverNamesHere},
		{[]string{"claude", "push", "work", "h"}, []string{"home"}},
		{[]string{"claude", "remove", "work", "--server", ""}, serverNamesHere},
		{[]string{"codex", "reset", "--server", "b"}, []string{"box"}},
		{[]string{"tenant", "list", "--server", ""}, serverNamesHere},
		// Options.
		{[]string{"codex", "add", "--"}, []string{"--device-auth", "--email"}},
		{[]string{"codex", "add", "--email", "alice@example.com", "--"}, []string{"--device-auth"}},
		{[]string{"claude", "addr", "--"}, []string{"--new"}},
		{[]string{"add", "claude", "work", "--"}, []string{"--new", "--oauth", "--setup-token", "--token"}},
		{[]string{"claude", "remove", "work", "--"}, []string{"--server"}},
		// Nothing: no argument there, no such slot, a server's names unknown
		// here, a spelling the dispatch refuses.
		{[]string{"list", ""}, nil},
		{[]string{"remove", "alice@example.com", ""}, nil},
		{[]string{"claude", "rename", "work", ""}, nil},
		{[]string{"claude", "remove", "--server", "box", ""}, nil},
		{[]string{"codex", "add", "--token", ""}, nil},
		{[]string{"codex", "remove", "claude", ""}, nil},
		{[]string{"claude", "remove", "codex", "w"}, nil},
		{[]string{"zzzz", ""}, nil},
	} {
		if got := keyed.complete(tc.words...); !slices.Equal(got, tc.want) {
			t.Errorf("keyed sr __complete %q = %q, want %q", tc.words, got, tc.want)
		}
	}
}

// A completion offers nothing where the dispatch takes no such word, and no
// option the parser refuses (PATCHES §136): after `--`, every word is the
// launched CLI's; after a launcher option that takes a value (codex -m, claude
// --account), the word is that value; the command word and a Claude verb are
// matched as typed, as the dispatch matches them, while a Codex account word
// is not; an option typed as --opt=value is typed; and --email beside a
// positional email, or --oauth beside --token, is refused by the parser.
func TestCompleteOffersOnlyWhatTheDispatchTakes(t *testing.T) {
	keyed := completionMachine(t, true)
	for _, tc := range []struct {
		words []string
		want  []string
	}{
		// After --, and after a launcher option.
		{[]string{"codex", "--", "li"}, nil},
		{[]string{"codex", "--", ""}, nil},
		{[]string{"codex", "--", "remove", ""}, nil},
		{[]string{"claude", "--", "remove", ""}, nil},
		{[]string{"codex", "-m", ""}, nil},
		{[]string{"codex", "--account", ""}, nil},
		{[]string{"claude", "--account", ""}, nil},
		{[]string{"codex", "--oss", "li"}, nil},
		{[]string{"codex", "-m", "o3", "li"}, nil},
		// Case, as the dispatch reads it after its fold.
		{[]string{"CLAUDE", "REMOVE", ""}, nil},
		{[]string{"claude", "REMOVE", ""}, nil},
		{[]string{"claude", "Addr", ""}, nil},
		{[]string{"CODEX", "re"}, nil},
		{[]string{"CODEX", "reset", ""}, nil},
		{[]string{"Completion", ""}, nil},
		{[]string{"REMOVE", ""}, nil},
		{[]string{"codex", "Reset", ""}, codexNamesHere},
		{[]string{"Remove", "codex", ""}, codexNamesHere},
		{[]string{"ADD", "Claude", "w"}, []string{"work"}},
		// Options already typed, and options the parser refuses beside them.
		{[]string{"claude", "remove", "work", "--server=box", "--"}, nil},
		{[]string{"add", "codex", "--email=alice@example.com", "--"}, []string{"--device-auth"}},
		{[]string{"codex", "add", "alice@example.com", "--"}, []string{"--device-auth"}},
		{[]string{"codex", "add", "--email", "alice@example.com", ""}, nil},
		{[]string{"claude", "add", "work", "--token", "-", "--"}, []string{"--new", "--setup-token"}},
		{[]string{"claude", "add", "work", "--token=-", "--"}, []string{"--new", "--setup-token"}},
		{[]string{"claude", "add", "work", "--oauth", "--"}, []string{"--new", "--setup-token"}},
		{[]string{"add", "claude", "work", "--new", "--"}, []string{"--oauth", "--setup-token", "--token"}},
		// An add option that takes no value leaves the account slot open.
		{[]string{"codex", "add", "--device-auth", "a"}, []string{"alice@example.com"}},
	} {
		if got := keyed.complete(tc.words...); !slices.Equal(got, tc.want) {
			t.Errorf("keyed sr __complete %q = %q, want %q", tc.words, got, tc.want)
		}
	}

	first := keyed.complete("")
	for _, want := range []string{"add", "claude", "codex", "completion", "remove", "box", "status", "switch"} {
		if !slices.Contains(first, want) {
			t.Errorf("the first word does not offer %q: %q", want, first)
		}
	}
	codexVerbs := keyed.complete("codex", "")
	for _, want := range []string{"add", "list", "remove", "switch", "reset", "isolation-check", "migrate-isolation"} {
		if !slices.Contains(codexVerbs, want) {
			t.Errorf("sr codex does not offer %q: %q", want, codexVerbs)
		}
	}
	// No alias, internal verb or hidden command, and under codex not the
	// real Codex CLI's words.
	for _, tc := range []struct {
		offered, hidden []string
	}{
		{first, []string{"__complete", "ls", "rm", "use", "breadcrumbs", "why"}},
		{codexVerbs, []string{"ls", "rm", "use", "login", "logout", "exec", "completion"}},
		{keyed.complete("claude", ""), []string{"ls", "rm", "use", "upload"}},
	} {
		for _, hidden := range tc.hidden {
			if slices.Contains(tc.offered, hidden) {
				t.Errorf("offered %q: %q", hidden, tc.offered)
			}
		}
	}
}

// Once --new is typed, an account slot offers no name (PATCHES §136): --new
// says the name is a new account, and the names offered are existing ones,
// which it refuses on this machine in any case and, on a browser login, on a
// server. `sr claude addr --new w` offered work, an existing profile.
func TestCompleteOffersNoNameAfterNew(t *testing.T) {
	keyed := completionMachine(t, true)
	keyed.daemon.peerNames = []proxy.PeerAccountName{{Peer: "box", Provider: accounts.ProviderClaude, Name: "boxed"}}
	for _, words := range [][]string{
		{"claude", "addr", "--new", ""},
		{"claude", "addr", "--new", "w"},
		{"claude", "login", "--new", "b"},
		{"claude", "add", "--new", "p"},
		{"add", "claude", "--new", ""},
		{"addr", "claude", "--new", "d"},
	} {
		if got := keyed.complete(words...); len(got) > 0 {
			t.Errorf("keyed sr __complete %q = %q, want nothing", words, got)
		}
	}
	// Without --new the slot offers the names, and after it the other
	// options are still offered.
	for _, tc := range []struct {
		words, want []string
	}{
		{[]string{"claude", "addr", "w"}, []string{"work"}},
		{[]string{"claude", "addr", "b"}, []string{"boxed"}},
		{[]string{"add", "claude", "--new", "--"}, []string{"--oauth", "--setup-token", "--token"}},
	} {
		if got := keyed.complete(tc.words...); !slices.Equal(got, tc.want) {
			t.Errorf("keyed sr __complete %q = %q, want %q", tc.words, got, tc.want)
		}
	}
}

// Under claude or codex, an option before the verb makes the command a
// launch, and completion offers nothing after it (PATCHES §136). The dispatch
// reads `sr claude --new remove` as a launch of Claude Code with those words,
// and refuses `sr codex --email x list` as an account command after Codex's
// own options. Completion offered the verbs and names there, because --new,
// --token, --email and --server are add options it knows.
func TestCompleteOffersNothingAfterAnOptionBeforeTheVerb(t *testing.T) {
	keyed := completionMachine(t, true)
	for _, words := range [][]string{
		{"claude", "--new", ""},
		{"claude", "--new", "re"},
		{"claude", "--token", "x", ""},
		{"claude", "--oauth", ""},
		{"claude", "--new", "remove", ""},
		{"claude", "--server", ""},
		{"claude", "--server", "box", ""},
		{"codex", "--email", "x", ""},
		{"codex", "--device-auth", "re"},
		{"codex", "--server", "b"},
	} {
		if got := keyed.complete(words...); len(got) > 0 {
			t.Errorf("keyed sr __complete %q = %q, want nothing", words, got)
		}
	}
	// Right after the command word, the verbs are offered.
	for _, tc := range []struct {
		words, want []string
	}{
		{[]string{"claude", "re"}, []string{"remove", "rename", "reset"}},
		{[]string{"codex", "re"}, []string{"remove", "reset"}},
	} {
		if got := keyed.complete(tc.words...); !slices.Equal(got, tc.want) {
			t.Errorf("keyed sr __complete %q = %q, want %q", tc.words, got, tc.want)
		}
	}
}

// On a machine with remote.key, an account slot also offers the names this
// machine's daemon says its peers hold (PATCHES §136), so `sr claude addr
// <TAB>` offers a server's Claude accounts: the owner's typo was a name one
// letter from one a server held. A machine without the key does not ask
// (PATCHES 17), and a daemon from before the route answers 404, which offers
// what this machine holds, as before (TestCompleteOffersWhatEachPositionTakes).
func TestCompleteOffersTheNamesServersHold(t *testing.T) {
	peerNames := []proxy.PeerAccountName{
		{Peer: "box", Provider: accounts.ProviderClaude, Name: "boxed"},
		{Peer: "box", Provider: accounts.ProviderCodex, Name: "carol@example.com"},
		{Peer: "box", Provider: accounts.ProviderClaude, Name: "work"},
	}
	keyed := completionMachine(t, true)
	keyed.daemon.peerNames = peerNames
	for _, tc := range []struct {
		words []string
		want  []string
	}{
		{[]string{"claude", "addr", ""}, []string{"boxed", "daemon-only", "personal", "work"}},
		{[]string{"claude", "remove", "b"}, []string{"boxed"}},
		{[]string{"remove", ""}, []string{"alice@example.com", "bob@example.com", "carol@example.com"}},
		{[]string{"codex", "add", "c"}, []string{"carol@example.com"}},
	} {
		if got := keyed.complete(tc.words...); !slices.Equal(got, tc.want) {
			t.Errorf("keyed sr __complete %q = %q, want %q", tc.words, got, tc.want)
		}
	}
	if !keyed.daemon.sawMethod(http.MethodGet, proxy.PeerAccountNamesPath) {
		t.Error("a keyed completion did not ask the daemon for its peers' names")
	}

	keyless := completionMachine(t, false)
	keyless.daemon.peerNames = peerNames
	if got := keyless.complete("claude", "addr", ""); !slices.Equal(got, claudeNamesHere) {
		t.Errorf("keyless sr __complete claude addr '' = %q, want %q", got, claudeNamesHere)
	}
	if keyless.daemon.sawMethod(http.MethodGet, proxy.PeerAccountNamesPath) {
		t.Error("a keyless completion asked the daemon for its peers' names")
	}
}

// A machine with no remote.key is offered no server, remote command, server
// verb or --server, whatever servers.json holds (PATCHES 17).
func TestCompleteOffersNothingRemoteWithoutTheKey(t *testing.T) {
	m := completionMachine(t, false)
	box := startGrammarBox(t, "home")
	boxesHere(t, config.Box{Name: "home", Address: box.URL, AdminToken: "t"})
	for _, tc := range []struct {
		words []string
		want  []string
	}{
		{[]string{"claude", "mo"}, nil},
		{[]string{"claude", "move", ""}, nil},
		{[]string{"claude", "push", "work", ""}, nil},
		{[]string{"claude", "remove", "work", "--server", ""}, nil},
		{[]string{"claude", "remove", "work", "--"}, nil},
		{[]string{"codex", "reset", "--"}, nil},
		{[]string{"tenant", "list", "--server", ""}, nil},
		{[]string{"claude", "remove", ""}, claudeNamesHere},
		{[]string{"remove", ""}, codexNamesHere},
		{[]string{"completion", ""}, []string{"bash", "zsh"}},
	} {
		if got := m.complete(tc.words...); !slices.Equal(got, tc.want) {
			t.Errorf("keyless sr __complete %q = %q, want %q", tc.words, got, tc.want)
		}
	}
	for _, offered := range [][]string{m.complete(""), m.complete("claude", ""), m.complete("codex", "")} {
		for _, word := range offered {
			for _, remote := range []string{"server", "servers", "remote", "remotes", "tenant", "tenants", "peer", "peers", "move", "push", "home"} {
				if word == remote {
					t.Errorf("keyless machine offered %q: %q", word, offered)
				}
			}
		}
	}
	if seen := box.seen(); len(seen) > 0 {
		t.Fatalf("a completion reached a server: %v", seen)
	}
}

// No help names __complete.
func TestCompleteIsInNoHelp(t *testing.T) {
	newGrammarMachine(t, true, "home")
	for name, text := range map[string]string{
		"sr --help": usageText("sr"), "subrouter --help": usageText("subrouter"),
		"sr help": srHelp, "sr claude help": srClaudeHelp,
	} {
		if strings.Contains(text, "__complete") {
			t.Errorf("%s names __complete", name)
		}
	}
}

// Every option a completion offers is one its command takes.
func TestCompletionOffersOnlyOptionsTheCommandTakes(t *testing.T) {
	unlockRemoteGateForTest(t)
	resetRemoteGateCache()
	t.Cleanup(resetRemoteGateCache)
	withValue := func(option string) []string {
		switch option {
		case "--email":
			return []string{option, "alice@example.com"}
		case "--token":
			return []string{option, "-"}
		case "--server":
			return []string{option, "box"}
		}
		return []string{option}
	}
	for _, flags := range [][]string{codexAddFlags, claudeAddFlags, claudeAddrFlags, serverFlags} {
		if len(flags) == 0 {
			t.Fatal("an option table is empty")
		}
	}
	for _, option := range codexAddFlags {
		if _, _, err := (srRunner{program: "sr"}).parseCodexAddArgs(withValue(option)); err != nil {
			t.Errorf("sr codex add %s: %v", option, err)
		}
	}
	for _, option := range append(append([]string{}, claudeAddFlags...), claudeAddrFlags...) {
		if _, err := parseClaudeAddArgs(append([]string{"work"}, withValue(option)...)); err != nil {
			t.Errorf("sr claude add work %s: %v", option, err)
		}
	}
	for _, option := range serverFlags {
		if _, _, _, err := takeClaudeServerFlag(append([]string{"work"}, withValue(option)...)); err != nil {
			t.Errorf("sr claude remove work %s: %v", option, err)
		}
		for _, provider := range []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex} {
			if _, err := parseProviderResetArgs(provider, append([]string{"work"}, withValue(option)...)); err != nil {
				t.Errorf("sr %s reset work %s: %v", provider, option, err)
			}
		}
	}
	if len(claudeAccountVerbs) == 0 || len(codexAccountArgumentVerbs) == 0 {
		t.Fatal("a verb table is empty")
	}
	for verb, shown := range claudeAccountVerbs {
		if !isClaudeCommandWord(verb) || !isClaudeCommandWord(shown) {
			t.Errorf("claude %s (shown as %s) is no `sr claude` verb", verb, shown)
		}
	}
	for verb := range codexAccountArgumentVerbs {
		if !isDirectSRCommand(verb) {
			t.Errorf("%s is no sr command", verb)
		}
	}
}

// homeSnapshot is every path under root with its size and modification time.
func homeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		snapshot[path] = fmt.Sprintf("%s %s %d", info.Mode(), info.ModTime(), info.Size())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// mainChild runs main() in a child process with argv and returns its
// stdout, stderr and exit status.
func mainChild(t *testing.T, argv ...string) (string, string, int) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^$")
	cmd.Env = append(os.Environ(), "SUBROUTER_TEST_MAIN_CHILD="+string(encoded))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		code = exitErr.ExitCode()
	} else if runErr != nil {
		t.Fatalf("child did not run: %v", runErr)
	}
	return stdout.String(), stderr.String(), code
}

// loggingStubs puts security, launchctl, open, claude and codex first on PATH,
// each recording that it ran, and returns the record.
func loggingStubs(t *testing.T) string {
	t.Helper()
	bin, record := t.TempDir(), filepath.Join(t.TempDir(), "ran.log")
	for _, name := range []string{"security", "launchctl", "open", "claude", "codex"} {
		script := "#!/bin/sh\nprintf '%s %s\\n' " + name + " \"$*\" >> '" + record + "'\nexit 1\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

// __complete through main() itself: candidates on stdout and nothing else,
// exit 0, no file written (main opens a log file for every other command), no
// Keychain read, no daemon started, only the daemon's read-only account list
// asked, and nothing printed for a remote.key it refuses, which every other
// command explains on stderr.
func TestCompleteIsBoring(t *testing.T) {
	m := completionMachine(t, false)
	key := filepath.Join(storepath.CodexDir(), remoteKeyFileName)
	if err := os.WriteFile(key, []byte(strings.Repeat("k", 32)), 0o644); err != nil {
		t.Fatal(err)
	}
	record := loggingStubs(t)
	firstWords := strings.Join(m.complete(""), "\n") + "\n"
	// A legacy store beside the current one: the store that migrates it
	// would write a marker under HOME on its first read, so a completion
	// that reads through it is caught. Made last, after the fixture's own
	// reads.
	if err := os.MkdirAll(storepath.LegacyCodexDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	before := homeSnapshot(t, m.home)
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"sr", "__complete", "claude", "remove", ""}, strings.Join(claudeNamesHere, "\n") + "\n"},
		{[]string{"subrouter", "__complete", "remove", "a"}, "alice@example.com\n"},
		{[]string{"cx", "__complete", "stat"}, "status\n"},
		{[]string{"sr", "__complete", "codex", "remove", "claude", ""}, ""},
		{[]string{"sr", "__complete", "status", ""}, strings.Join(append(slices.Clone(claudeNamesHere), codexNamesHere...), "\n") + "\n"},
		// No words at all is the first word, empty.
		{[]string{"sr", "__complete"}, firstWords},
	} {
		stdout, stderr, code := mainChild(t, tc.argv...)
		if code != 0 || stdout != tc.want || stderr != "" {
			t.Errorf("%q: exit %d, stdout %q, stderr %q; want exit 0, stdout %q and nothing on stderr", tc.argv, code, stdout, stderr, tc.want)
		}
	}
	if after := homeSnapshot(t, m.home); !maps.Equal(before, after) {
		t.Errorf("a completion changed files under HOME:\nbefore %v\nafter  %v", before, after)
	}
	if ran, _ := os.ReadFile(record); len(ran) > 0 {
		t.Errorf("a completion ran a program: %s", ran)
	}
	for _, request := range m.daemon.seen() {
		if request != "GET /_subrouter/accounts" {
			t.Errorf("a completion sent the daemon %s", request)
		}
	}
	if len(m.daemon.seen()) == 0 {
		t.Error("the account positions did not ask the daemon")
	}
	// Calibration, last, since it writes the log file: the fixture's key is
	// refused, and another command says so.
	if _, stderr, _ := mainChild(t, "sr", "help"); !strings.Contains(stderr, remoteKeyFileName) {
		t.Fatalf("fixture: the refused key is not reported by sr help: %q", stderr)
	}
	if after := homeSnapshot(t, m.home); maps.Equal(before, after) {
		t.Fatal("fixture: sr help wrote no file, so the snapshot cannot tell a write")
	}
}

// A daemon that does not answer costs a key press about 300 ms, and the
// names this machine holds are offered without it.
func TestCompleteDoesNotWaitOnASlowDaemon(t *testing.T) {
	completionMachine(t, false)
	release := make(chan struct{})
	var once sync.Once
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", slow.URL)

	started := time.Now()
	stdout, stderr, code := mainChild(t, "sr", "__complete", "claude", "remove", "")
	elapsed := time.Since(started)
	if code != 0 || stdout != "personal\nwork\n" || stderr != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("the completion waited %s on a daemon that does not answer", elapsed)
	}
}

// `sr completion zsh` prints the script, and nothing else, even in a shell
// whose login session has ended (runMainChild's), where most verbs are
// refused. It writes the CLI log, as every command but __complete does.
func TestCompletionWorksInAnEndedLoginSession(t *testing.T) {
	newGrammarMachine(t, false)
	stdout, stderr, code := mainChild(t, "sr", "completion", "zsh")
	if code != 0 || !strings.HasPrefix(stdout, "#compdef sr\n") || stderr != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

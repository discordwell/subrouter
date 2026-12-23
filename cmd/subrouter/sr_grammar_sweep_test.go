package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
)

// An account word under `sr codex` is the account command whatever its case
// (PATCHES §136). The fold lower-cased `sr codex LIST`, but the commands
// answered under `sr codex` itself were matched exactly, so `sr codex Reset
// <email>` and `sr codex Isolation-check` went to the real Codex CLI as its
// prompt.
func TestGrammarCodexAccountWordsIgnoreCase(t *testing.T) {
	for _, tc := range []struct{ typed, canonical []string }{
		{[]string{"codex", "Reset", "nobody@example.com"}, []string{"codex", "reset", "nobody@example.com"}},
		{[]string{"codex", "Isolation-check"}, []string{"codex", "isolation-check"}},
		{[]string{"codex", "ISOLATION-CHECK", "--json"}, []string{"codex", "isolation-check", "--json"}},
		{[]string{"codex", "MIGRATE-ISOLATION", "--bogus"}, []string{"codex", "migrate-isolation", "--bogus"}},
		{[]string{"codex", "Enroll-Isolated"}, []string{"codex", "enroll-isolated"}},
		{[]string{"codex", "Attest-Legacy", "--dry-run"}, []string{"codex", "attest-legacy", "--dry-run"}},
	} {
		for _, program := range []string{"sr", "subrouter", "cx"} {
			t.Run(program+" "+strings.Join(tc.typed, " "), func(t *testing.T) {
				m := newGrammarMachine(t, false)
				m.plantCodexAccount("alice@example.com")
				runAs := func(args []string) (string, string) {
					var out string
					var err error
					if program == "cx" {
						out, err = m.runCX(args...)
					} else {
						out, err = m.run(program, args...)
					}
					if err == nil {
						return out, "<nil>"
					}
					return out, err.Error()
				}
				wantOut, wantErr := runAs(tc.canonical)
				gotOut, gotErr := runAs(tc.typed)
				if gotOut != wantOut || gotErr != wantErr {
					t.Errorf("%s %s answered\n%s%s\nwant what %s %s answers:\n%s%s", program, strings.Join(tc.typed, " "),
						gotOut, gotErr, program, strings.Join(tc.canonical, " "), wantOut, wantErr)
				}
				if runs := m.codexInvocations(); len(runs) > 0 {
					t.Fatalf("an account word started the real Codex CLI: %v", runs)
				}
			})
		}
	}
}

// A shell whose macOS login session has ended may run `sr codex reset` and
// `sr codex isolation-check` (PATCHES §47), and so may it in any case: run
// there, each spelling answers exactly as its lower-case form does, under sr
// and under cx, which reaches the gate without runForProgram. A verb the gate
// refuses is refused in any case too, before anything is written.
func TestEndedSessionAllowsAccountWordsInAnyCase(t *testing.T) {
	answer := func(program string, args []string) (string, error) {
		if program == "cx" {
			var out bytes.Buffer
			runner := srRunner{program: "cx", store: accounts.DefaultCodexStore(), out: &out, errOut: &out, in: strings.NewReader("")}
			err := runner.run(t.Context(), args)
			return out.String(), err
		}
		return captureStdout(t, func() error { return runForProgram(program, args) })
	}
	for _, tc := range []struct{ typed, canonical []string }{
		{[]string{"codex", "Reset", "x@example.com"}, []string{"codex", "reset", "x@example.com"}},
		{[]string{"codex", "ISOLATION-CHECK", "--json"}, []string{"codex", "isolation-check", "--json"}},
	} {
		for _, program := range []string{"sr", "cx"} {
			t.Run(program+" "+strings.Join(tc.typed, " "), func(t *testing.T) {
				seedEndedSessionHome(t)
				endedLoginSession(t, endedSupersetSession())
				wantOut, wantErr := answer(program, tc.canonical)
				var refusal *loginSessionRefusal
				if errors.As(wantErr, &refusal) {
					t.Fatalf("calibration: %s %s was refused: %v", program, strings.Join(tc.canonical, " "), wantErr)
				}
				gotOut, gotErr := answer(program, tc.typed)
				if gotOut != wantOut || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
					t.Errorf("%s %s in an ended login session answered\n%s%v\nwant what %s %s answers:\n%s%v", program,
						strings.Join(tc.typed, " "), gotOut, gotErr, program, strings.Join(tc.canonical, " "), wantOut, wantErr)
				}
			})
		}
	}

	home := seedEndedSessionHome(t)
	endedLoginSession(t, endedSupersetSession())
	before := snapshotTree(t, home)
	var refusal *loginSessionRefusal
	if _, err := answer("sr", []string{"codex", "Migrate-Isolation"}); !errors.As(err, &refusal) {
		t.Fatalf("sr codex Migrate-Isolation in an ended login session: %v, want the gate's refusal", err)
	}
	if after := snapshotTree(t, home); !equalTrees(before, after) {
		t.Fatalf("sr codex Migrate-Isolation changed HOME before it was refused:\n%s", diffTrees(before, after))
	}
}

// The launcher's guard reads the first word under `sr codex` that the
// launcher itself would read as the prompt, after the options it skips
// (codexSubcommandAt), so `sr codex -m o3 move` is refused as `sr codex move`
// is. It read only the word right after `codex` (PATCHES §136).
func TestGrammarCodexLauncherGuardSkipsTheLaunchersOptions(t *testing.T) {
	m := newGrammarMachine(t, false)
	for _, tc := range []struct {
		args   []string
		prompt string
	}{
		{[]string{"codex", "-m", "o3", "move"}, "sr codex -m o3 -- move"},
		{[]string{"codex", "--model=o3", "Rename", "a", "b"}, "sr codex --model=o3 -- Rename"},
		{[]string{"codex", "-c", "x=1", "--search", "push"}, "sr codex -c x=1 --search -- push"},
	} {
		_, err := m.run("sr", tc.args...)
		word := tc.prompt[strings.LastIndex(tc.prompt, " ")+1:]
		want := "`sr codex " + word + "` is not a Codex account command (those are: " + strings.Join(codexAccountVerbNames(), ", ") +
			"). To send \"" + word + "\" to Codex as a prompt: " + tc.prompt
		if err == nil || err.Error() != want {
			t.Errorf("sr %s: %v\nwant %s", strings.Join(tc.args, " "), err, want)
		}
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Fatalf("the real Codex CLI ran: %v", runs)
	}

	// An account command after the launcher's options is never a prompt
	// either: the line names the command without them, and the way to send
	// the word to Codex. `sr codex -m o3 Reset <email>` launched Codex.
	for _, tc := range []struct {
		program string
		args    []string
		want    string
	}{
		{"sr", []string{"codex", "-m", "o3", "list"}, "`sr codex -m o3 list` puts Codex options before the account command list; " +
			"run it without them: sr codex list. To send \"list\" to Codex as a prompt: sr codex -m o3 -- list"},
		{"sr", []string{"codex", "--model=o3", "Reset", "x@example.com"}, "`sr codex --model=o3 Reset x@example.com` puts Codex options " +
			"before the account command Reset; run it without them: sr codex Reset x@example.com. To send \"Reset\" to Codex as a prompt: " +
			"sr codex --model=o3 -- Reset"},
		{"subrouter", []string{"codex", "-c", "x=1", "add", "a@example.com"}, "`subrouter codex -c x=1 add a@example.com` puts Codex " +
			"options before the account command add; run it without them: subrouter codex add a@example.com. To send \"add\" to Codex " +
			"as a prompt: subrouter codex -c x=1 -- add"},
		{"cx", []string{"codex", "-m", "o3", "isolation-check"}, "`cx codex -m o3 isolation-check` puts Codex options before the " +
			"account command isolation-check; run it without them: cx codex isolation-check. To send \"isolation-check\" to Codex as " +
			"a prompt: cx codex -m o3 -- isolation-check"},
	} {
		var err error
		if tc.program == "cx" {
			_, err = m.runCX(tc.args...)
		} else {
			_, err = m.run(tc.program, tc.args...)
		}
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s %s: %v\nwant %s", tc.program, strings.Join(tc.args, " "), err, tc.want)
		}
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Fatalf("an account command after the launcher's options started the real Codex CLI: %v", runs)
	}

	// The command it names sends the word as the prompt (the launcher puts
	// its own options before the `--`), and a prompt that is not such a word
	// still launches.
	for _, tc := range []struct {
		args               []string
		starts, promptEnds string
	}{
		{[]string{"codex", "-m", "o3", "--", "move"}, "-m o3 ", " -- move"},
		{[]string{"codex", "-m", "o3", "fix", "the", "tests"}, "-m o3 fix the tests -c ", ""},
	} {
		before := len(m.codexInvocations())
		if out, err := m.run("sr", tc.args...); err != nil {
			t.Fatalf("sr %s: %v\n%s", strings.Join(tc.args, " "), err, out)
		}
		runs := m.codexInvocations()
		if len(runs) != before+1 {
			t.Fatalf("sr %s ran Codex %d times", strings.Join(tc.args, " "), len(runs)-before)
		}
		launched := strings.SplitN(runs[before], "|", 2)[0]
		if !strings.HasPrefix(launched, tc.starts) || !strings.HasSuffix(launched, tc.promptEnds) {
			t.Fatalf("sr %s ran Codex as %q; want it to start %q and end %q", strings.Join(tc.args, " "), launched, tc.starts, tc.promptEnds)
		}
	}
}

// A command that names both providers, in any slot the fold reads, is refused
// with one line that says to name one, and nothing runs (PATCHES §136). The
// fold applied both rules and the later word won: `sr codex remove claude
// work` removed the Claude profile `work`.
func TestGrammarACommandNamingBothProvidersIsRefused(t *testing.T) {
	for _, tc := range []struct {
		args []string
		// fix is what the line offers after "name one: ".
		fix string
	}{
		{[]string{"codex", "remove", "claude", "work"}, "`sr codex remove work` or `sr claude remove work`"},
		{[]string{"claude", "remove", "codex", "work"}, "`sr codex remove work` or `sr claude remove work`"},
		{[]string{"remove", "codex", "claude", "work"}, "`sr codex remove work` or `sr claude remove work`"},
		{[]string{"rm", "Anthropic", "OpenAI", "work"}, "`sr codex rm work` or `sr claude rm work`"},
		{[]string{"codex", "switch", "claude", "work"}, "`sr codex switch work` or `sr claude switch work`"},
		{[]string{"codex", "remove", "claude"}, "`sr codex remove` or `sr claude remove`"},
		{[]string{"codex", "list", "codex", "claude"}, "`sr codex list` or `sr claude list`"},
		{[]string{"codex", "add", "claude", "a@example.com"}, "`sr codex add a@example.com` or `sr claude add a@example.com`"},
		{[]string{"claude", "add", "codex", "a@example.com"}, "`sr codex add a@example.com` or `sr claude add a@example.com`"},
		// A Codex add takes only an email, so it is not offered for a name.
		{[]string{"claude", "add", "codex", "work"}, "`sr claude add work`"},
		{[]string{"addr", "codex", "claude", "work"}, "`sr claude addr work`"},
		{[]string{"reset", "codex", "anthropic", "x"}, "`sr codex reset x` or `sr claude reset x`"},
		{[]string{"codex", "reset", "claude", "x"}, "`sr codex reset x` or `sr claude reset x`"},
		{[]string{"codex", "trace", "claude", "x"}, "`sr codex trace x`"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			m := newGrammarMachine(t, false)
			m.addOAuthProfile("work")
			m.plantCodexAccount("work@example.com")
			before := m.claudeInvocations()
			_, err := m.run("sr", tc.args...)
			want := "`sr " + strings.Join(tc.args, " ") + "` names two providers, Codex and Claude; name one: " + tc.fix
			if err == nil || err.Error() != want {
				t.Errorf("sr %s: %v\nwant %s", strings.Join(tc.args, " "), err, want)
			}
			m.requireLocalProfile("work")
			if !m.holdsCodexAccount("work@example.com") {
				t.Error("the Codex account was removed")
			}
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Errorf("the real Codex CLI ran: %v", runs)
			}
			if after := m.claudeInvocations(); after != before {
				t.Errorf("the Claude CLI ran: %s", strings.TrimPrefix(after, before))
			}
			m.requireDaemonUntouched()
		})
	}

	// cx reaches the same fold without runForProgram, and a spelling that
	// names one provider twice is still that provider's command.
	m := newGrammarMachine(t, false)
	m.addOAuthProfile("work")
	if _, err := m.runCX("codex", "remove", "claude", "work"); err == nil ||
		err.Error() != "`cx codex remove claude work` names two providers, Codex and Claude; name one: `cx codex remove work` or `cx claude remove work`" {
		t.Errorf("cx codex remove claude work: %v", err)
	}
	m.requireLocalProfile("work")
	if out, err := m.run("sr", "claude", "remove", "claude"); err == nil || strings.Contains(err.Error(), "two providers") {
		t.Errorf("sr claude remove claude is a removal of the profile \"claude\", which does not exist: %v\n%s", err, out)
	}

	// With the remote key, a spelling with --server offers no command that
	// is itself retired or refused, and the server is not asked
	// (TestGrammarTwoProviderRefusalWithServerOffersOnlyWhatWorks). Keyless,
	// the flag is a typo (TestGrammarKeylessMachineHasNoServerVerbs).
	keyed := newGrammarMachine(t, true, "home")
	keyed.addOAuthProfile("work")
	if _, err := keyed.run("sr", "codex", "remove", "claude", "work", "--server", "home"); err == nil || err.Error() !=
		"`sr codex remove claude work --server home` names two providers, Codex and Claude; name one" {
		t.Errorf("keyed sr codex remove claude work --server home: %v", err)
	}
	if seen := keyed.boxes["home"].seen(); len(seen) > 0 {
		t.Errorf("the refusal reached the server: %v", seen)
	}
	keyed.requireLocalProfile("work")
}

// On a keyed machine, the refusal of a spelling that names both providers and
// carries --server offers only commands that take --server as typed (PATCHES
// §136): reset, under either provider. Its offers repeated the typed tail
// without the provider words, so `sr codex remove claude work --server home`
// offered `sr codex remove work --server home`, a retired spelling, and an add
// offered a spelling that is retired or refuses the flag. Offering only the
// provider whose removal takes the flag would steer a removal to it, so any
// other verb is answered with no offer.
func TestGrammarTwoProviderRefusalWithServerOffersOnlyWhatWorks(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"codex", "remove", "claude", "work", "--server", "home"},
			"`sr codex remove claude work --server home` names two providers, Codex and Claude; name one"},
		{[]string{"claude", "remove", "codex", "work", "--server=home"},
			"`sr claude remove codex work --server=home` names two providers, Codex and Claude; name one"},
		{[]string{"claude", "add", "codex", "work", "--server", "home"},
			"`sr claude add codex work --server home` names two providers, Codex and Claude; name one"},
		{[]string{"codex", "add", "claude", "a@example.com", "--server", "home"},
			"`sr codex add claude a@example.com --server home` names two providers, Codex and Claude; name one"},
		{[]string{"codex", "list", "claude", "work", "--server", "home"},
			"`sr codex list claude work --server home` names two providers, Codex and Claude; name one"},
		{[]string{"codex", "reset", "claude", "a@example.com", "--server", "home"},
			"`sr codex reset claude a@example.com --server home` names two providers, Codex and Claude; name one: " +
				"`sr codex reset a@example.com --server home` or `sr claude reset a@example.com --server home`"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			m := newGrammarMachine(t, true, "home")
			_, err := m.run("sr", tc.args...)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v\nwant %s", err, tc.want)
			}
			if seen := m.boxes["home"].seen(); len(seen) > 0 {
				t.Fatalf("the refusal reached the server: %v", seen)
			}
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Fatalf("the real Codex CLI ran: %v", runs)
			}
		})
	}
}

// A two-provider refusal offers each command with its verb in lower case
// (PATCHES §136). It repeated the verb as typed, and the dispatch reads a
// Claude verb only in lower case, so `sr codex LIST claude` offered `sr claude
// LIST`, which is refused as an unknown command.
func TestGrammarTwoProviderRefusalOffersTheVerbInLowerCase(t *testing.T) {
	for _, tc := range []struct {
		args []string
		fix  string
	}{
		{[]string{"codex", "LIST", "claude"}, "`sr codex list` or `sr claude list`"},
		{[]string{"Remove", "Codex", "Claude", "work"}, "`sr codex remove work` or `sr claude remove work`"},
		{[]string{"claude", "Switch", "openai", "Work"}, "`sr codex switch Work` or `sr claude switch Work`"},
	} {
		m := newGrammarMachine(t, false)
		_, err := m.run("sr", tc.args...)
		want := "`sr " + strings.Join(tc.args, " ") + "` names two providers, Codex and Claude; name one: " + tc.fix
		if err == nil || err.Error() != want {
			t.Errorf("sr %s: %v\nwant %s", strings.Join(tc.args, " "), err, want)
		}
	}

	// The Claude offer is a command the dispatch runs.
	m := newGrammarMachine(t, false)
	m.addOAuthProfile("work")
	if out, err := m.run("sr", "claude", "list"); err != nil || !strings.Contains(out, "work") {
		t.Errorf("sr claude list: %v\n%s", err, out)
	}

	// With the remote key, reset is offered with --server, in lower case too.
	keyed := newGrammarMachine(t, true, "home")
	_, err := keyed.run("sr", "codex", "Reset", "claude", "x", "--server", "home")
	if want := "`sr codex Reset claude x --server home` names two providers, Codex and Claude; name one: " +
		"`sr codex reset x --server home` or `sr claude reset x --server home`"; err == nil || err.Error() != want {
		t.Errorf("keyed sr codex Reset claude x --server home: %v\nwant %s", err, want)
	}
	if seen := keyed.boxes["home"].seen(); len(seen) > 0 {
		t.Errorf("the refusal reached the server: %v", seen)
	}
}

// A provider word alone in a Claude account slot is the profile's name, and a
// Claude verb that takes no account, such as help, reads no slot (PATCHES
// §136). The store refuses those words as new profile names but keeps the
// profiles that had them already, and the two-provider refusal read every
// such word as Codex: no spelling could switch, rename or remove such a
// profile, and `sr claude help codex` was refused.
func TestGrammarAProviderWordAloneInTheAccountSlotIsTheAccountsName(t *testing.T) {
	m := newGrammarMachine(t, false)
	for _, name := range []string{"codex", "openai", "chatgpt"} {
		m.plantProfileNamedBeforeItWasReserved(name)
	}
	for _, args := range [][]string{
		{"claude", "switch", "chatgpt"},
		{"claude", "use", "openai"},
		{"claude", "rename", "openai", "renamed"},
		{"claude", "remove", "codex"},
		{"remove", "claude", "chatgpt"},
	} {
		if out, err := m.run("sr", args...); err != nil {
			t.Fatalf("sr %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	m.requireNoLocalProfile("codex")
	m.requireNoLocalProfile("chatgpt")
	m.requireLocalProfile("renamed")
	for _, args := range [][]string{{"claude", "help", "codex"}, {"claude", "--help", "openai"}} {
		if out, err := m.run("sr", args...); err != nil || !strings.Contains(out, "sr claude") {
			t.Errorf("sr %s did not print the Claude help: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	// In a Codex slot the word is the account too, and a Codex add takes only
	// an email.
	if _, err := m.run("sr", "codex", "add", "claude"); err == nil || !strings.HasPrefix(err.Error(),
		`usage: sr codex add [<email>] [--device-auth]: "claude" is not an email`) {
		t.Errorf("sr codex add claude: %v", err)
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Fatalf("the real Codex CLI ran: %v", runs)
	}

	// An option after the word leaves it the name: this removes the server's
	// Claude account "codex".
	keyed := newGrammarMachine(t, true, "home")
	keyed.boxes["home"].plant("codex")
	if out, err := keyed.run("sr", "claude", "remove", "codex", "--server", "home"); err != nil {
		t.Fatalf("keyed sr claude remove codex --server home: %v\n%s", err, out)
	}
	if _, ok := keyed.boxes["home"].holds("codex"); ok {
		t.Fatal("the server still holds its Claude account \"codex\"")
	}
}

// plantProfileNamedBeforeItWasReserved gives this machine a Claude profile
// called name, a word the store now refuses for a new profile, as one created
// before that: an OAuth profile enrolled through the CLI, then renamed in the
// registry, keeping its directory.
func (m *grammarMachine) plantProfileNamedBeforeItWasReserved(name string) {
	m.t.Helper()
	const standIn = "standin"
	m.addOAuthProfile(standIn)
	path := agentclaude.DefaultStore().ProfilesPath()
	body, err := os.ReadFile(path)
	if err != nil {
		m.t.Fatal(err)
	}
	var registry map[string]any
	if err := json.Unmarshal(body, &registry); err != nil {
		m.t.Fatal(err)
	}
	profiles := registry["profiles"].(map[string]any)
	profile := profiles[standIn].(map[string]any)
	profile["name"] = name
	profiles[name] = profile
	delete(profiles, standIn)
	if registry["active"] == standIn {
		registry["active"] = name
	}
	if body, err = json.Marshal(registry); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		m.t.Fatal(err)
	}
	m.requireLocalProfile(name)
}

// `sr codex <email>`, with that one word and nothing after it, is `sr
// <email>`: the account's own view (PATCHES §136). It started Codex with the
// email as its prompt. Any other word after it is still a prompt.
func TestGrammarCodexEmailAloneIsTheAccountsView(t *testing.T) {
	m := newGrammarMachine(t, false)
	m.plantCodexAccount("alice@example.com")
	serveLocalDaemonUsage(t, []remoteServerUsageStatus{codexRow("alice@example.com", true, 0, 20)}, true, nil)
	for _, program := range []string{"sr", "subrouter", "cx"} {
		run := func(args ...string) (string, error) {
			if program == "cx" {
				return m.runCX(args...)
			}
			return m.run(program, args...)
		}
		want, wantErr := run("alice@example.com")
		if !strings.Contains(want, "alice@example.com") {
			t.Fatalf("calibration: %s alice@example.com: %v\n%s", program, wantErr, want)
		}
		got, err := run("codex", "alice@example.com")
		if got != want || (err == nil) != (wantErr == nil) {
			t.Errorf("%s codex alice@example.com: %v\n%s\nwant what %s alice@example.com prints:\n%s", program, err, got, program, want)
		}
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Fatalf("the real Codex CLI ran: %v", runs)
	}
	for _, args := range [][]string{{"codex", "alice@example.com", "why"}, {"codex", "mail alice@example.com"}} {
		before := len(m.codexInvocations())
		if out, err := m.run("sr", args...); err != nil {
			t.Fatalf("sr %q: %v\n%s", args, err, out)
		}
		if runs := m.codexInvocations(); len(runs) != before+1 || !strings.HasPrefix(runs[before], strings.Join(args[1:], " ")+" -c ") {
			t.Fatalf("sr %q ran Codex as %v; want one launch with the prompt", args, runs[before:])
		}
	}
}

// A retired Codex add's pointer keeps the email the user typed, whether it
// came positionally or with --email (PATCHES §136). With --email the pointer
// dropped it, and `sr openai add <email>` dropped it either way.
func TestGrammarRetiredCodexAddPointersKeepTheEmail(t *testing.T) {
	for _, tc := range []struct {
		keyed bool
		args  []string
		want  string
	}{
		{false, []string{"add", "local", "codex", "--email", "a@example.com"}, "`sr add local codex` is retired; use `sr codex add a@example.com`"},
		{false, []string{"add", "local", "codex", "--device-auth", "--email=a@example.com"}, "`sr add local codex` is retired; use `sr codex add a@example.com`"},
		{false, []string{"add", "local", "openai", "-email", "a@example.com"}, "`sr add local openai` is retired; use `sr codex add a@example.com`"},
		{true, []string{"add", "local", "codex", "--email", "a@example.com"}, "`sr add local codex` is retired; use `SUBROUTER_CODEX_SERVER=local sr codex add a@example.com`"},
		{true, []string{"add", "box2", "codex", "--email", "a@example.com"}, "`sr add box2 codex` is retired; use `SUBROUTER_CODEX_SERVER=box2 sr codex add a@example.com`"},
		{true, []string{"add", "remote", "codex", "--email=a@example.com"}, "`sr add remote codex` is retired; use `sr codex add a@example.com` with the server selected (`sr remote use <server>`)"},
		{false, []string{"openai", "add", "a@example.com"}, "`sr openai add` is retired; use `sr codex add a@example.com`"},
		{false, []string{"chatgpt", "login", "--email", "a@example.com"}, "`sr chatgpt login` is retired; use `sr codex add a@example.com`"},
		{false, []string{"openai", "add"}, "`sr openai add` is retired; use `sr codex add`"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			boxes := []string{}
			if tc.keyed {
				boxes = []string{"home", "box2"}
			}
			m := newGrammarMachine(t, tc.keyed, boxes...)
			_, err := m.run("sr", tc.args...)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("sr %s: %v\nwant %s", strings.Join(tc.args, " "), err, tc.want)
			}
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Fatalf("a retired spelling ran Codex: %v", runs)
			}
		})
	}
}

// A retired Codex add's pointer echoes the word typed only when it is an
// email (PATCHES §136). `sr openai add work` pointed at `sr codex add work`,
// which is refused as not an email; it points at `sr codex add` again, as it
// did before the pointers kept the email.
func TestGrammarRetiredCodexAddPointersEchoOnlyAnEmail(t *testing.T) {
	for _, tc := range []struct {
		keyed bool
		args  []string
		want  string
	}{
		{false, []string{"openai", "add", "work"}, "`sr openai add` is retired; use `sr codex add`"},
		{false, []string{"chatgpt", "login", "--email", "work"}, "`sr chatgpt login` is retired; use `sr codex add`"},
		{false, []string{"openai", "add", "Alice <a@example.com>"}, "`sr openai add` is retired; use `sr codex add`"},
		{false, []string{"add", "local", "codex", "work"}, "`sr add local codex` is retired; use `sr codex add`"},
		{false, []string{"add", "local", "openai", "--email=work"}, "`sr add local openai` is retired; use `sr codex add`"},
		{true, []string{"add", "box2", "codex", "work"}, "`sr add box2 codex` is retired; use `SUBROUTER_CODEX_SERVER=box2 sr codex add`"},
		{true, []string{"add", "remote", "codex", "work"}, "`sr add remote codex` is retired; use `sr codex add` with the server selected (`sr remote use <server>`)"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			boxes := []string{}
			if tc.keyed {
				boxes = []string{"home", "box2"}
			}
			m := newGrammarMachine(t, tc.keyed, boxes...)
			_, err := m.run("sr", tc.args...)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("sr %s: %v\nwant %s", strings.Join(tc.args, " "), err, tc.want)
			}
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Fatalf("a retired spelling ran Codex: %v", runs)
			}
		})
	}
}

// `sr logout --help` and `-h` print the usage line and succeed, and a blank
// argument is a usage error that shows it (PATCHES §136). They answered
// "unexpected arguments: --help" and "unexpected arguments: " with nothing
// after it. None of them logs this machine out.
func TestGrammarLogoutHelpPrintsItsUsage(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	path, err := broker.DefaultConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SaveConfig(path, broker.Config{CredentialSource: broker.CredentialSourceLocal}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const usage = "usage: sr logout (revokes this machine's cmux.com session; it takes no arguments)"
	for _, flag := range []string{"--help", "-h"} {
		out, err := m.run("sr", "logout", flag)
		if err != nil || out != usage+"\n" {
			t.Errorf("sr logout %s: %v\n%q\nwant %q", flag, err, out, usage+"\n")
		}
	}
	if out, err := m.runCX("logout", "-h"); err != nil || !strings.HasPrefix(out, "usage: cx logout (") {
		t.Errorf("cx logout -h: %v\n%s", err, out)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"logout", ""}, usage + `: unexpected arguments: ""`},
		{[]string{"logout", "stray", "words"}, usage + ": unexpected arguments: stray words"},
	} {
		if _, err := m.run("sr", tc.args...); err == nil || err.Error() != tc.want {
			t.Errorf("sr %q: %v\nwant %s", tc.args, err, tc.want)
		}
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatalf("a logout that only asked for help rewrote cloud.json (%v):\n%s", err, after)
	}
}

// The usage errors of the isolation commands name the program typed (PATCHES
// §136), as the other Codex account verbs do: they said `sr` under cx and
// subrouter. isolation-check's JSON keeps naming `sr codex migrate-isolation`
// as its remediation, which deploy scripts read.
func TestGrammarIsolationUsageNamesTheProgramTyped(t *testing.T) {
	m := newGrammarMachine(t, false)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"codex", "isolation-check", "stray"}, "usage: sr codex isolation-check [--json] [--retiring-state-dir PATH] [--allow-shared-active ACCOUNT]..."},
		{[]string{"codex", "migrate-isolation", "stray"}, "usage: sr codex migrate-isolation [--device-auth]"},
		{[]string{"codex", "enroll-isolated"}, "usage: sr codex enroll-isolated --retiring-state-dir PATH [--device-auth] [--only ACCOUNT]..."},
		{[]string{"codex", "attest-legacy", "stray"}, "usage: sr codex attest-legacy [--state-dir PATH] [--dry-run] [--only ACCOUNT]..."},
	} {
		for _, program := range []string{"sr", "subrouter", "cx"} {
			var err error
			if program == "cx" {
				_, err = m.runCX(tc.args...)
			} else {
				_, err = m.run(program, tc.args...)
			}
			want := strings.Replace(tc.want, "usage: sr ", "usage: "+program+" ", 1)
			if err == nil || err.Error() != want {
				t.Errorf("%s %s: %v\nwant %s", program, strings.Join(tc.args, " "), err, want)
			}
		}
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Fatalf("the real Codex CLI ran: %v", runs)
	}
}

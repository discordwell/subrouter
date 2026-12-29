package main

// Tab completion (PATCHES §136): `sr completion zsh|bash` prints a shim, and the hidden `sr __complete <words…>` answers it from the
// table of commands. It must be boring: no prompt, no file, no daemon start, no Keychain, nothing on stderr, exit 0.

import (
	"bytes"
	"cmp"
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

// Each shell that is here accepts its script, which is the whole output and asks the program that was typed. Nothing runs it: the Go
// tests never drive a shell's completion machinery.
func TestCompletionScriptsParse(t *testing.T) {
	m := newGrammarMachine(t)
	for _, program := range []string{"sr", "subrouter"} {
		for shell, registers := range map[string]string{"bash": "\ncomplete -F _" + program + " " + program + "\n", "zsh": "#compdef " + program + "\n"} {
			t.Run(program+" "+shell, func(t *testing.T) {
				script, err := m.run(program, "completion", shell)
				if err != nil || !strings.HasPrefix(script, "#") || !strings.Contains(script, registers) || !strings.Contains(script, "("+program+" __complete ") {
					t.Fatalf("%v\n%s", err, script)
				}
				path, err := exec.LookPath(shell)
				if err != nil {
					t.Skipf("no %s here", shell)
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
}

// completionMachine is a machine holding Claude profiles work and personal,
// a Codex account whose stored key is not its email (PATCHES §87), and a
// daemon that serves one more of each, with servers box and home when boxed.
func completionMachine(t *testing.T, boxed bool) *grammarMachine {
	t.Helper()
	var m *grammarMachine
	if boxed {
		m = newGrammarMachine(t, "box", "home")
	} else {
		m = newGrammarMachine(t)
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

// Each position offers what the command takes there, by the name that it takes, and nothing where it takes nothing, where a word is an
// agent's, or where one option refuses another. A machine without a box is offered none, nor a command or an option that needs one.
func TestCompleteOffersWhatEachPositionTakes(t *testing.T) {
	names := strings.NewReplacer("CLAUDE", strings.Join(claudeNamesHere, " "), "CODEX", strings.Join(codexNamesHere, " "), "BOXES", strings.Join(serverNamesHere, " "))
	for _, tc := range []struct {
		words string // the last one is the one that is typed; an underscore is a blank one
		boxed string
		alone string // when it differs
	}{
		{"stat", "stats status", ""}, {"comp", "completion", ""}, {"completion _", "zsh bash", ""}, {"claude mo", "move", "-"},
		{"claude re", "remove rename reset", ""}, {"codex re", "remove reset", ""}, {"codex isolation", "isolation-check", ""},
		{"add _", "claude codex grok kimi", ""}, {"addr _", "claude", ""}, {"agent _", "claude codex resume wait stop list", ""},
		{"box _", "add remove status", ""}, {"tenant key _", "create revoke", ""}, {"daemon re", "restart", ""},
		// Claude logins, this machine's and its daemon's.
		{"claude remove _", "CLAUDE", ""}, {"claude rm w", "work", ""}, {"claude addr _", "CLAUDE", ""}, {"add claude _", "CLAUDE", ""},
		{"addr claude _", "CLAUDE", ""}, {"claude reset d", "daemon-only", ""}, {"claude env _", "CLAUDE", ""}, {"claude rename _", "CLAUDE", ""},
		{"claude move _", "CLAUDE", ""}, {"remove claude p", "personal", ""}, {"ADD Claude w", "work", ""},
		// Codex accounts, by the email and never by the stored key.
		{"remove _", "CODEX", ""}, {"codex remove _", "CODEX", ""}, {"switch b", "bob@example.com", ""}, {"g _", "CODEX", ""},
		{"codex addr _", "CODEX", ""}, {"add codex a", "alice@example.com", ""}, {"codex add --email _", "CODEX", ""}, {"reset codex _", "CODEX", ""},
		{"codex Reset _", "CODEX", ""}, {"codex add --device-auth a", "alice@example.com", ""}, {"remove codex-owner", "-", ""},
		// Boxes.
		{"claude move work _", "BOXES", "-"}, {"claude push work h", "home", "-"}, {"claude remove work --server _", "BOXES", "-"},
		{"codex reset --server b", "box", "-"}, {"tenant list --server _", "BOXES", "-"}, {"box status _", "BOXES", "-"},
		// Options, each once.
		{"codex add --", "--device-auth --email", ""}, {"codex add --email alice@example.com --", "--device-auth", ""},
		{"add codex --email=alice@example.com --", "--device-auth", ""}, {"codex add alice@example.com --", "--device-auth", ""},
		{"claude addr --", "--new", ""}, {"add claude work --new --", "--token --setup-token --oauth", ""}, {"claude remove work --", "--server", "-"},
		{"claude remove work --server=box --", "-", ""}, {"setup --no-c", "--no-config", ""},
		// No argument there, no such place, or a line that the command refuses. The names here are not another box's, and none is a new one.
		{"plot _", "-", ""}, {"remove alice@example.com _", "-", ""}, {"claude rename work _", "-", ""}, {"claude remove --server box _", "-", ""},
		{"codex add --token _", "-", ""}, {"codex remove claude _", "-", ""}, {"claude remove codex w", "-", ""}, {"zzzz _", "-", ""},
		{"claude REMOVE _", "-", ""}, {"Completion _", "-", ""}, {"claude addr --new w", "-", ""}, {"server _", "-", ""},
		// Behind --, or an option that stands before the verb, all is the agent's.
		{"codex -- li", "-", ""}, {"claude -- remove _", "-", ""}, {"codex -m _", "-", ""}, {"codex -m o3 li", "-", ""}, {"claude --account _", "-", ""},
		{"claude --new re", "-", ""}, {"claude --server _", "-", ""}, {"codex --email x _", "-", ""},
	} {
		for boxed, want := range map[bool]string{true: tc.boxed, false: cmp.Or(tc.alone, tc.boxed)} {
			t.Run(fmt.Sprintf("%s, a box: %t", tc.words, boxed), func(t *testing.T) {
				words := strings.Fields(strings.ReplaceAll(tc.words, "_", " _ "))
				if last := len(words) - 1; words[last] == "_" {
					words[last] = ""
				}
				got := strings.Join(completionMachine(t, boxed).complete(words...), " ")
				if want = names.Replace(want); want == "-" { // nothing
					want = ""
				}
				if got != want {
					t.Errorf("it offers %q, want %q", got, want)
				}
			})
		}
	}

	// Another name for a command is taken and not offered, and of the real Codex's own commands none is.
	m := completionMachine(t, true)
	for typed, hidden := range map[string]string{"": "__complete ls rm use breadcrumbs why server cx", "claude": "ls rm use upload", "codex": "ls rm use login logout exec completion"} {
		offered := m.complete(append(strings.Fields(typed), "")...)
		for _, word := range strings.Fields(hidden) {
			if slices.Contains(offered, word) || len(offered) == 0 {
				t.Errorf("sr %s offers %q: %q", typed, word, offered)
			}
		}
	}
}

// On a machine with a box, an account slot also offers the names this
// machine's daemon says its peers hold (PATCHES §136), so `sr claude addr
// <TAB>` offers a server's Claude accounts: the owner's typo was a name one
// letter from one a server held. A machine without a box does not ask
// (PATCHES 17), and a daemon from before the route answers 404, which offers
// what this machine holds, as before (TestCompleteOffersWhatEachPositionTakes).
func TestCompleteOffersTheNamesServersHold(t *testing.T) {
	peerNames := []proxy.PeerAccountName{
		{Peer: "box", Provider: accounts.ProviderClaude, Name: "boxed"},
		{Peer: "box", Provider: accounts.ProviderCodex, Name: "carol@example.com"},
		{Peer: "box", Provider: accounts.ProviderClaude, Name: "work"},
	}
	boxed := completionMachine(t, true)
	boxed.daemon.peerNames = peerNames
	for _, tc := range []struct {
		words []string
		want  []string
	}{
		{[]string{"claude", "addr", ""}, []string{"boxed", "daemon-only", "personal", "work"}},
		{[]string{"claude", "remove", "b"}, []string{"boxed"}},
		{[]string{"remove", ""}, []string{"alice@example.com", "bob@example.com", "carol@example.com"}},
		{[]string{"codex", "add", "c"}, []string{"carol@example.com"}},
	} {
		if got := boxed.complete(tc.words...); !slices.Equal(got, tc.want) {
			t.Errorf("with a box, sr __complete %q = %q, want %q", tc.words, got, tc.want)
		}
	}
	if !boxed.daemon.sawMethod(http.MethodGet, proxy.PeerAccountNamesPath) {
		t.Error("a completion did not ask the daemon for its peers' names")
	}

	alone := completionMachine(t, false)
	alone.daemon.peerNames = peerNames
	if got := alone.complete("claude", "addr", ""); !slices.Equal(got, claudeNamesHere) {
		t.Errorf("without a box, sr __complete claude addr '' = %q, want %q", got, claudeNamesHere)
	}
	if alone.daemon.sawMethod(http.MethodGet, proxy.PeerAccountNamesPath) {
		t.Error("a completion without a box asked the daemon for its peers' names")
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
// asked.
func TestCompleteIsBoring(t *testing.T) {
	m := completionMachine(t, false)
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
		{[]string{"cx", "__complete", "statu"}, "status\n"},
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
	// Calibration, last: another command writes the log file.
	mainChild(t, "sr", "help")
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

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
)

// The verbs allowed after reading their code, run end to end in an ended
// session: each runs (no refusal), and HOME is as it was but for the Codex
// store's lock files, which any read of it takes. `subrouter accounts` is
// listAccounts and prints the account; `sr accounts` is the team-account verb
// and stays refused.
func TestEndedSessionRunsTheVerbsItAllows(t *testing.T) {
	for _, tc := range []struct {
		program string
		args    []string
		prints  string
	}{
		{"subrouter", []string{"accounts"}, "a@example.com"},
		// `sr codex list` is `sr list` (PATCHES §136), allowed like it.
		{"sr", []string{"codex", "list"}, "a@example.com"},
		{"sr", []string{"list", "codex"}, "a@example.com"},
		{"sr", []string{"daemon", "status"}, "UNREACHABLE"},
		{"sr", []string{"completion", "zsh"}, "#compdef sr"},
		// A command that may not run there is still explained.
		{"sr", []string{"claude", "help"}, "sr claude"},
		{"sr", []string{"logout", "--help"}, "sr logout"},
		{"sr", []string{"tenant"}, "sr tenant create"},
	} {
		t.Run(tc.program+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			home := seedEndedSessionHome(t)
			endLoginSession(t)
			before := snapshotTree(t, home)
			stdout, err := captureStdout(t, func() error { return runForProgram(tc.program, tc.args) })
			var refusal refusedCommand
			if errors.As(err, &refusal) {
				t.Fatalf("%s %s refused: %v", tc.program, strings.Join(tc.args, " "), err)
			}
			if err != nil {
				t.Fatalf("%s %s: %v", tc.program, strings.Join(tc.args, " "), err)
			}
			if !strings.Contains(stdout, tc.prints) {
				t.Fatalf("%s %s printed no %q:\n%s", tc.program, strings.Join(tc.args, " "), tc.prints, stdout)
			}
			if after := snapshotTree(t, home); !equalTrees(withoutLockFiles(before), withoutLockFiles(after)) {
				t.Fatalf("%s %s changed HOME:\n%s", tc.program, strings.Join(tc.args, " "), diffTrees(before, after))
			}
		})
	}
	home := seedEndedSessionHome(t)
	endLoginSession(t)
	before := snapshotTree(t, home)
	var refusal refusedCommand
	if err := runForProgram("sr", []string{"accounts"}); !errors.As(err, &refusal) {
		t.Fatalf("sr accounts (the team-account verb) in an ended session: %v, want the gate's refusal", err)
	}
	if after := snapshotTree(t, home); !equalTrees(before, after) {
		t.Fatalf("sr accounts changed HOME before it was refused:\n%s", diffTrees(before, after))
	}
}

// An https health probe would go through the platform verifier, which fails in
// such a shell at the handshake: UNREACHABLE would blame the server. It is not
// sent, so `sr daemon status` and `sr server status` make no TLS request here.
func TestHealthSendsNoTLSFromAnEndedSession(t *testing.T) {
	sandboxHostConfig(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = conn.Close()
		}
	}()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "https://"+listener.Addr().String()+"/v1")

	endLoginSession(t)
	var out bytes.Buffer
	if err := runServerHealth(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not checked (no TLS from this shell)") || accepted.Load() != 0 {
		t.Fatalf("health from an ended session: %d connections, printed:\n%s", accepted.Load(), out.String())
	}

	// Calibration: in a session that works the same probe connects, so the
	// zero above is the check and not a listener nothing could reach.
	loginSessionTrouble = func() string { return "" }
	out.Reset()
	if err := runServerHealth(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for accepted.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if accepted.Load() == 0 || strings.Contains(out.String(), "not checked") {
		t.Fatalf("health from a usable session: %d connections, printed:\n%s", accepted.Load(), out.String())
	}
}

// A refused command touches nothing: the state folder, ~/.codex and ~/.claude are as they were, under both names of the program. Which
// commands are refused is a column of the table (TestNoCommandActsAfterTheLoginHasEnded); an update is by what it is given.
func TestEndedSessionRefusesBeforeAnythingRuns(t *testing.T) {
	for line, writes := range map[string]bool{
		"sr claude use other": true, "sr storage local": true, "sr codex write tests": false, "sr update v9.9.9": false,
		"subrouter claude move work": false, "subrouter codex exec hi": false,
	} {
		t.Run(line, func(t *testing.T) {
			home, words := seedEndedSessionHome(t), strings.Fields(line)
			endLoginSession(t)
			before := snapshotTree(t, home)
			var refusal refusedCommand
			if err := runForProgram(words[0], words[1:]); !errors.As(err, &refusal) || !strings.HasPrefix(err.Error(), words[0]+" "+words[1]) {
				t.Fatalf("%v, want the gate's refusal", err)
			}
			if after := snapshotTree(t, home); !equalTrees(before, after) {
				t.Fatalf("something changed before it was refused:\n%s", diffTrees(before, after))
			}
			if !writes {
				return
			}
			loginSessionTrouble = func() string { return "" } // where it works, the same command writes
			if err := runForProgram(words[0], words[1:]); err != nil || equalTrees(before, snapshotTree(t, home)) {
				t.Fatalf("%v, and nothing changed: what is above proves nothing", err)
			}
		})
	}
}

// With team storage `sr status` asks cmux.com over TLS, which fails in such a
// shell too, so the refusal does not send anybody there.
func TestTheRefusalNamesStatusOnlyWhereItWorks(t *testing.T) {
	sandboxHostConfig(t)
	endLoginSession(t)
	refused := func() string {
		return fmt.Sprint(refuseInUnusableLoginSession("sr", "pick"))
	}
	if !strings.Contains(refused(), "`sr status` asks it and works here") {
		t.Errorf("with the logins here: %s", refused())
	}
	if err := broker.SaveConfig(os.Getenv("SUBROUTER_CLOUD_CONFIG"), broker.Config{
		BaseURL: "https://cmux.com", AccessToken: "stack-access", RefreshToken: "stack-refresh", TeamID: "team-a", CredentialSource: broker.CredentialSourceTeam,
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(refused(), "sr status") {
		t.Errorf("with team storage: %s", refused())
	}
}

// What a script reads: 2 for a command that was not begun, whose text names it,
// 1 for one that failed, and nothing more where its page has said why.
func TestCommandExitStatus(t *testing.T) {
	for _, tc := range []struct {
		err    error
		code   int
		prints string
	}{
		{refusedCommand("sr pick: refused"), 2, "sr pick: refused\n"},
		{errors.New("boom"), 1, "cx: boom\n"},
		{fmt.Errorf("sr: %w", errPlotNoNumbers), 1, ""},
	} {
		var out bytes.Buffer
		if code := commandExit(&out, "cx", tc.err); code != tc.code || out.String() != tc.prints {
			t.Errorf("%v: exit %d, printed %q; want %d and %q", tc.err, code, out.String(), tc.code, tc.prints)
		}
	}
}

// runMainChild is main() in a child of the test binary, with the login
// session ended, for TestARefusedVerbExitsTwoFromMain. argv is JSON, its
// program name included, so the child runs as sr, subrouter or cx. The
// parent's sandboxed environment (HOME, the store variables, an empty PATH) is
// the child's.
func runMainChild(argv string) {
	var args []string
	if err := json.Unmarshal([]byte(argv), &args); err != nil || len(args) == 0 {
		fmt.Fprintln(os.Stderr, "main child: bad argv:", argv, err)
		os.Exit(97)
	}
	loginSessionTrouble = func() string { return "this shell belongs to a macOS login session that has ended." }
	os.Args = args
	main()
	os.Exit(0)
}

// The exit status a script sees, from main() itself: 2 for a verb the gate
// refused, printed once, with no "subrouter:" or "cx:" prefix in front of a
// message that names the command; 1, with the prefix, for a verb that ran and
// failed. commandExit's own test holds the mapping; this one holds main's use
// of it, for `sr`, `subrouter` and `cx`, a link that upstream's users have and
// that means sr.
func TestARefusedVerbExitsTwoFromMain(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		argv   []string
		code   int
		stderr string
	}{
		{[]string{"sr", "pick"}, 2, "sr pick: refused"},
		{[]string{"subrouter", "claude", "move", "work"}, 2, "subrouter claude move: refused"},
		{[]string{"cx", "switch", "x@example.com"}, 2, "sr switch: refused"},
		// Calibration: allowed, and fails on its own (no account named).
		{[]string{"sr", "trace"}, 1, "subrouter: usage: sr trace <email>"},
	} {
		t.Run(strings.Join(tc.argv, " "), func(t *testing.T) {
			seedEndedSessionHome(t)
			argv, err := json.Marshal(tc.argv)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(binary, "-test.run=^$")
			cmd.Env = append(os.Environ(), "SUBROUTER_TEST_MAIN_CHILD="+string(argv))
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
			if code != tc.code || !strings.HasPrefix(stderr.String(), tc.stderr) {
				t.Fatalf("%s: exit %d, stderr %q; want exit %d and a message starting %q (stdout %q)",
					strings.Join(tc.argv, " "), code, stderr.String(), tc.code, tc.stderr, stdout.String())
			}
			if tc.code == 2 && (strings.Contains(stderr.String(), "subrouter: ") || strings.Contains(stderr.String(), "cx: ") ||
				strings.Count(stderr.String(), ": refused") != 1) {
				t.Fatalf("%s: the refusal is prefixed or printed twice: %q", strings.Join(tc.argv, " "), stderr.String())
			}
		})
	}
}

// Doctor says it before all else, since it explains every other line.
func TestDoctorSaysFailFirstInAnEndedSession(t *testing.T) {
	sandboxHostConfig(t)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1/v1")
	for _, ended := range []bool{false, true} {
		if ended {
			endLoginSession(t)
		}
		var out bytes.Buffer
		_ = runDoctorWith(t.Context(), nil, errors.New("no supervisor in this test"), accounts.DefaultCodexStore(), &out)
		if strings.HasPrefix(out.String(), "FAIL  login session") != ended {
			t.Fatalf("ended %v, and doctor says\n%s", ended, out.String())
		}
	}
}

// seedEndedSessionHome is a sandboxed HOME holding what the refused verbs
// would change: a Codex account, two Claude profiles and a box.
// PATH is empty, and the local daemon address is a closed port.
func seedEndedSessionHome(t *testing.T) string {
	t.Helper()
	home := sandboxHostConfig(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1/v1")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "a@example.com", AddedAt: time.Now().UTC().Format(time.RFC3339), Auth: testCodexAuth("a@example.com", "acct_a"),
	}); err != nil {
		t.Fatal(err)
	}
	claude := agentclaude.DefaultStore()
	for _, name := range []string{"work", "other"} {
		if _, err := claude.CreateProfile(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := claude.SetActiveProfile("work"); err != nil {
		t.Fatal(err)
	}
	boxesHere(t, config.Box{Name: "box", Address: "http://127.0.0.1:1", AdminToken: "t"})
	return home
}

// snapshotTree is every path under root with its mode and bytes.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		value := info.Mode().String()
		if info.Mode().IsRegular() {
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += " " + string(body)
		}
		tree[rel] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func equalTrees(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if other, ok := b[key]; !ok || other != value {
			return false
		}
	}
	return true
}

func diffTrees(before, after map[string]string) string {
	var lines []string
	for key, value := range after {
		if old, ok := before[key]; !ok {
			lines = append(lines, "+ "+key)
		} else if old != value {
			lines = append(lines, "~ "+key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			lines = append(lines, "- "+key)
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

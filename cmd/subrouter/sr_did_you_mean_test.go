package main

// "Did you mean" for a mistyped command (PATCHES §136). clig.dev: "If the user
// did something wrong and you can guess what they meant, suggest it", and
// "assuming what they meant can be dangerous". So a near miss is named and
// never run, the exit stays non-zero, and with no single near miss the answer
// is what it was.

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// A word one edit from exactly one command is answered on one line with that
// command, as the program typed spells it, and nothing runs: no launch path
// reaches the daemon or a server, and neither CLI starts.
func TestMistypedCommandNamesTheCommandItWasLikelyMeantToBe(t *testing.T) {
	for _, tc := range []struct {
		program string
		args    []string
		want    string
	}{
		{"sr", []string{"stauts"}, `unknown command "stauts". Did you mean: sr status`},
		{"subrouter", []string{"stauts"}, `unknown command "stauts". Did you mean: subrouter status`},
		{"cx", []string{"stauts"}, `unknown account command "stauts". Did you mean: cx status`},
		{"sr", []string{"swtich", "a@example.com"}, `unknown command "swtich". Did you mean: sr switch`},
		{"sr", []string{"codx"}, `unknown command "codx". Did you mean: sr codex`},
		{"sr", []string{"tenat", "list"}, `unknown command "tenat". Did you mean: sr tenant`},
		{"sr", []string{"claude", "lits"}, "unknown command: sr claude lits. Did you mean: sr claude list"},
		{"cx", []string{"claude", "lits"}, "unknown command: cx claude lits. Did you mean: cx claude list"},
		{"sr", []string{"claude", "mvoe", "work"}, "unknown command: sr claude mvoe. Did you mean: sr claude move"},
		{"sr", []string{"claude", "lgoin"}, "unknown command: sr claude lgoin. Did you mean: sr claude login"},
		// A command in another case is the same near miss: it has no typo,
		// and nothing about it is guessed.
		{"sr", []string{"Status"}, `unknown command "Status". Did you mean: sr status`},
		{"sr", []string{"STATUS"}, `unknown command "STATUS". Did you mean: sr status`},
		{"cx", []string{"Status"}, `unknown account command "Status". Did you mean: cx status`},
		{"sr", []string{"Codex", "ad", "a@example.com"}, `unknown command "Codex". Did you mean: sr codex`},
	} {
		t.Run(tc.program+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			m := newGrammarMachine(t, true, "home")
			var out string
			var err error
			if tc.program == "cx" {
				out, err = m.runCX(tc.args...)
			} else {
				out, err = m.run(tc.program, tc.args...)
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v\nwant %s\n%s", err, tc.want, out)
			}
			m.requireDaemonUntouched()
			if seen := m.boxes["home"].seen(); len(seen) > 0 {
				t.Fatalf("reached the server: %v", seen)
			}
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Fatalf("the real Codex CLI ran: %v", runs)
			}
			if runs := m.claudeInvocations(); runs != "" {
				t.Fatalf("the real Claude CLI ran: %s", runs)
			}
		})
	}
}

// `sr claude lits` on a machine whose pool is its own (no server, so the
// credential source is local) took the launch path and answered that no
// profile is named "lits". It now answers as the other storage does, before
// any launch.
func TestMistypedClaudeVerbIsAnsweredBeforeTheLaunchPathOnEveryStorage(t *testing.T) {
	m := newGrammarMachine(t, false)
	_, err := m.run("sr", "claude", "lits")
	if want := "unknown command: sr claude lits. Did you mean: sr claude list"; err == nil || err.Error() != want {
		t.Fatalf("got %v\nwant %s", err, want)
	}
	m.requireDaemonUntouched()
}

// A word a profile answers to is that profile's launch, as before, even when
// it is one edit from a verb: the typo help never takes a launch away.
func TestClaudeProfileNamedLikeAVerbStillLaunches(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	m.addOAuthProfile("lits")
	before := m.claudeInvocations()
	_, err := m.run("sr", "claude", "lits")
	if err != nil && strings.Contains(err.Error(), "Did you mean") {
		t.Fatalf("a profile's own name was answered as a typo: %v", err)
	}
	if m.claudeInvocations() == before {
		t.Fatalf("Claude was not launched on the profile: %v", err)
	}
}

// With no single near miss the answer is what it was: a word near nothing, a
// word as near two commands (add and addr), a near miss of a command no help
// shows (breadcrumbs is an alias of trace), a blank or one-letter word, which
// is one edit from g, the command that switches the account (`sr "$ACCOUNT"`
// with the variable unset must not be told to run it), and, on a machine with
// no remote.key, a near miss of a remote command, which is answered as any
// typo and names nothing remote (PATCHES 17).
func TestCommandWithNoSingleNearMissIsAnsweredAsBefore(t *testing.T) {
	keyed := newGrammarMachine(t, true, "home")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"zzzz"}, `unknown command "zzzz"`},
		{[]string{"adr", "claude"}, `unknown command "adr"`},
		{[]string{"breadcrums", "a@example.com"}, `unknown command "breadcrums"`},
		{[]string{"--stauts"}, `unknown command "--stauts"`},
		{[]string{""}, `unknown command ""`},
		{[]string{" "}, `unknown command " "`},
		{[]string{"h"}, `unknown command "h"`},
		{[]string{"G"}, `unknown command "G"`},
	} {
		if _, err := keyed.run("sr", tc.args...); err == nil || err.Error() != tc.want {
			t.Errorf("sr %q: %v\nwant %s", tc.args, err, tc.want)
		}
	}
	for _, word := range []string{"", "h"} {
		if _, err := keyed.runCX(word); err == nil || !strings.HasPrefix(err.Error(), "unknown account command \""+word+"\"\nsr - Manage") {
			t.Errorf("cx %q: %v", word, err)
		}
	}
	// Legacy storage reaches claudeRunner, which answers with the help.
	if _, err := keyed.run("sr", "claude", "zzzz"); err == nil ||
		!strings.HasPrefix(err.Error(), "unknown command: sr claude zzzz\nsr claude - Manage local profiles") {
		t.Errorf("sr claude zzzz: %v", err)
	}
	if _, err := keyed.runCX("zzzz"); err == nil || !strings.HasPrefix(err.Error(), "unknown account command \"zzzz\"\nsr - Manage") {
		t.Errorf("cx zzzz: %v", err)
	}

	keyless := newGrammarMachine(t, false)
	for _, args := range [][]string{{"tenat", "list"}, {"servr"}, {"peerr", "list"}, {""}, {"h"}} {
		_, err := keyless.run("sr", args...)
		if want := `unknown command "` + args[0] + `"`; err == nil || err.Error() != want {
			t.Errorf("keyless sr %s: %v\nwant %s", strings.Join(args, " "), err, want)
		}
	}
	for _, args := range [][]string{{"claude", "mvoe", "work"}, {"claude", "puhs"}} {
		_, err := keyless.run("sr", args...)
		if err == nil {
			t.Fatalf("keyless sr %s: no error", strings.Join(args, " "))
		}
		lower := strings.ToLower(err.Error())
		for _, token := range []string{"did you mean", "server", "remote", "move", "push"} {
			if regexp.MustCompile(`(^|[^a-z])` + token + `([^a-z]|$)`).MatchString(lower) {
				t.Errorf("keyless sr %s named %q: %v", strings.Join(args, " "), token, err)
			}
		}
	}
}

// `sr claude LIST`, or any Claude verb in another case, never launches Claude
// (PATCHES §136). The dispatch matches verbs as typed, so it took the word for
// a profile and launched Claude. It is answered as `sr Status` is, with the
// verb as the help spells it; an alias (ls), or a verb this machine's help
// does not show (move, on a machine with no remote.key), offers nothing, and
// still nothing runs.
func TestClaudeVerbInAnotherCaseNeverLaunches(t *testing.T) {
	for _, tc := range []struct {
		keyed   bool
		program string
		args    []string
		want    string
	}{
		{true, "sr", []string{"claude", "LIST"}, "unknown command: sr claude LIST. Did you mean: sr claude list"},
		{true, "sr", []string{"claude", "List"}, "unknown command: sr claude List. Did you mean: sr claude list"},
		{true, "subrouter", []string{"claude", "LIST"}, "unknown command: subrouter claude LIST. Did you mean: subrouter claude list"},
		{true, "cx", []string{"claude", "LIST"}, "unknown command: cx claude LIST. Did you mean: cx claude list"},
		{true, "sr", []string{"claude", "Remove", "work"}, "unknown command: sr claude Remove. Did you mean: sr claude remove"},
		{true, "sr", []string{"claude", "ADDR", "a@example.com"}, "unknown command: sr claude ADDR. Did you mean: sr claude addr"},
		{true, "sr", []string{"claude", "Run", "work"}, "unknown command: sr claude Run. Did you mean: sr claude run"},
		{true, "sr", []string{"claude", "MOVE", "work"}, "unknown command: sr claude MOVE. Did you mean: sr claude move"},
		{true, "sr", []string{"claude", "LS"}, "unknown command: sr claude LS\nsr claude - Manage local profiles"},
		{false, "sr", []string{"claude", "LIST"}, "unknown command: sr claude LIST. Did you mean: sr claude list"},
		{false, "sr", []string{"claude", "MOVE", "work"}, "unknown command: sr claude MOVE\nsr claude - Manage local profiles"},
	} {
		t.Run(fmt.Sprintf("keyed=%v %s %s", tc.keyed, tc.program, strings.Join(tc.args, " ")), func(t *testing.T) {
			var m *grammarMachine
			if tc.keyed {
				m = newGrammarMachine(t, true, "home")
			} else {
				m = newGrammarMachine(t, false)
			}
			// A profile the word is part of: the launch took it.
			m.addOAuthProfile("worklist")
			before := m.claudeInvocations()
			var out string
			var err error
			if tc.program == "cx" {
				out, err = m.runCX(tc.args...)
			} else {
				out, err = m.run(tc.program, tc.args...)
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("got %v\nwant %s\n%s", err, tc.want, out)
			}
			if !strings.Contains(tc.want, "\n") && err.Error() != tc.want {
				t.Fatalf("got %v\nwant exactly %s", err, tc.want)
			}
			if !tc.keyed && strings.Contains(strings.ToLower(err.Error()), "did you mean: sr claude move") {
				t.Fatalf("a keyless machine offered a remote verb: %v", err)
			}
			if runs := strings.TrimPrefix(m.claudeInvocations(), before); runs != "" {
				t.Fatalf("the real Claude CLI ran: %s", runs)
			}
			m.requireDaemonUntouched()
		})
	}
}

// `sr codex ad a@example.com` was sent to the real Codex CLI as the prompt
// "ad a@example.com". A bare word one edit from exactly one Codex account
// verb is refused, nothing is launched, and the answer names the verb and the
// way to send the word as a prompt anyway.
func TestCodexAccountVerbTypoIsRefusedBeforeTheLauncher(t *testing.T) {
	for _, tc := range []struct {
		program string
		args    []string
		want    string
	}{
		{"sr", []string{"codex", "ad", "a@example.com"},
			"\"ad\" is not a Codex account command. Did you mean: sr codex add\nTo send \"ad\" to Codex as a prompt: sr codex -- ad"},
		{"cx", []string{"codex", "ad", "a@example.com"},
			"\"ad\" is not a Codex account command. Did you mean: cx codex add\nTo send \"ad\" to Codex as a prompt: cx codex -- ad"},
		{"subrouter", []string{"codex", "lsit"},
			"\"lsit\" is not a Codex account command. Did you mean: subrouter codex list\nTo send \"lsit\" to Codex as a prompt: subrouter codex -- lsit"},
		{"sr", []string{"codex", "rest", "a@example.com"},
			"\"rest\" is not a Codex account command. Did you mean: sr codex reset\nTo send \"rest\" to Codex as a prompt: sr codex -- rest"},
	} {
		t.Run(tc.program+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			m := newGrammarMachine(t, false)
			var err error
			if tc.program == "cx" {
				_, err = m.runCX(tc.args...)
			} else {
				_, err = m.run(tc.program, tc.args...)
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v\nwant %s", err, tc.want)
			}
			if runs := m.codexInvocations(); len(runs) > 0 {
				t.Fatalf("the real Codex CLI ran: %v", runs)
			}
			m.requireDaemonUntouched()
		})
	}
}

// Everything else under `sr codex` still reaches Codex: a prompt with a space,
// a word the real Codex CLI knows, a word near no account verb (port is two
// edits from import) or as near two,
// a word after Codex's own options, and anything after --.
func TestCodexPromptsThatAreNoVerbTypoStillLaunch(t *testing.T) {
	for _, args := range [][]string{
		{"codex", "fix the tests"},
		{"codex", "exec", "ad"},
		{"codex", "resume"},
		{"codex", "fix"},
		{"codex", "port"},
		{"codex", "--", "ad"},
		{"codex", "-m", "o3", "ad"},
		{"codex", "a", "b"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			m := newGrammarMachine(t, false)
			if out, err := m.run("sr", args...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if runs := m.codexInvocations(); len(runs) != 1 {
				t.Fatalf("Codex ran %d times (%v); want one launch", len(runs), runs)
			}
		})
	}
}

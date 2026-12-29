package main

// "Did you mean" for a mistyped command (PATCHES §136). clig.dev: "If the user
// did something wrong and you can guess what they meant, suggest it", and
// "assuming what they meant can be dangerous". So a near miss is named and
// never run, the exit stays non-zero, and with no single near miss the answer
// is what it was.

import (
	"fmt"
	"net/http"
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
		{"sr", []string{"swtich", "a@example.com"}, `unknown command "swtich". Did you mean: sr switch`},
		{"sr", []string{"codx"}, `unknown command "codx". Did you mean: sr codex`},
		{"sr", []string{"tenat", "list"}, `unknown command "tenat". Did you mean: sr tenant`},
		{"sr", []string{"claude", "lits"}, "unknown command: sr claude lits. Did you mean: sr claude list"},
		{"sr", []string{"daemon", "strat"}, "unknown command: sr daemon strat. Did you mean: sr daemon start"},
		{"sr", []string{"instal-daemon"}, `unknown command "instal-daemon". Did you mean: sr install-daemon`},
		{"sr", []string{"move", "work"}, `unknown command "move". Did you mean: sr claude move`},
		{"sr", []string{"claude", "mvoe", "work"}, "unknown command: sr claude mvoe. Did you mean: sr claude move"},
		{"sr", []string{"claude", "lgoin"}, "unknown command: sr claude lgoin. Did you mean: sr claude login"},
		// A command in another case is the same near miss: it has no typo,
		// and nothing about it is guessed.
		{"sr", []string{"Status"}, `unknown command "Status". Did you mean: sr status`},
		{"sr", []string{"STATUS"}, `unknown command "STATUS". Did you mean: sr status`},
		{"sr", []string{"Codex", "ad", "a@example.com"}, `unknown command "Codex". Did you mean: sr codex`},
	} {
		t.Run(tc.program+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			alone := newGrammarMachine(t) // where credentials stay here, a launch takes another way
			if _, err := alone.run(tc.program, tc.args...); err == nil {
				t.Fatal("without a box it goes through")
			}
			if !strings.HasSuffix(tc.want, " move") { // which nobody has heard of there
				alone.requireDaemonUntouched()
			}
			m := newGrammarMachine(t, "home")
			out, err := m.run(tc.program, tc.args...)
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

// A word a profile answers to is that profile's launch, as before, even when
// it is one edit from a verb: the typo help never takes a launch away.
func TestClaudeProfileNamedLikeAVerbStillLaunches(t *testing.T) {
	m := newGrammarMachine(t, "home")
	t.Setenv("SUBROUTER_CODEX_SERVER", "") // which names a box, and no launch goes to one
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", healthServer(t, http.StatusOK).URL)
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

// Nothing is guessed for a word near nothing, or as near two commands (add and addr), for a near miss of a command that no help shows
// (breadcrumbs), nor for a blank word or one letter, which is one edit from g, the command that switches the account: `sr "$ACCOUNT"`
// with the variable unset must not be told to run it. A machine without a box is offered no command that needs one.
func TestCommandWithNoSingleNearMissIsGuessedAtByNobody(t *testing.T) {
	boxed := newGrammarMachine(t, "home")
	for _, args := range [][]string{{"zzzz"}, {"adr", "claude"}, {"breadcrums", "a@example.com"}, {"--stauts"}, {""}, {" "}, {"h"}, {"G"}, {"claude", "zzzz"}} {
		if _, err := boxed.run("sr", args...); err == nil || !strings.HasPrefix(err.Error(), "unknown command") || strings.Contains(err.Error(), "Did you mean") {
			t.Errorf("sr %q: %v", args, err)
		}
	}
	alone := newGrammarMachine(t)
	for _, args := range [][]string{{"claude", "mvoe", "work"}, {"claude", "MOVE", "work"}, {"claude", "puhs"}, {"move", "work"}} {
		if _, err := alone.run("sr", args...); err == nil || strings.Contains(err.Error(), "Did you mean") {
			t.Errorf("without a box, sr %s: %v", strings.Join(args, " "), err)
		}
	}
}

// `sr claude LIST`, or any Claude verb in another case, never launches Claude
// (PATCHES §136). The dispatch matches verbs as typed, so it took the word for
// a profile and launched Claude. It is answered as `sr Status` is, with the
// verb as the help spells it.
func TestClaudeVerbInAnotherCaseNeverLaunches(t *testing.T) {
	for _, tc := range []struct {
		boxed   bool
		program string
		args    []string
		want    string
	}{
		{true, "sr", []string{"claude", "LIST"}, "unknown command: sr claude LIST. Did you mean: sr claude list"},
		{true, "sr", []string{"claude", "List"}, "unknown command: sr claude List. Did you mean: sr claude list"},
		{true, "subrouter", []string{"claude", "LIST"}, "unknown command: subrouter claude LIST. Did you mean: subrouter claude list"},
		{true, "sr", []string{"claude", "Remove", "work"}, "unknown command: sr claude Remove. Did you mean: sr claude remove"},
		{true, "sr", []string{"claude", "ADDR", "a@example.com"}, "unknown command: sr claude ADDR. Did you mean: sr claude addr"},
		{true, "sr", []string{"claude", "Run", "work"}, "unknown command: sr claude Run. Did you mean: sr claude run"},
		{true, "sr", []string{"claude", "MOVE", "work"}, "unknown command: sr claude MOVE. Did you mean: sr claude move"},
		{true, "sr", []string{"claude", "LS"}, "unknown command: sr claude LS. Did you mean: sr claude list"},
		{false, "sr", []string{"claude", "LIST"}, "unknown command: sr claude LIST. Did you mean: sr claude list"},
		{false, "sr", []string{"claude", "MOVE", "work"}, "unknown command: sr claude MOVE"},
	} {
		t.Run(fmt.Sprintf("with a box=%v %s %s", tc.boxed, tc.program, strings.Join(tc.args, " ")), func(t *testing.T) {
			m := newGrammarMachine(t)
			if tc.boxed {
				m = newGrammarMachine(t, "home")
			}
			// A profile the word is part of: the launch took it.
			m.addOAuthProfile("worklist")
			before := m.claudeInvocations()
			out, err := m.run(tc.program, tc.args...)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v\nwant %s\n%s", err, tc.want, out)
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
		{"subrouter", []string{"codex", "lsit"},
			"\"lsit\" is not a Codex account command. Did you mean: subrouter codex list\nTo send \"lsit\" to Codex as a prompt: subrouter codex -- lsit"},
		{"sr", []string{"codex", "rest", "a@example.com"},
			"\"rest\" is not a Codex account command. Did you mean: sr codex reset\nTo send \"rest\" to Codex as a prompt: sr codex -- rest"},
	} {
		t.Run(tc.program+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			m := newGrammarMachine(t)
			_, err := m.run(tc.program, tc.args...)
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
			m := newGrammarMachine(t)
			if out, err := m.run("sr", args...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if runs := m.codexInvocations(); len(runs) != 1 {
				t.Fatalf("Codex ran %d times (%v); want one launch", len(runs), runs)
			}
		})
	}
}

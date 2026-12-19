package main

import (
	"strings"
	"testing"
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
// `sr codex isolation-check` (PATCHES §47), and so may it in any case.
func TestEndedSessionAllowsAccountWordsInAnyCase(t *testing.T) {
	sandboxHostConfig(t)
	unlockRemoteGate(t)
	for _, args := range [][]string{{"codex", "Reset", "x@example.com"}, {"codex", "ISOLATION-CHECK", "--json"}} {
		if !mainVerbAllowedInEndedSession("sr", args) {
			t.Errorf("sr %s is refused in an ended login session; its lower-case spelling is allowed", strings.Join(args, " "))
		}
	}
	if mainVerbAllowedInEndedSession("sr", []string{"codex", "Migrate-Isolation"}) {
		t.Error("sr codex Migrate-Isolation is allowed in an ended login session")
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

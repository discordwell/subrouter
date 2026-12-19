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

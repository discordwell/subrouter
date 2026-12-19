package main

import (
	"context"
	"strings"
	"testing"
)

// The pin of a Codex add is the address itself (PATCHES §136). A display form
// such as `Alice <a@example.com>` passed the shape check, the browser login
// ran, and only then was the login refused as "expected Alice
// <a@example.com>". It is refused before any login, naming the address.
func TestCodexAddPinIsABareAddress(t *testing.T) {
	for _, args := range [][]string{
		{"codex", "add", "<a@example.com>"},
		{"codex", "add", "Alice <a@example.com>"},
		{"add", "codex", "--email", "<a@example.com>"},
		{"codex", "add", "--email=Alice <a@example.com>"},
	} {
		m := newGrammarMachine(t, false)
		_, err := m.run("sr", args...)
		typed := args[len(args)-1]
		typed = strings.TrimPrefix(typed, "--email=")
		want := "usage: sr codex add [<email>] [--device-auth]: \"" + typed + "\" is not a bare email; give the address alone: a@example.com"
		if err == nil || err.Error() != want {
			t.Errorf("sr %q: %v\nwant %s", args, err, want)
		}
		if runs := m.codexInvocations(); len(runs) > 0 {
			t.Errorf("sr %q started a login: %v", args, runs)
		}
	}

	// A server add parses with the same function.
	runner, fake, box := newCodexBoxMachine(t, "a@example.com")
	err := runner.run(context.Background(), []string{"codex", "add", "Alice <a@example.com>"})
	if err == nil || !strings.Contains(err.Error(), "is not a bare email") {
		t.Errorf("server add of a display form: %v", err)
	}
	if fake.hasCommand("codex", "login") || box.imported() {
		t.Error("the server add started a login or uploaded")
	}
}

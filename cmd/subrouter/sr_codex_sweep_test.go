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

// `sr add <email>` names no provider. With a server selected it answers as it
// does on this machine's pool, naming the Codex add that takes the email, and
// a word that is no provider gets the usage error it got before PATCHES §136,
// not a Codex message about emails. It ran a pinned Codex login to the server
// and told `sr add qwen` that "qwen" is not an email.
func TestAddWithoutAProviderWordAnswersAlikeEverywhere(t *testing.T) {
	const want = "unknown provider \"fresh@example.com\"; a Codex account is added with 'sr codex add fresh@example.com'"
	m := newGrammarMachine(t, false)
	if _, err := m.run("sr", "add", "fresh@example.com"); err == nil || err.Error() != want {
		t.Errorf("sr add <email> on this machine's pool: %v\nwant %s", err, want)
	}
	if runs := m.codexInvocations(); len(runs) > 0 {
		t.Errorf("sr add <email> started a login: %v", runs)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"add", "fresh@example.com"}, want},
		{[]string{"add", "fresh@example.com", "--device-auth"}, want},
		{[]string{"add", "qwen"}, "usage: sr codex add [<email>] [--device-auth]: unexpected arguments: qwen"},
		{[]string{"add", "anthropic-key"}, "usage: sr codex add [<email>] [--device-auth]: unexpected arguments: anthropic-key"},
	} {
		runner, fake, box := newCodexBoxMachine(t, "fresh@example.com")
		err := runner.run(context.Background(), tc.args)
		if err == nil || err.Error() != tc.want {
			t.Errorf("sr %s with a server selected: %v\nwant %s", strings.Join(tc.args, " "), err, tc.want)
		}
		if fake.hasCommand("codex", "login") || box.imported() {
			t.Errorf("sr %s with a server selected started a login or uploaded", strings.Join(tc.args, " "))
		}
	}

	// The Codex add itself still reaches the server, with or without a pin.
	for _, args := range [][]string{{"add", "--device-auth"}, {"add", "codex", "fresh@example.com"}} {
		runner, _, box := newCodexBoxMachine(t, "fresh@example.com")
		if err := runner.run(context.Background(), args); err != nil || !box.imported() {
			t.Errorf("sr %s with a server selected: %v, uploaded %v", strings.Join(args, " "), err, box.imported())
		}
	}
}

package main

// PATCHES §136: removal from a server names its provider. `sr claude remove
// <name> --server <s>` removes the server's Claude account and no Codex one,
// and says what the server says it removed. Every test drives runForProgram
// against grammar boxes whose DELETE searches as the real route does.

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// requireOnlyDeletes fails when the box saw anything but DELETEs of the
// accounts route: a removal must not need a list, which the account-import
// token cannot read.
func requireOnlyDeletes(t *testing.T, box *grammarBox) {
	t.Helper()
	seen := box.seen()
	if len(seen) == 0 {
		t.Fatal("the box saw no request")
	}
	for _, request := range seen {
		if request != http.MethodDelete+" /_subrouter/accounts" {
			t.Fatalf("the removal sent %q; want only the DELETE (requests: %v)", request, seen)
		}
	}
}

// The regression: the server's DELETE took a Codex record whose email merely
// contains the Claude name, before the Claude profile, and the command
// printed `Removed "work" from home.` either way.
func TestClaudeRemoveServerLeavesACodexAccountWhoseEmailContainsTheName(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	box := m.boxes["home"]
	box.plant("work")
	box.plantCodex(t, "worker@example.com", "worker@example.com")

	out, err := m.run("sr", "claude", "remove", "work", "--server", "home")
	if err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if keys := box.codexKeys(t); !slices.Equal(keys, []string{"worker@example.com"}) {
		t.Fatalf("the server's Codex accounts are %v; removing Claude work took worker@example.com", keys)
	}
	if _, ok := box.holds("work"); ok {
		t.Fatal("the server still holds the Claude account")
	}
	if !strings.Contains(out, "Removed Claude account work from server home.") {
		t.Fatalf("output does not say what the server removed:\n%s", out)
	}
	requireOnlyDeletes(t, box)
	m.requireDaemonUntouched()
}

// A server older than §136 ignores provider=claude. Its reply still says it
// removed from the Codex store, and the command says so plainly, and that the
// server needs this build, rather than claiming a Claude-only removal.
func TestClaudeRemoveServerSaysAnOlderBuildRemovedACodexAccount(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	box := m.boxes["home"]
	box.olderBuild = true
	box.plant("work")
	box.plantCodex(t, "worker@example.com", "worker@example.com")

	out, err := m.run("sr", "claude", "remove", "work", "--server", "home")
	if err == nil || !strings.Contains(err.Error(), `server home also removed a Codex account matching "work"`) ||
		!strings.Contains(err.Error(), "the server needs this build") {
		t.Fatalf("an older build's Codex removal was not said: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Removed Claude account work from server home.") {
		t.Fatalf("the Claude half of the removal was not said:\n%s", out)
	}

	box.plantCodex(t, "worker@example.com", "worker@example.com")
	out, err = m.run("sr", "claude", "remove", "work", "--server", "home")
	if err == nil || !strings.Contains(err.Error(), `server home has no Claude account named "work", but it removed a Codex account matching "work"`) {
		t.Fatalf("an older build that removed only a Codex account: %v\n%s", err, out)
	}
	if strings.Contains(out, "Removed Claude account") {
		t.Fatalf("claimed a Claude removal the server did not report:\n%s", out)
	}
}

// A name the server does not hold as a Claude account is a not-found, even
// when a Codex email there contains it.
func TestClaudeRemoveServerOfANameOnlyACodexEmailContains(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	box := m.boxes["home"]
	box.plantCodex(t, "worker@example.com", "worker@example.com")
	out, err := m.run("sr", "claude", "remove", "work", "--server", "home")
	if err == nil || !strings.Contains(err.Error(), `server home has no Claude account named "work"`) {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if keys := box.codexKeys(t); !slices.Equal(keys, []string{"worker@example.com"}) {
		t.Fatalf("the server's Codex accounts are %v", keys)
	}
}

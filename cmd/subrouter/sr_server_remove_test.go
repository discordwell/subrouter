package main

// PATCHES §136: removal from a server names its provider. `sr claude remove
// <name> --server <s>` removes the server's Claude account and no Codex one,
// and says what the server says it removed. Every test drives runForProgram
// against grammar boxes whose DELETE searches as the real route does.

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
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

// plantLocalCodex stores a Codex OAuth account in this machine's pool.
func plantLocalCodex(t *testing.T, key, login string) {
	t.Helper()
	if err := accounts.DefaultCodexStore().SaveStored(accounts.StoredCodexAccount{
		Email: key, Provider: accounts.ProviderCodex, Auth: testCodexAuth(login, "acct-"+key),
	}); err != nil {
		t.Fatal(err)
	}
}

func localCodexKeys(t *testing.T) []string {
	t.Helper()
	stored, err := accounts.DefaultCodexStore().ListStored()
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for _, account := range stored {
		keys = append(keys, account.Email)
	}
	return keys
}

// With a server selected (the default server, or SUBROUTER_CODEX_SERVER),
// `sr remove <account>` removes that Codex account from that server, by its
// whole name and by the name views print, with the DELETE alone. It used to
// answer "this command has no remote-safe implementation yet". This
// machine's copy and the server's Claude account of the same name stay.
func TestRemoveWithAServerSelectedRemovesTheCodexAccountThere(t *testing.T) {
	m := newGrammarMachine(t, true, "home", "box2")
	home, box2 := m.boxes["home"], m.boxes["box2"]
	home.plantCodex(t, "alice@example.com", "alice@example.com")
	home.plantCodex(t, "codex-owner-2222", "bob@example.com")
	home.plant("alice@example.com")
	box2.plantCodex(t, "carol@example.com", "carol@example.com")
	plantLocalCodex(t, "alice@example.com", "alice@example.com")

	out, err := m.run("sr", "remove", "alice@example.com")
	if err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Removed Codex account alice@example.com from server home.") {
		t.Fatalf("output:\n%s", out)
	}
	if keys := home.codexKeys(t); !slices.Equal(keys, []string{"codex-owner-2222"}) {
		t.Fatalf("home's Codex accounts are %v, want only codex-owner-2222", keys)
	}
	if _, ok := home.holds("alice@example.com"); !ok {
		t.Fatal("a Codex removal took the server's Claude account of the same name")
	}
	if keys := localCodexKeys(t); !slices.Equal(keys, []string{"alice@example.com"}) {
		t.Fatalf("this machine's Codex accounts are %v; a server removal touched them", keys)
	}
	requireOnlyDeletes(t, home)

	// Named by its stored key, it is reported by the name views print for it,
	// its login email (§87), never the key.
	out, err = m.run("sr", "rm", "codex-owner-2222")
	if err != nil || !strings.Contains(out, "Removed Codex account bob@example.com") || !strings.Contains(out, "from server home.") ||
		strings.Contains(out, "codex-owner-2222") {
		t.Fatalf("remove by key: %v\n%s", err, out)
	}

	t.Setenv("SUBROUTER_CODEX_SERVER", "box2")
	out, err = m.run("sr", "remove", "carol@example.com")
	if err != nil || !strings.Contains(out, "Removed Codex account carol@example.com from server box2.") {
		t.Fatalf("remove on SUBROUTER_CODEX_SERVER=box2: %v\n%s", err, out)
	}
	if keys := box2.codexKeys(t); len(keys) != 0 {
		t.Fatalf("box2 still holds %v", keys)
	}
	m.requireDaemonUntouched()
}

// A fragment is not a name on a server either, and an extra positional is a
// usage error that sends nothing.
func TestRemoveWithAServerSelectedTakesOnlyAWholeName(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	home := m.boxes["home"]
	home.plantCodex(t, "worker@example.com", "worker@example.com")

	out, err := m.run("sr", "remove", "work")
	if err == nil || !strings.Contains(err.Error(), `server home has no Codex account named "work"`) ||
		!strings.Contains(err.Error(), "SUBROUTER_CODEX_SERVER=local sr remove work") {
		t.Fatalf("a fragment: %v\n%s", err, out)
	}
	if keys := home.codexKeys(t); !slices.Equal(keys, []string{"worker@example.com"}) {
		t.Fatalf("a fragment removed %v", keys)
	}

	home.mu.Lock()
	home.requests = nil
	home.mu.Unlock()
	if _, err := m.run("sr", "remove", "worker@example.com", "extra"); err == nil ||
		!strings.Contains(err.Error(), "usage: sr remove <account>") {
		t.Fatalf("an extra positional: %v", err)
	}
	if seen := home.seen(); len(seen) != 0 {
		t.Fatalf("a usage error reached the server: %v", seen)
	}
}

// A server older than §136 ignores provider=codex: it matches a Codex
// account loosely and also removes a Claude account of the name. The command
// does not claim an exact match it cannot know, and says what else went.
func TestRemoveWithAServerSelectedOnAnOlderBuild(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	home := m.boxes["home"]
	home.olderBuild = true
	home.plantCodex(t, "worker@example.com", "worker@example.com")

	out, err := m.run("sr", "remove", "worker@example.com")
	if err != nil || !strings.Contains(out, `Removed the Codex account matching "worker@example.com" from server home.`) ||
		!strings.Contains(out, "server home runs an older build") {
		t.Fatalf("older build: %v\n%s", err, out)
	}

	home.plantCodex(t, "dup@example.com", "dup@example.com")
	home.plant("dup@example.com")
	out, err = m.run("sr", "remove", "dup@example.com")
	if err == nil || !strings.Contains(err.Error(), `server home also removed its Claude account named "dup@example.com"`) ||
		!strings.Contains(err.Error(), "the server needs this build") {
		t.Fatalf("an older build's Claude removal was not said: %v\n%s", err, out)
	}
}

// Keyless (PATCHES 17), no server can be selected: SUBROUTER_CODEX_SERVER and
// a servers.json are ignored, and `sr remove` removes from this machine.
func TestRemoveOnAKeylessMachineStaysLocal(t *testing.T) {
	m := newGrammarMachine(t, false)
	box := startGrammarBox(t, "home")
	writeServersJSON(t, fmt.Sprintf(`{"default":"home","servers":[{"name":"home","url":%q,"adminToken":"t"}]}`, box.URL))
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	box.plantCodex(t, "alice@example.com", "alice@example.com")
	plantLocalCodex(t, "alice@example.com", "alice@example.com")

	out, err := m.run("sr", "remove", "alice@example.com")
	if err != nil || !strings.Contains(out, "Removed account: alice@example.com") {
		t.Fatalf("keyless remove: %v\n%s", err, out)
	}
	if keys := localCodexKeys(t); len(keys) != 0 {
		t.Fatalf("this machine still holds %v", keys)
	}
	if seen := box.seen(); len(seen) != 0 {
		t.Fatalf("a keyless remove reached a server: %v", seen)
	}
	if strings.Contains(strings.ToLower(out), "server") {
		t.Fatalf("a keyless remove named a server:\n%s", out)
	}
}

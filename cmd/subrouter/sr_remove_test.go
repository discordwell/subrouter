package main

// PATCHES §136: a removal knows its provider and takes a whole name. `sr
// claude remove <name> --server <s>` removes the server's Claude account and no
// Codex one; with a server selected, `sr remove <account>` removes that
// server's Codex account; either says what the server says it removed. Local
// `sr remove` never removes by a fragment. Every test drives runForProgram,
// against grammar boxes whose DELETE searches as the real route does.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/proxy"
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

// A blank name or a flag is not an account: `remove` answers its usage and
// reads nothing. With a server selected, `sr remove --help` used to send a
// DELETE for "--help" and then suggest removing "--help" locally; on this
// machine `sr remove ""` suggested every account as a near miss.
func TestRemoveRefusesABlankOrFlagName(t *testing.T) {
	cases := [][]string{{"remove", "--help"}, {"remove", "-h"}, {"rm", ""}, {"remove", "  "}}
	t.Run("server selected", func(t *testing.T) {
		m := newGrammarMachine(t, true, "home")
		home := m.boxes["home"]
		home.plantCodex(t, "worker@example.com", "worker@example.com")
		for _, args := range cases {
			if out, err := m.run("sr", args...); err == nil || err.Error() != "usage: sr remove <account>" {
				t.Fatalf("sr %q: %v\n%s", args, err, out)
			}
		}
		if seen := home.seen(); len(seen) != 0 {
			t.Fatalf("a usage error reached the server: %v", seen)
		}
	})
	t.Run("this machine", func(t *testing.T) {
		m := newGrammarMachine(t, false)
		plantLocalCodex(t, "worker@example.com", "worker@example.com")
		for _, args := range cases {
			if out, err := m.run("sr", args...); err == nil || err.Error() != "usage: sr remove <account>" {
				t.Fatalf("sr %q: %v\n%s", args, err, out)
			}
		}
		if keys := localCodexKeys(t); !slices.Equal(keys, []string{"worker@example.com"}) {
			t.Fatalf("a usage error changed this machine's pool: %v", keys)
		}
	})
}

// A server older than §136 refuses the scoped request, so the command sends it
// again as that build knows it, which ignores provider=claude and can take a
// Codex account whose email contains the name. Its reply says it removed from
// the Codex store, and the command says so plainly, and that the server needs
// this build, rather than claiming a Claude-only removal.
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
	if out != "Removed Codex account alice@example.com from server home.\n" {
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

	// Named by its stored key, it is reported by the name `sr list` prints
	// for it (DisplayName, §87), never the key: its login email, and here,
	// with no plan claim to tell two workspaces of one email apart, the
	// workspace too.
	out, err = m.run("sr", "rm", "codex-owner-2222")
	if err != nil || out != "Removed Codex account bob@example.com [workspace acct-cod] from server home.\n" {
		t.Fatalf("remove by key: %v\n%s", err, out)
	}

	t.Setenv("SUBROUTER_CODEX_SERVER", "box2")
	out, err = m.run("sr", "remove", "carol@example.com")
	if err != nil || out != "Removed Codex account carol@example.com from server box2.\n" {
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

// The regression for a mixed deploy: a server older than §136 ignores
// provider=codex, removes a Codex account by any unique part of its email and
// a Claude account of the same name. It must never act on `sr remove`, which
// used to refuse outright with a server selected: it refuses the scoped
// request's confirm before it touches a store, and the command says the
// server needs this build, removes nothing and fails. Before the fix `sr
// remove work` took worker@example.com there, and `sr remove
// alice@example.com`, which the server does not hold, took malice@.
func TestRemoveWithAServerSelectedOnAnOlderBuildRemovesNothing(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	home := m.boxes["home"]
	home.olderBuild = true
	home.plantCodex(t, "worker@example.com", "worker@example.com")
	home.plantCodex(t, "malice@example.com", "malice@example.com")
	home.plant("worker@example.com")

	for _, name := range []string{"work", "alice@example.com", "worker@example.com"} {
		home.mu.Lock()
		home.requests = nil
		home.mu.Unlock()
		out, err := m.run("sr", "remove", name)
		if err == nil || !strings.Contains(err.Error(), "server home runs an older build") ||
			!strings.Contains(err.Error(), "nothing was removed") || !strings.Contains(err.Error(), "The server needs this build") {
			t.Fatalf("sr remove %s on an older build: %v\n%s", name, err, out)
		}
		if strings.Contains(out, "Removed") {
			t.Fatalf("sr remove %s on an older build claimed a removal:\n%s", name, out)
		}
		if keys := home.codexKeys(t); !slices.Equal(keys, []string{"malice@example.com", "worker@example.com"}) {
			t.Fatalf("sr remove %s on an older build left %v", name, keys)
		}
		if _, ok := home.holds("worker@example.com"); !ok {
			t.Fatalf("sr remove %s on an older build took the Claude account", name)
		}
		if seen := home.seen(); len(seen) != 1 || seen[0] != http.MethodDelete+" /_subrouter/accounts" {
			t.Fatalf("sr remove %s sent %v; want the one refused DELETE", name, seen)
		}
	}
}

// An older build fails a removal with HTTP 500 when more than one of its
// Codex accounts' emails contain the name. `sr claude remove --server` knows
// the server is older (it refused the scoped request) and says why, where it
// used to print a bare HTTP 500.
func TestClaudeRemoveServerSaysWhyAnOlderBuildFailed(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	home := m.boxes["home"]
	home.olderBuild = true
	home.plant("work")
	home.plantCodex(t, "worker@example.com", "worker@example.com")
	home.plantCodex(t, "coworker@example.com", "coworker@example.com")

	out, err := m.run("sr", "claude", "remove", "work", "--server", "home")
	if err == nil || !strings.Contains(err.Error(), `server home runs an older build, which failed the removal of "work" with HTTP 500`) ||
		!strings.Contains(err.Error(), "The server needs this build") {
		t.Fatalf("an older build's 500: %v\n%s", err, out)
	}
	if keys := home.codexKeys(t); !slices.Equal(keys, []string{"coworker@example.com", "worker@example.com"}) {
		t.Fatalf("the server's Codex accounts are %v", keys)
	}
	requireOnlyDeletes(t, home)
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

// Local `sr remove` takes a whole name too: a stored key, an API key's label,
// a login email or the name `sr list` prints, in any case. A fragment used to
// delete the one record whose email contained it, without asking; now it
// names the account it is part of and removes nothing (the reset precedent,
// PATCHES §46.7).
func TestRemoveTakesOnlyAWholeName(t *testing.T) {
	m := newGrammarMachine(t, false)
	plantLocalCodex(t, "worker@example.com", "worker@example.com")
	plantLocalCodex(t, "alice@example.com", "alice@example.com")
	plantLocalCodex(t, "malia@example.com", "malia@example.com")
	plantLocalCodex(t, "codex-owner-3333", "owner@example.com")
	plantLocalCodex(t, "codex-owner-aaaa", "shared@example.com")
	plantLocalCodex(t, "codex-owner-bbbb", "shared@example.com")
	if _, _, err := accounts.DefaultCodexStore().AddAPIKeyForProvider("work", "sk-test-work", accounts.ProviderCodex); err != nil {
		t.Fatal(err)
	}
	all := []string{"alice@example.com", "apikey:work", "codex-owner-3333", "codex-owner-aaaa", "codex-owner-bbbb", "malia@example.com", "worker@example.com"}

	for _, tc := range []struct{ name, want string }{
		{"wor", `no account is named "wor"; did you mean work or worker@example.com? nothing was removed`},
		{"worker", "did you mean worker@example.com? nothing was removed"},
		{"Owner", "did you mean owner@example.com? nothing was removed"},
		{"ali", "did you mean alice@example.com or malia@example.com? nothing was removed"},
		{"shared", "did you mean shared@example.com? nothing was removed"},
		{"zzz", `no account found matching "zzz"`},
	} {
		out, err := m.run("sr", "remove", tc.name)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("sr remove %s: %v\n%s; want %q", tc.name, err, out, tc.want)
		}
		if err != nil && strings.Contains(err.Error()+out, "codex-owner-") {
			t.Errorf("sr remove %s named an account by its stored key (§87): %v\n%s", tc.name, err, out)
		}
		if keys := localCodexKeys(t); !slices.Equal(keys, all) {
			t.Fatalf("sr remove %s removed something: %v", tc.name, keys)
		}
	}

	// A login email two workspaces share names neither, and points at the
	// IDs rather than printing them (§87).
	if out, err := m.run("sr", "remove", "shared@example.com"); err == nil ||
		err.Error() != "more than one account is named \"shared@example.com\"; name one by the ID `sr list --ids` prints; nothing was removed" {
		t.Fatalf("an ambiguous name: %v\n%s", err, out)
	}
	if _, err := m.run("sr", "remove", "worker@example.com", "alice@example.com"); err == nil ||
		!strings.Contains(err.Error(), "usage: sr remove <account>") {
		t.Fatalf("an extra positional: %v", err)
	}
	if keys := localCodexKeys(t); !slices.Equal(keys, all) {
		t.Fatalf("a refused removal removed something: %v", keys)
	}

	for _, tc := range []struct{ name, gone string }{
		{"WORKER@example.com", "worker@example.com"},
		{"work", "apikey:work"},
		{"owner@example.com", "codex-owner-3333"},
		{"codex-owner-aaaa", "codex-owner-aaaa"},
	} {
		out, err := m.run("sr", "rm", tc.name)
		if err != nil || !strings.Contains(out, "Removed account: ") {
			t.Fatalf("sr rm %s: %v\n%s", tc.name, err, out)
		}
		if slices.Contains(localCodexKeys(t), tc.gone) {
			t.Fatalf("sr rm %s left %s", tc.name, tc.gone)
		}
	}
	if keys := localCodexKeys(t); !slices.Equal(keys, []string{"alice@example.com", "codex-owner-bbbb", "malia@example.com"}) {
		t.Fatalf("whole-name removals took more than they named: %v", keys)
	}
}

// The client against the real route (internal/proxy handleAccountDelete)
// rather than the grammar box's model of it, so the two halves of the
// contract are tested together: the server holds a Claude profile "work" and
// Codex logins worker@example.com and alice@example.com.
func TestServerRemovalAgainstTheRealRoute(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	root := t.TempDir()
	codexStore := accounts.CodexStore{Dir: filepath.Join(root, "codex-accounts")}
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude")}
	if _, err := claudeStore.CreateProfile("work"); err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{"worker@example.com", "alice@example.com"} {
		if err := codexStore.SaveStored(accounts.StoredCodexAccount{
			Email: login, Provider: accounts.ProviderCodex, Auth: testCodexAuth(login, "acct-"+login),
		}); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := proxy.OpenAccountRef(codexStore, claudeStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(proxy.Server{AccountRef: ref, AdminToken: "t"}.Handler())
	t.Cleanup(server.Close)
	// The machine's "home" entry now points at the real route.
	writeServersJSON(t, fmt.Sprintf(`{"default":"home","servers":[{"name":"home","url":%q,"adminToken":"t"}]}`, server.URL))
	t.Cleanup(func() {
		if seen := m.boxes["home"].seen(); len(seen) != 0 {
			t.Errorf("the grammar box answered %v; every request was for the real route", seen)
		}
	})
	codexKeys := func() []string {
		t.Helper()
		stored, err := codexStore.ListStored()
		if err != nil {
			t.Fatal(err)
		}
		keys := []string{}
		for _, account := range stored {
			keys = append(keys, account.Email)
		}
		return keys
	}

	out, err := m.run("sr", "claude", "remove", "work", "--server", "home")
	if err != nil || out != "Removed Claude account work from server home.\n" {
		t.Fatalf("sr claude remove work --server home: %v\n%s", err, out)
	}
	if _, ok := claudeStore.FindProfile("work"); ok {
		t.Fatal("the server still holds the Claude profile")
	}
	if keys := codexKeys(); !slices.Equal(keys, []string{"alice@example.com", "worker@example.com"}) {
		t.Fatalf("removing Claude work left the server's Codex accounts %v", keys)
	}

	out, err = m.run("sr", "remove", "work")
	if err == nil || !strings.Contains(err.Error(), `server home has no Codex account named "work"`) {
		t.Fatalf("sr remove work: %v\n%s", err, out)
	}
	out, err = m.run("sr", "remove", "WORKER@example.com")
	if err != nil || out != "Removed Codex account worker@example.com from server home.\n" {
		t.Fatalf("sr remove WORKER@example.com: %v\n%s", err, out)
	}
	if keys := codexKeys(); !slices.Equal(keys, []string{"alice@example.com"}) {
		t.Fatalf("the server's Codex accounts are %v, want only alice@example.com", keys)
	}
}

// startRealRoute points the machine's "home" entry at the real route
// (internal/proxy handleAccountDelete) over stores of its own, which the test
// fills, and fails the test if the grammar box answers anything after that.
func startRealRoute(t *testing.T, m *grammarMachine) (accounts.CodexStore, agentclaude.Store) {
	t.Helper()
	root := t.TempDir()
	codexStore := accounts.CodexStore{Dir: filepath.Join(root, "codex-accounts")}
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude")}
	ref, err := proxy.OpenAccountRef(codexStore, claudeStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(proxy.Server{AccountRef: ref, AdminToken: "t"}.Handler())
	t.Cleanup(server.Close)
	writeServersJSON(t, fmt.Sprintf(`{"default":"home","servers":[{"name":"home","url":%q,"adminToken":"t"}]}`, server.URL))
	t.Cleanup(func() {
		if seen := m.boxes["home"].seen(); len(seen) != 0 {
			t.Errorf("the grammar box answered %v; every request was for the real route", seen)
		}
	})
	return codexStore, claudeStore
}

// Local `sr claude remove <name>` removes only the profile whose whole name it
// is, in any case (PATCHES §136), as `sr remove` does. A unique fragment used
// to be enough, and a blank name is a fragment of every name, so on a machine
// with one profile `sr claude remove ""` deleted it. `sr claude switch` keeps
// its loose match.
func TestClaudeRemoveTakesOnlyAWholeName(t *testing.T) {
	t.Run("a blank name", func(t *testing.T) {
		m := newGrammarMachine(t, false)
		m.addSetupTokenProfile("work")
		for _, blank := range []string{"", "  "} {
			if out, err := m.run("sr", "claude", "remove", blank); err == nil || err.Error() != "usage: sr claude remove <name>" {
				t.Fatalf("sr claude remove %q: %v\n%s", blank, err, out)
			}
			m.requireLocalProfile("work")
		}
	})
	t.Run("a fragment", func(t *testing.T) {
		m := newGrammarMachine(t, false)
		m.addSetupTokenProfile("work")
		m.addSetupTokenProfile("personal")
		for _, tc := range []struct{ name, want string }{
			{"wor", `no Claude profile is named "wor"; did you mean work? nothing was removed`},
			{"O", `no Claude profile is named "O"; did you mean personal or work? nothing was removed`},
			{"zzz", `profile "zzz" not found`},
		} {
			out, err := m.run("sr", "claude", "remove", tc.name)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("sr claude remove %s: %v\n%s\nwant %q", tc.name, err, out, tc.want)
			}
			m.requireLocalProfile("work")
			m.requireLocalProfile("personal")
		}
		if out, err := m.run("sr", "claude", "switch", "pers"); err != nil || !strings.Contains(out, "Active Claude profile: personal\n") {
			t.Fatalf("sr claude switch pers: %v\n%s", err, out)
		}
		if out, err := m.run("sr", "claude", "rm", "WORK"); err != nil || out != "Removed Claude profile: work\n" {
			t.Fatalf("sr claude rm WORK: %v\n%s", err, out)
		}
		m.requireNoLocalProfile("work")
		m.requireLocalProfile("personal")
	})
}

// `sr claude remove " work " --server home` trims the name before it builds
// the request, as `sr remove` does (PATCHES §136). The real route trims the
// account but compares confirm as sent, so the padded name was refused with a
// bare HTTP 400.
func TestClaudeRemoveServerTrimsTheName(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	_, claudeStore := startRealRoute(t, m)
	if _, err := claudeStore.CreateProfile("work"); err != nil {
		t.Fatal(err)
	}
	out, err := m.run("sr", "claude", "remove", " work ", "--server", "home")
	if err != nil || out != "Removed Claude account work from server home.\n" {
		t.Fatalf("sr claude remove \" work \" --server home: %v\n%s", err, out)
	}
	if _, ok := claudeStore.FindProfile("work"); ok {
		t.Fatal("the server still holds the Claude profile")
	}
	if _, err := m.run("sr", "claude", "remove", "  ", "--server", "home"); err == nil ||
		err.Error() != "usage: sr claude remove <name> [--server <server>]" {
		t.Fatalf("a blank name with --server: %v", err)
	}
}

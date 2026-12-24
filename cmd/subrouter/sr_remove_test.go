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
	"github.com/discordwell/subrouter/internal/config"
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
// reads nothing. On this machine `sr remove ""` suggested every account as a
// near miss.
func TestRemoveRefusesABlankOrFlagName(t *testing.T) {
	cases := [][]string{{"remove", "--all"}, {"rm", ""}, {"remove", "  "}}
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

// olderBuildRefusal is what a removal from a server older than §136 answers:
// the server refused the provider-scoped request before it touched a store, and
// the request that build knows ignores the provider.
const olderBuildRefusal = "server home runs an older build, which removes a Codex account by any part of its email " +
	"and a Claude account of the same name; nothing was removed. Update server home to this build, then run this command again"

// The regression for a mixed deploy (PATCHES §136): a server older than §136
// refuses the scoped request, and the request that build knows ignores
// provider=claude and takes a Codex account whose email contains the name, or
// fails with HTTP 500 when two do. `sr claude remove --server` knew the server
// was older and sent that request anyway, then said what it had taken. It
// refuses instead, as `sr remove` does, and sends nothing more.
func TestClaudeRemoveServerOnAnOlderBuildRemovesNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codex []string
	}{
		{"one Codex email contains the name", []string{"worker@example.com"}},
		{"two Codex emails contain the name", []string{"coworker@example.com", "worker@example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrammarMachine(t, true, "home")
			box := m.boxes["home"]
			box.olderBuild = true
			box.plant("work")
			for _, login := range tc.codex {
				box.plantCodex(t, login, login)
			}

			out, err := m.run("sr", "claude", "remove", "work", "--server", "home")
			if err == nil || err.Error() != olderBuildRefusal {
				t.Fatalf("sr claude remove work --server home on an older build: %v\n%s", err, out)
			}
			if strings.Contains(out, "Removed") {
				t.Fatalf("claimed a removal:\n%s", out)
			}
			if keys := box.codexKeys(t); !slices.Equal(keys, tc.codex) {
				t.Fatalf("the server's Codex accounts are %v, want %v", keys, tc.codex)
			}
			if _, ok := box.holds("work"); !ok {
				t.Fatal("the older build removed the Claude account")
			}
			if seen := box.seen(); len(seen) != 1 || seen[0] != http.MethodDelete+" /_subrouter/accounts" {
				t.Fatalf("the removal sent %v; want the one refused DELETE", seen)
			}
		})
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

// plantLocalClaudeProfile registers a Claude profile on this machine with no
// credential, so the fixture never waits on the keychain tool.
func plantLocalClaudeProfile(t *testing.T, name string) {
	t.Helper()
	if _, err := agentclaude.DefaultStore().CreateProfile(name); err != nil {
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
	if err == nil || err.Error() != `server home has no Codex account named "work"` {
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
		if err == nil || err.Error() != olderBuildRefusal {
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

// Keyless (PATCHES 17), no server can be selected: SUBROUTER_CODEX_SERVER and
// a servers.json are ignored, and `sr remove` removes from this machine.
func TestRemoveOnAKeylessMachineStaysLocal(t *testing.T) {
	m := newGrammarMachine(t, false)
	box := startGrammarBox(t, "home")
	boxesHere(t, config.Box{Name: "home", Address: box.URL, AdminToken: "t"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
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
	boxesHere(t, config.Box{Name: "home", Address: server.URL, AdminToken: "t"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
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
	boxesHere(t, config.Box{Name: "home", Address: server.URL, AdminToken: "t"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	t.Cleanup(func() {
		if seen := m.boxes["home"].seen(); len(seen) != 0 {
			t.Errorf("the grammar box answered %v; every request was for the real route", seen)
		}
	})
	return codexStore, claudeStore
}

// A command without a box's name acts here. If only a box has the account, the answer says which.
func TestARemovalNamesTheBoxThatHasTheAccount(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	m.daemon.peerNames = []proxy.PeerAccountName{{Peer: "home", Provider: accounts.ProviderCodex, Name: "alice@example.com"}, {Peer: "home", Provider: accounts.ProviderClaude, Name: "work"}}
	asks := func(when string, args ...string) {
		for name, want := range map[string]bool{args[len(args)-1]: true, "bob@example.com": false} {
			if _, err := m.run("sr", append(args[:len(args)-1:len(args)-1], name)...); err == nil || strings.Contains(err.Error(), "the box home") != want {
				t.Errorf("%s, sr %v of %s: %v; it names the box: want %v", when, args[:len(args)-1], name, err, want)
			}
		}
	}
	asks("with nothing here", "remove", "Alice@example.com")
	asks("with nothing here", "claude", "remove", "work")
	m.plantCodexAccount("malice@example.com")
	m.addSetupTokenProfile("work2")
	asks("with a similar name here", "remove", "Alice@example.com")
	asks("with a similar name here", "claude", "remove", "work")
	m.requireBoxUntouched("home", "")
}

// Local `sr claude remove <name>` removes only the profile whose whole name it
// is, in any case (PATCHES §136), as `sr remove` does. A unique fragment used
// to be enough, and a blank name is a fragment of every name, so on a machine
// with one profile `sr claude remove ""` deleted it. `sr claude switch` keeps
// its loose match.
func TestClaudeRemoveTakesOnlyAWholeName(t *testing.T) {
	t.Run("a blank name", func(t *testing.T) {
		m := newGrammarMachine(t, false)
		plantLocalClaudeProfile(t, "work")
		for _, blank := range []string{"", "  "} {
			if out, err := m.run("sr", "claude", "remove", blank); err == nil || err.Error() != "usage: sr claude remove <name>" {
				t.Fatalf("sr claude remove %q: %v\n%s", blank, err, out)
			}
			m.requireLocalProfile("work")
		}
	})
	t.Run("a fragment", func(t *testing.T) {
		m := newGrammarMachine(t, false)
		plantLocalClaudeProfile(t, "work")
		plantLocalClaudeProfile(t, "personal")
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

// With a server selected, `sr remove <name>` for a name the server holds as
// something other than a Codex account says what it holds and what removes it
// (PATCHES §136). It used to say the server had no Codex account of that name
// and suggest removing one from this machine, though the server held it.
func TestRemoveWithAServerSelectedSaysWhatTheServerHoldsUnderTheName(t *testing.T) {
	m := newGrammarMachine(t, true, "home")
	codexStore, claudeStore := startRealRoute(t, m)
	if _, err := claudeStore.CreateProfile("work"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := codexStore.AddProviderAPIKey(accounts.ProviderQwenToken, "plan", "qwen-test-key"); err != nil {
		t.Fatal(err)
	}
	if err := codexStore.SaveStored(accounts.StoredCodexAccount{
		Email: "worker@example.com", Provider: accounts.ProviderCodex, Auth: testCodexAuth("worker@example.com", "acct-worker"),
	}); err != nil {
		t.Fatal(err)
	}
	all := []string{"qwen-token:plan", "worker@example.com"}

	for _, tc := range []struct{ name, want string }{
		{"work", `server home holds "work" as a Claude account, not a Codex account; nothing was removed. ` +
			"To remove it: sr claude remove work --server home"},
		{"qwen-token:plan", `server home holds "qwen-token:plan" as a qwen-token API key, not a Codex account; nothing was removed. ` +
			"sr remove does not remove a qwen-token key from a server"},
		{"nobody@example.com", `server home has no Codex account named "nobody@example.com"`},
	} {
		out, err := m.run("sr", "remove", tc.name)
		if err == nil || err.Error() != tc.want {
			t.Fatalf("sr remove %s: %v\n%s\nwant %q", tc.name, err, out, tc.want)
		}
		stored, err := codexStore.ListStored()
		if err != nil {
			t.Fatal(err)
		}
		keys := []string{}
		for _, account := range stored {
			keys = append(keys, account.Email)
		}
		if !slices.Equal(keys, all) {
			t.Fatalf("sr remove %s left the server's store %v, want %v", tc.name, keys, all)
		}
		if _, ok := claudeStore.FindProfile("work"); !ok {
			t.Fatalf("sr remove %s took the server's Claude account", tc.name)
		}
	}
	if out, err := m.run("sr", "claude", "remove", "work", "--server", "home"); err != nil || out != "Removed Claude account work from server home.\n" {
		t.Fatalf("the command the answer named: %v\n%s", err, out)
	}
}

// Every retired removal pointer names, in one whole line, a command that does
// what the spelling asked, for the provider it named, with the account in the
// account slot (PATCHES §136). A spelling that named claude with a server or
// `remote` scope was offered a Codex removal too, and the --server form took
// a provider word for the account (`sr remove grok x --server home` pointed at
// removing an account named "grok").
func TestRetiredRemovalPointersNameTheRemovalForTheProviderTyped(t *testing.T) {
	const bothForms = "use `sr claude remove %[1]s --server %[2]s` for a Claude account, or `SUBROUTER_CODEX_SERVER=%[2]s sr codex remove %[1]s` for a Codex account"
	for _, tc := range []struct {
		keyed bool
		args  []string
		want  string
	}{
		{false, []string{"remove", "local", "claude", "work"}, "`sr remove local claude` is retired; use `sr claude remove work`"},
		{true, []string{"remove", "local", "claude", "work"}, "`sr remove local claude` is retired; use `sr claude remove work`"},
		{false, []string{"remove", "local", "work"}, "`sr remove local` is retired; use `sr remove work`"},
		{true, []string{"remove", "local", "work"}, "`sr remove local` is retired; use `SUBROUTER_CODEX_SERVER=local sr remove work`"},
		{true, []string{"rm", "local", "codex", "a@example.com"}, "`sr rm local codex` is retired; use `SUBROUTER_CODEX_SERVER=local sr codex remove a@example.com`"},
		{false, []string{"remove", "local", "openai", "a@example.com"}, "`sr remove local openai` is retired; use `sr codex remove a@example.com`"},
		{true, []string{"remove", "local", "kimi", "plan"}, "`sr remove local kimi` is retired; use `SUBROUTER_CODEX_SERVER=local sr kimi remove plan`"},
		{true, []string{"remove", "local", "grok", "grok-subscription"}, "`sr remove local grok` is retired; use `SUBROUTER_CODEX_SERVER=local sr remove grok-subscription`"},
		{true, []string{"remove", "home", "claude", "work"}, "`sr remove home claude` is retired; use `sr claude remove work --server home`"},
		{true, []string{"remove", "remote", "claude", "work"}, "`sr remove remote claude` is retired; use `sr claude remove work --server <box>`"},
		{true, []string{"remove", "box2", "Anthropic", "work"}, "`sr remove box2 Anthropic` is retired; use `sr claude remove work --server box2`"},
		{true, []string{"remove", "home", "worker@example.com"}, "`sr remove home` is retired; " + fmt.Sprintf(bothForms, "worker@example.com", "home")},
		{true, []string{"remove", "remote", "work"}, "`sr remove remote` is retired; " + fmt.Sprintf(bothForms, "work", "<box>")},
		{true, []string{"remove", "box2", "codex", "a@example.com"}, "`sr remove box2 codex` is retired; use `SUBROUTER_CODEX_SERVER=box2 sr codex remove a@example.com`"},
		{true, []string{"remove", "remote", "openai", "a@example.com"}, "`sr remove remote openai` is retired; use `SUBROUTER_CODEX_SERVER=<box> sr codex remove a@example.com`"},
		{true, []string{"remove", "home", "kimi", "plan"}, "`sr remove home kimi` is retired; use `SUBROUTER_CODEX_SERVER=home sr kimi remove plan`"},
		{true, []string{"remove", "home", "grok", "x"}, "`sr remove home grok` is retired, and no command removes a Grok account or key from a server"},
		{true, []string{"rm", "work", "--server", "home"}, "`sr rm --server` is retired; " + fmt.Sprintf(bothForms, "work", "home")},
		// The fold drops the provider word of `sr rm codex …` before any
		// retired check reads it, so this pointer cannot tell it was typed.
		{true, []string{"rm", "codex", "a@example.com", "--server", "home"}, "`sr rm --server` is retired; " + fmt.Sprintf(bothForms, "a@example.com", "home")},
		{true, []string{"remove", "--server", "home", "claude", "work"}, "`sr remove claude --server` is retired; use `sr claude remove work --server home`"},
		{true, []string{"remove", "kimi", "plan", "--server=box2"}, "`sr remove kimi --server` is retired; use `SUBROUTER_CODEX_SERVER=box2 sr kimi remove plan`"},
		{true, []string{"remove", "grok", "x", "--server", "home"}, "`sr remove grok --server` is retired, and no command removes a Grok account or key from a server"},
		{true, []string{"rm", "--server", "home"}, "`sr rm --server` is retired; " + fmt.Sprintf(bothForms, "<name>", "home")},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			boxes := []string{}
			if tc.keyed {
				boxes = []string{"home", "box2"}
			}
			m := newGrammarMachine(t, tc.keyed, boxes...)
			plantLocalClaudeProfile(t, "work")
			plantLocalCodex(t, "worker@example.com", "worker@example.com")
			for _, box := range m.boxes {
				box.plant("work")
				box.plantCodex(t, "worker@example.com", "worker@example.com")
			}
			out, err := m.run("sr", tc.args...)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("sr %q: %v\n%s\nwant %s", tc.args, err, out, tc.want)
			}
			m.requireLocalProfile("work")
			if keys := localCodexKeys(t); !slices.Equal(keys, []string{"worker@example.com"}) {
				t.Fatalf("a retired spelling changed this machine's pool: %v", keys)
			}
			for name, box := range m.boxes {
				if seen := box.seen(); len(seen) > 0 {
					t.Fatalf("a retired spelling reached %s: %v", name, seen)
				}
			}
			if len(m.codexInvocations()) > 0 {
				t.Fatal("a retired spelling ran the Codex CLI")
			}
			m.requireDaemonUntouched()
		})
	}
}

// The Codex form a server removal pointer names does what it says: with
// SUBROUTER_CODEX_SERVER naming the server, `sr codex remove <account>`
// removes that server's Codex account and nothing else.
func TestRetiredRemovalPointersCodexFormRemovesTheServersCodexAccount(t *testing.T) {
	m := newGrammarMachine(t, true, "home", "box2")
	box2 := m.boxes["box2"]
	box2.plant("worker@example.com")
	box2.plantCodex(t, "worker@example.com", "worker@example.com")
	plantLocalCodex(t, "worker@example.com", "worker@example.com")
	t.Setenv("SUBROUTER_CODEX_SERVER", "box2")
	out, err := m.run("sr", "codex", "remove", "worker@example.com")
	if err != nil || out != "Removed Codex account worker@example.com from server box2.\n" {
		t.Fatalf("SUBROUTER_CODEX_SERVER=box2 sr codex remove worker@example.com: %v\n%s", err, out)
	}
	if keys := box2.codexKeys(t); len(keys) != 0 {
		t.Fatalf("box2 still holds %v", keys)
	}
	if _, ok := box2.holds("worker@example.com"); !ok {
		t.Fatal("the Codex removal took box2's Claude account of the same name")
	}
	if keys := localCodexKeys(t); !slices.Equal(keys, []string{"worker@example.com"}) {
		t.Fatalf("this machine's pool is %v", keys)
	}
	if seen := m.boxes["home"].seen(); len(seen) != 0 {
		t.Fatalf("the removal reached home: %v", seen)
	}
}

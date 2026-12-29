package main

// PATCHES 109: a browser OAuth add moves the new login to the one configured
// server that already holds a Claude account of its name. The owner, on
// 2026-11-27: "when I have an existing token name that's on a remote, doing
// claude addr without params should automatically put it onto that remote."
// A server whose account died says `re-auth with: sr claude addr <name>`. Run
// on the laptop, that login stayed on the laptop under the
// name the server still listed, and each one then took a `sr claude move
// <name> <server>` by hand.

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// The refresh token the stub `claude` writes for every browser login.
const newLoginRefreshToken = "sk-ant-ort01-oauth-refresh"

// plantDeadCopy puts a dead copy of name on a box. Its usage-status reads
// auth_valid=false until an import replaces it, as a server's copy whose
// refresh token died does.
func plantDeadCopy(box *grammarBox, name string) {
	box.plant(name)
	armBox(box, func(b *grammarBox) {
		b.unusable = true
		b.onImport = func() { b.unusable = false }
	})
}

// requireMovedTo is what the owner sees after the login moved: the server
// holds the new login, no other server was sent one, this machine keeps no
// copy, and the output ends with the move's own line and offers no local
// command for a profile that left.
func requireMovedTo(t *testing.T, m *grammarMachine, out, name, to string) {
	t.Helper()
	held, ok := m.boxes[to].holds(name)
	if !ok || held.RefreshToken != newLoginRefreshToken {
		t.Fatalf("%s does not hold the new login for %q (found=%v, %+v)\n%s", to, name, ok, held, out)
	}
	for boxName, box := range m.boxes {
		if boxName != to && box.sawMethod(http.MethodPost, serverAccountImportPath) {
			t.Fatalf("%s was sent the login too\n%s", boxName, out)
		}
	}
	m.requireNoLocalProfile(name)
	m.requireRefreshTokenHeldOnce(name)
	if say := fmt.Sprintf("%s already holds an account named %q, so this login moves there.\n", to, name); !strings.Contains(out, say) {
		t.Fatalf("the output does not say %q:\n%s", say, out)
	}
	if end := fmt.Sprintf("Moved %q to %s. %s is now its only owner.\n", name, to, to); !strings.HasSuffix(out, end) {
		t.Fatalf("the output does not end with %q:\n%s", end, out)
	}
	for _, local := range []string{"sr claude switch", "sr claude run"} {
		if strings.Contains(out, local) {
			t.Fatalf("the output offers %q for a profile that left this machine:\n%s", local, out)
		}
	}
}

// One server holds a dead copy of the name. Every spelling of the OAuth add
// moves the new login there, the bare one by the email it infers, a second
// sign-in as well, and also when another server is the selected one, which is
// only read. box2 is not the first server, so the name chose it.
func TestOAuthAddMovesToTheServerThatHoldsItsName(t *testing.T) {
	for _, tc := range []struct {
		args            []string
		name            string
		again, selected bool
	}{
		{args: []string{"claude", "addr"}, name: grammarLoginEmail},
		{args: []string{"claude", "addr", "work"}, name: "work"},
		{args: []string{"claude", "login", "work"}, name: "work"},
		{args: []string{"add", "claude", "work", "--oauth"}, name: "work"},
		{args: []string{"claude", "addr", "work"}, name: "work", again: true},
		{args: []string{"add", "claude", "work", "--oauth"}, name: "work", selected: true},
	} {
		t.Run(fmt.Sprintf("%s again=%v selected=%v", strings.Join(tc.args, " "), tc.again, tc.selected), func(t *testing.T) {
			machine := noDefaultMachine
			if tc.selected {
				machine = newGrammarMachine // home is the default
			}
			m := machine(t, "home", "box2")
			if tc.again {
				m.addOAuthProfile(tc.name)
				writeCredentialAsClaudeCode(t, tc.name, "sk-ant-oat01-dead", "sk-ant-ort01-dead", time.Now().Add(-time.Hour))
			}
			plantDeadCopy(m.boxes["box2"], tc.name)
			out, err := m.run("sr", tc.args...)
			if err != nil {
				t.Fatalf("%v: %v\n%s", tc.args, err, out)
			}
			requireMovedTo(t, m, out, tc.name, "box2")
		})
	}
}

// Where no server holds the name, nothing is sent and the login stays here. A
// server that did not answer is named.
func TestOAuthAddWithNoServerHoldingItsNameStaysHere(t *testing.T) {
	for _, silent := range []bool{false, true} {
		m := noDefaultMachine(t, "home", "box2")
		if silent {
			m.boxes["home"].Close()
		}
		out, err := m.run("sr", "claude", "addr", "work")
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		if strings.Contains(out, "could not read home") != silent || !strings.Contains(out, "sr claude move work") {
			t.Errorf("home is silent: %v, and the add says\n%s", silent, out)
		}
		for name, box := range m.boxes {
			if box.sawMethod(http.MethodPost, serverAccountImportPath) {
				t.Errorf("%s was sent the login\n%s", name, out)
			}
		}
		m.requireRefreshToken("work")
	}
}

// Two servers hold the name. Nothing is sent, the login stays here, and the
// output names the move to each.
func TestOAuthAddWithTwoServersHoldingItsNameSendsNothing(t *testing.T) {
	m := noDefaultMachine(t, "home", "box2")
	plantDeadCopy(m.boxes["home"], "work")
	plantDeadCopy(m.boxes["box2"], "work")
	out, err := m.run("sr", "claude", "addr", "work")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	for _, want := range []string{
		`Several servers hold an account named "work", so nothing was sent and this login stays here.`,
		"\n  sr claude move work home\n",
		"\n  sr claude move work box2\n",
		"\n  sr claude switch work\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the output does not give %q:\n%s", want, out)
		}
	}
	for name, box := range m.boxes {
		if box.sawMethod(http.MethodPost, serverAccountImportPath) {
			t.Fatalf("%s was sent the login\n%s", name, out)
		}
	}
	m.requireRefreshToken("work")
}

// A server that does not answer costs one bounded wait, is named as not
// checked, and does not stop the move to the server that holds the name.
func TestOAuthAddMovesPastAServerThatDoesNotAnswer(t *testing.T) {
	m := noDefaultMachine(t, "home", "box2")
	release := make(chan struct{})
	armBox(m.boxes["home"], func(b *grammarBox) {
		b.onUsageStatus = func() { <-release }
	})
	plantDeadCopy(m.boxes["box2"], "work")
	bound, nearBound := claudeHolderReadTimeout, claudeNearNameReadTimeout
	claudeHolderReadTimeout, claudeNearNameReadTimeout = time.Second, time.Second
	t.Cleanup(func() { claudeHolderReadTimeout, claudeNearNameReadTimeout = bound, nearBound })
	started := time.Now()
	out, err := m.run("sr", "claude", "addr", "work")
	took := time.Since(started)
	close(release)
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	// The read has its own bound: a server that never answers costs it once.
	if took > 10*claudeHolderReadTimeout {
		t.Fatalf("a server that does not answer held the add for %s", took.Round(time.Millisecond))
	}
	if !strings.Contains(out, `Warning: could not read home, so it was not checked for an account named "work".`) {
		t.Fatalf("the unread server is not named:\n%s", out)
	}
	requireMovedTo(t, m, out, "work", "box2")
}

// The move fails after the add: the local profile is kept, the move's error is
// returned, and the output says the profile was added and how to retry.
func TestOAuthAddKeepsTheLoginWhenTheMoveFails(t *testing.T) {
	m := noDefaultMachine(t, "home", "box2")
	plantDeadCopy(m.boxes["box2"], "work")
	armBox(m.boxes["box2"], func(b *grammarBox) { b.failImport = true })
	out, err := m.run("sr", "claude", "addr", "work")
	if err == nil || !strings.Contains(err.Error(), "local copy KEPT") {
		t.Fatalf("add with a failing move: %v\n%s", err, out)
	}
	for _, want := range []string{
		`Added Claude profile "work".`,
		"The move to box2 did not finish. To retry it: sr claude move work box2\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the output does not give %q:\n%s", want, out)
		}
	}
	m.requireRefreshToken("work")
}

// A legacy Codex record is keyed by email, as a bare add names its profile.
// A Codex row with that ID is not a Claude account of that name.
func TestOAuthAddDoesNotCountACodexRowWithItsName(t *testing.T) {
	m := noDefaultMachine(t, "home", "box2")
	armBox(m.boxes["box2"], func(b *grammarBox) {
		b.others = []proxy.AccountStatus{{ID: grammarLoginEmail, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}}
	})
	out, err := m.run("sr", "claude", "addr")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if m.boxes["box2"].sawMethod(http.MethodPost, serverAccountImportPath) {
		t.Fatalf("a Codex row drew the Claude login to box2\n%s", out)
	}
	if !strings.Contains(out, "Kept on this machine only") {
		t.Fatalf("the login was not kept here:\n%s", out)
	}
	m.requireRefreshToken(grammarLoginEmail)
}

// A machine without a box is told of none (PATCHES 17).
func TestOAuthAddOnAMachineWithoutABoxNamesNone(t *testing.T) {
	m := newGrammarMachine(t)
	out, err := m.run("sr", "claude", "addr", "work")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if named := regexp.MustCompile(`(^|[^a-z])(server|remote|move)([^a-z]|$)`).FindString(strings.ToLower(out)); named != "" {
		t.Fatalf("the add named a box via %q:\n%s", named, out)
	}
	m.requireRefreshToken("work")
}

// A setup-token add is unchanged: it is copied to the selected server, as
// before, and never moved to a server that holds its name.
func TestSetupTokenAddIgnoresAServerHoldingItsName(t *testing.T) {
	m := newGrammarMachine(t, "home", "box2") // home is the default
	m.boxes["box2"].plant("st")
	out, err := m.run("sr", "claude", "add", "st")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if held, ok := m.boxes["home"].holds("st"); !ok || held.AccessToken != testSetupToken {
		t.Fatalf("the setup token was not copied to the selected server:\n%s", out)
	}
	m.requireBoxOnlyRead("box2", out)
	if credential, ok := m.localCredential("st"); !ok || credential.AccessToken != testSetupToken {
		t.Fatalf("the local profile does not hold the setup token: %+v", credential)
	}
	if strings.Contains(out, "already holds") {
		t.Fatalf("a setup-token add looked for a holder:\n%s", out)
	}
}

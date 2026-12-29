package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
)

// newLoginEnds is the end date that the stub `claude` writes for every browser
// login, in milliseconds as Claude Code does.
const newLoginEnds = "4102444800479"

func newLoginEndsMilli(shift time.Duration) int64 {
	ends, _ := strconv.ParseInt(newLoginEnds, 10, 64)
	return ends + shift.Milliseconds()
}

// plantLogin puts a usable login of name on the box that ends shift after the
// stub's own, or that has no date.
func (b *grammarBox) plantLogin(name, tokens string, shift time.Duration, dated bool) {
	login := agentclaude.CredentialInfo{AccessToken: "sk-ant-oat01-" + tokens, RefreshToken: "sk-ant-ort01-" + tokens, ExpiresAt: 4102444800000}
	if dated {
		login.RefreshTokenExpiresAt = newLoginEndsMilli(shift)
	}
	armBox(b, func(b *grammarBox) { b.held[name] = login })
}

func (b *grammarBox) requireHolds(t *testing.T, name, refreshToken, out string) {
	t.Helper()
	if held, _ := b.holds(name); held.RefreshToken != refreshToken {
		t.Fatalf("%s holds %q for %s, want %q\n%s", b.name, held.RefreshToken, name, refreshToken, out)
	}
}

func (b *grammarBox) importsSeen() int {
	n := 0
	for _, request := range b.seen() {
		if request == http.MethodPost+" "+serverAccountImportPath {
			n++
		}
	}
	return n
}

// requireMarked fails unless the local profile is marked as moving to server.
func (m *grammarMachine) requireMarked(name, server string) {
	m.t.Helper()
	profile, ok := agentclaude.DefaultStore().FindProfile(name)
	if !ok {
		m.t.Fatalf("local profile %q is gone", name)
	}
	if profile.MovingTo != server {
		m.t.Fatalf("local profile %q is marked as moving to %q, want %q", name, profile.MovingTo, server)
	}
}

// A move that was cut short may have left the login in two places, and only one of them may renew it. So the copy here is marked and
// not used, and whoever comes back to it goes by the login that the server holds now, and not by its name: a sign-in usually replaces
// an older one of the same name there. On 2026-12-22 a new login that never left the laptop was removed for such an older one, and it
// was the only copy (PATCHES §161). Run again, the move sends nothing over a login that the server may have renewed. A cancel brings
// back no login that the server may have. And the sign-in that a stuck move names ends it, whatever the server holds.
func TestAMoveRunAgainGoesByTheLoginTheServerHolds(t *testing.T) {
	const old, renewed = "sk-ant-ort01-old", "sk-ant-ort01-renewed"
	holds := func(tokens string, shift time.Duration, dated bool) func(*grammarBox) {
		return func(b *grammarBox) { b.plantLogin("work", tokens, shift, dated) }
	}
	and := func(first func(*grammarBox), then func(*grammarBox)) func(*grammarBox) {
		return func(b *grammarBox) { first(b); armBox(b, then) }
	}
	for name, c := range map[string]struct {
		here    string // "" for a login with its date, "undated", or "gone" when it was cut off in the removal here
		there   func(*grammarBox)
		again   string // what the server holds once the move has ended, "" when it can't end
		sent    bool
		cancels bool
	}{
		"nothing":                              {there: func(*grammarBox) {}, again: newLoginRefreshToken, sent: true, cancels: true},
		"this login, renewed there":            {there: holds("renewed", 0, true), again: renewed},
		"an older login":                       {there: holds("old", -20*day, true), again: newLoginRefreshToken, sent: true, cancels: true},
		"one that ends a millisecond sooner":   {there: holds("old", -time.Millisecond, true), again: newLoginRefreshToken, sent: true, cancels: true},
		"an older login that has ended":        {there: func(b *grammarBox) { plantDeadCopy(b, "work"); b.plantLogin("work", "old", -28*day, true) }, again: newLoginRefreshToken, sent: true, cancels: true},
		"a login from before the dates":        {there: holds("old", 0, false), again: newLoginRefreshToken, sent: true},
		"a newer login":                        {there: holds("old", day, true)},
		"one that the server has not read":     {there: and(holds("renewed", 0, false), func(b *grammarBox) { b.unchecked = true })},
		"one, and the server keeps no dates":   {there: and(holds("renewed", 0, false), func(b *grammarBox) { b.noDates = true }), sent: true},
		"this login, and it cannot use it":     {there: and(holds("renewed", 0, true), func(b *grammarBox) { b.unusable = true })},
		"an older one, and none here is dated": {here: "undated", there: holds("old", -20*day, true)},
		"one, and neither is dated":            {here: "undated", there: holds("old", 0, false)},
		"this login, and it is gone here":      {here: "gone", there: holds("renewed", 0, true), again: renewed},
		"it is gone here, and of no use there": {here: "gone", there: and(holds("renewed", 0, true), func(b *grammarBox) { b.unusable = true })},
	} {
		begin := func(t *testing.T) (*grammarMachine, *grammarBox) {
			m := noDefaultMachine(t, "home")
			m.addOAuthProfile("work")
			store := agentclaude.DefaultStore()
			if c.here == "undated" {
				if err := store.ImportProfileCredential("work", agentclaude.CredentialInfo{AccessToken: "sk-ant-oat01-oauth-access", RefreshToken: newLoginRefreshToken, ExpiresAt: 4102444800000}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.MarkProfileMoving("work", "home", ""); err != nil {
				t.Fatal(err)
			}
			if c.here == "gone" {
				if err := os.Remove(filepath.Join(store.ClaudeConfigDir("work"), ".credentials.json")); err != nil {
					t.Fatal(err)
				}
			}
			c.there(m.boxes["home"])
			return m, m.boxes["home"]
		}
		untouched := func(t *testing.T, m *grammarMachine, before agentclaude.CredentialInfo) {
			t.Helper()
			if after, _ := m.boxes["home"].holds("work"); !after.Equal(before) {
				t.Fatalf("the server holds %+v, and held %+v", after, before)
			}
			if c.here != "gone" {
				m.requireRefreshToken("work")
			}
		}
		t.Run(name, func(t *testing.T) {
			m, box := begin(t)
			before, _ := box.holds("work")
			out, err := m.run("sr", "claude", "move", "work", "home")
			if sent := box.importsSeen() > 0; sent != c.sent || (err == nil) != (c.again != "") {
				t.Fatalf("it sent the login: %v, want %v, and ended with %v\n%s", sent, c.sent, err, out)
			}
			if c.again != "" {
				box.requireHolds(t, "work", c.again, out)
				m.requireNoLocalProfile("work")
				return
			}
			untouched(t, m, before)
			m.requireMarked("work", "home")
			if !strings.Contains(err.Error(), "sr claude addr work") {
				t.Fatalf("it does not say what to do: %v", err)
			}
			armBox(box, func(b *grammarBox) { b.unusable, b.unchecked, b.noDates = false, false, false })
			if out, err := m.run("sr", "claude", "addr", "work"); err != nil {
				t.Fatalf("and that does not help: %v\n%s", err, out)
			}
			box.requireHolds(t, "work", newLoginRefreshToken, "")
			m.requireNoLocalProfile("work")
		})
		t.Run(name+", cancelled", func(t *testing.T) {
			m, box := begin(t)
			before, _ := box.holds("work")
			out, err := m.run("sr", "claude", "move", "work", "--cancel")
			untouched(t, m, before)
			// The server's login may be the only one that lives, so nobody is told to remove it.
			if (err == nil) != c.cancels || err != nil && strings.Contains(err.Error(), "claude remove") {
				t.Fatalf("cancelled: %v, want %v\n%s", err, c.cancels, out)
			}
			m.requireMarked("work", map[bool]string{true: "", false: "home"}[c.cancels])
			box.Close() // it is gone for good
			if _, err := m.run("sr", "claude", "move", "work", "--cancel"); (err == nil) != c.cancels {
				t.Fatalf("cancelled while the server is away: %v", err)
			}
			if out, err := m.run("sr", "claude", "move", "work", "--cancel", "--force"); err != nil {
				t.Fatalf("cancelled by force: %v\n%s", err, out)
			}
			m.requireMarked("work", "")
		})
	}
}

// Wherever a sign-in for a server is cut off, the new login is in one place that may renew it, and the move that the failure names
// brings it to the server. Here it serves on only when it certainly did not get there (PATCHES §123, §161).
func TestASignInForAServerIsCutOffAnywhere(t *testing.T) {
	atTheUpload := func(do func(*grammarBox)) func(*grammarBox) {
		preflights := 0
		return func(b *grammarBox) {
			b.onPreflight = func() {
				if preflights++; preflights == 2 { // the last request before the upload
					do(b)
				}
			}
		}
	}
	for name, c := range map[string]struct {
		breaks         func(*grammarBox)
		landed, serves bool
	}{
		"nothing leaves this machine":     {atTheUpload(func(*grammarBox) { boxesOutOfReach.Store(1) }), false, true}, // the owner's morning of 2026-12-22
		"the server goes down before":     {atTheUpload(func(b *grammarBox) { b.down = true }), false, true},
		"the token was revoked":           {atTheUpload(func(b *grammarBox) { b.revoked = true }), false, true},
		"the answer is lost":              {func(b *grammarBox) { b.cutImport = true }, true, false},
		"it is lost before it lands":      {func(b *grammarBox) { b.cutImport, b.failImport = true, true }, false, false},
		"the check is not sent":           {func(b *grammarBox) { b.onImport = func() { boxesOutOfReach.Store(1) } }, true, false},
		"the server cannot use it so far": {func(b *grammarBox) { b.onImport = func() { b.unusable = true } }, true, false},
		"its usage page leaves it out":    {func(b *grammarBox) { b.onImport = func() { b.omits = true } }, true, false}, // a box on 2026-08-28, for a day
	} {
		t.Run(name, func(t *testing.T) {
			m := noDefaultMachine(t, "home")
			box := m.boxes["home"]
			box.plantLogin("work", "old", -20*day, true)
			armBox(box, c.breaks)
			out, err := m.run("sr", "claude", "addr", "work")
			if held, _ := box.holds("work"); err == nil || (held.RefreshToken == newLoginRefreshToken) != c.landed {
				t.Fatalf("fixture: the server holds %q, %v\n%s", held.RefreshToken, err, out)
			}
			m.requireRefreshToken("work")
			m.requireMarked("work", map[bool]string{true: "", false: "home"}[c.serves])
			want := newLoginRefreshToken
			if c.landed { // and the server renews it, which spends the one here
				box.plantLogin("work", "renewed", 0, true)
				want = "sk-ant-ort01-renewed"
			}
			armBox(box, func(b *grammarBox) {
				b.down, b.revoked, b.cutImport, b.failImport, b.unusable, b.omits, b.onImport, b.onPreflight = false, false, false, false, false, false, nil, nil
			})
			if !strings.Contains(out+err.Error(), "sr claude move work home") {
				t.Fatalf("it does not say what to do: %v\n%s", err, out)
			}
			if out, err := m.run("sr", "claude", "move", "work", "home"); err != nil {
				t.Fatalf("and that does not help: %v\n%s", err, out)
			}
			box.requireHolds(t, "work", want, "")
			m.requireNoLocalProfile("work")
		})
	}
	// Nothing of the name was there before, and the server says that it did not take it.
	m := noDefaultMachine(t, "home")
	m.addOAuthProfile("work")
	armBox(m.boxes["home"], func(b *grammarBox) { b.failImport = true })
	if out, err := m.run("sr", "claude", "move", "work", "home"); err == nil {
		t.Fatalf("fixture: the upload should be refused\n%s", out)
	}
	m.requireMarked("work", "")
}

// The record of a box can change while a login is on its way there, and between a move that was cut short and the next run. The machine
// under that name now does not hold the login, which says nothing about the one that got it: the mark stays.
func TestAMoveGoesByTheBoxThatGotTheLogin(t *testing.T) {
	m := newGrammarMachine(t, "home", "other")
	m.addOAuthProfile("work")
	home, other := m.boxes["home"], m.boxes["other"]
	known := []config.Box{{Name: "home", Address: home.URL, AdminToken: "t"}, {Name: "other", Address: other.URL, AdminToken: "t"}}
	boxesHere(t, known...)
	store := agentclaude.DefaultStore()
	if err := store.MarkProfileMoving("work", "home", ""); err != nil { // as a build from before the address was noted marked it
		t.Fatal(err)
	}
	if out, err := m.run("sr", "claude", "move", "work", "other"); err == nil || len(other.seen()) > 0 {
		t.Fatalf("a login on its way to one box went to another: %v\n%s", err, out)
	}
	if err := store.RenameProfile("work", "lantern"); err == nil { // the move may begin after sr has looked (PATCHES §163)
		t.Fatal("a login on its way got another name here, by which nobody finds it at the box")
	}
	if err := store.ClearProfileMoving("work"); err != nil {
		t.Fatal(err)
	}
	armBox(home, func(b *grammarBox) { b.onImport = func() { known[0].Address = other.URL } })
	for _, args := range [][]string{{"home"}, {"home"}, {"--cancel"}, {"other"}} {
		if out, err := m.run("sr", append([]string{"claude", "move", "work"}, args...)...); err == nil {
			t.Errorf("sr claude move work %v goes by a machine that has not got the login\n%s", args, out)
		}
		m.requireMarked("work", "home")
		if asked := other.seen(); len(asked) > 0 {
			t.Errorf("%v: the other machine was asked %q", args, asked)
		}
	}
	known[0].Address = home.URL
	if out, err := m.run("sr", "claude", "move", "work", "home"); err != nil {
		t.Fatalf("with the record put back: %v\n%s", err, out)
	}
	m.requireNoLocalProfile("work")
	m.requireRefreshTokenHeldOnce("work")
}

// A Codex sign-in for a server exists in the command that ran it and nowhere else. So an upload that was not sent, as while the server
// starts anew, is tried again. One that may have arrived is not: the server renews the login as it takes it, and that spends this one.
func TestANewCodexLoginIsSentUntilItMayHaveArrived(t *testing.T) {
	interval := uploadRetryInterval
	uploadRetryInterval = time.Millisecond
	t.Cleanup(func() { uploadRetryInterval = interval })
	for name, c := range map[string]struct {
		breaks func(*grammarBox)
		ends   bool // well
	}{
		// The first that fails is the read of the server's accounts, which the command does without. The other two are uploads.
		"not sent":  {func(b *grammarBox) { b.onPreflight = func() { boxesOutOfReach.Store(3) } }, true},
		"no answer": {func(b *grammarBox) { b.cutImport = true }, false},
	} {
		m := noDefaultMachine(t, "home")
		armBox(m.boxes["home"], c.breaks)
		t.Setenv("SUBROUTER_CODEX_SERVER", "home")
		out, err := m.run("sr", "codex", "add")
		if n := m.boxes["home"].importsSeen(); n != 1 || (err == nil) != c.ends || len(m.boxes["home"].codexKeys(t)) != 1 {
			t.Errorf("%s: the login arrived %d times, %v\n%s", name, n, err, out)
		}
		// Whoever hears nothing for two minutes stops the command, and the login with it.
		if says := map[bool]string{true: uploadGrace.String(), false: "sign in again"}[c.ends]; !strings.Contains(out, says) {
			t.Errorf("%s: it does not say %q:\n%s", name, says, out)
		}
	}
}

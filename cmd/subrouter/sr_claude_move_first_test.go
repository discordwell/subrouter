package main

// PATCHES 162: a first move laid the login here over the server's without
// looking which one is better. An ended login went over a working one, and
// then nobody had the account; an older one that still worked went over a
// newer one, and nobody was told.

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/proxy"
)

// providerRefuses has this machine's daemon try to renew name's login, which
// the provider refuses.
func (m *grammarMachine) providerRefuses(name string) {
	m.t.Helper()
	login, ok := m.localCredential(name)
	if !ok {
		m.t.Fatalf("no local login of %q", name)
	}
	writeCredentialAsClaudeCode(m.t, name, login.AccessToken, login.RefreshToken, time.Now().Add(-time.Minute))
	endpoint := newFakeClaudeTokenEndpoint()
	endpoint.spentSet[login.RefreshToken] = true
	daemon, err := proxy.OpenAccountRef(accounts.DefaultCodexStore(), agentclaude.DefaultStore(), &http.Client{Transport: endpoint})
	if err != nil {
		m.t.Fatal(err)
	}
	for _, status := range daemon.UsageStatuses(context.Background()) {
		if status.ID == name && strings.Contains(status.Error, "invalid_grant") {
			return
		}
	}
	m.t.Fatalf("fixture: the daemon does not say that %q was refused", name)
}

// requireNothingMoved fails unless a move left both logins as they were and
// the one here in use.
func (m *grammarMachine) requireNothingMoved(name, there, out string) {
	m.t.Helper()
	box := m.boxes["home"]
	if n := box.importsSeen(); n != 0 {
		m.t.Fatalf("%d logins were sent\n%s", n, out)
	}
	box.requireHolds(m.t, name, there, out)
	m.requireRefreshToken(name)
	m.requireMarked(name, "")
}

const day = 24 * time.Hour

func TestAnEndedLoginIsNotSentOverAWorkingOne(t *testing.T) {
	for _, verb := range []string{"move", "push"} {
		for _, shift := range []time.Duration{-day, day} {
			t.Run(verb+" "+shift.String(), func(t *testing.T) {
				m := noDefaultMachine(t, "home")
				m.addOAuthProfile("work")
				m.providerRefuses("work")
				m.boxes["home"].plantLogin("work", "theirs", shift, true)
				out, err := m.run("sr", "claude", verb, "work", "home")
				m.requireNothingMoved("work", "sk-ant-ort01-theirs", out)
				if err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "sr claude addr work") {
					t.Fatalf("it does not say that the login was refused and how to sign in: %v\n%s", err, out)
				}
			})
		}
	}
}

// Which of two logins a first move keeps, and what it says when it does not go
// on.
func TestAFirstMoveGoesByWhichLoginIsBetter(t *testing.T) {
	fails := func(b *grammarBox, how string) {
		armBox(b, func(b *grammarBox) { b.failing = map[string]string{"work": how} })
	}
	for _, tc := range []struct {
		name    string
		there   func(*grammarBox)
		undated bool     // the login here has no date
		moved   bool     // the login here is gone
		holds   string   // by the server, afterwards
		says    []string // when nothing moved
	}{
		{name: "this login, renewed there", moved: true, holds: "sk-ant-ort01-theirs",
			there: func(b *grammarBox) { b.plantLogin("work", "theirs", 0, true) }},
		{name: "an older one", moved: true, holds: newLoginRefreshToken,
			there: func(b *grammarBox) { b.plantLogin("work", "theirs", -time.Millisecond, true) }},
		{name: "a newer one that has ended", moved: true, holds: newLoginRefreshToken,
			there: func(b *grammarBox) { b.plantLogin("work", "theirs", day, true); fails(b, "invalid_grant") }},
		{name: "an ended one, and neither has a date", undated: true, moved: true, holds: newLoginRefreshToken,
			there: func(b *grammarBox) {
				b.plantLogin("work", "theirs", 0, false)
				fails(b, `Claude OAuth refresh failed: 400 Bad Request: {"error":"invalid_grant"}`)
			}},
		{name: "this login, ended there", moved: true, holds: newLoginRefreshToken,
			there: func(b *grammarBox) { b.plantLogin("work", "theirs", 0, true); fails(b, "invalid_grant") }},
		{name: "a newer one whose renewal got no verdict", holds: "sk-ant-ort01-theirs", says: []string{"newer"},
			there: func(b *grammarBox) {
				b.plantLogin("work", "theirs", day, true)
				fails(b, `Claude OAuth refresh failed: 503 Service Unavailable: {"error":"invalid_grant"}`)
			}},
		{name: "a newer one on hold", holds: "sk-ant-ort01-theirs", says: []string{"newer"},
			there: func(b *grammarBox) {
				b.plantLogin("work", "theirs", day, true)
				fails(b, "Claude OAuth refresh failed: 403 Forbidden: account_on_hold")
			}},
		{name: "one with no date", holds: "sk-ant-ort01-theirs", says: []string{"has no end date", "sr claude addr work", "sr claude remove work --server home"},
			there: func(b *grammarBox) { b.plantLogin("work", "theirs", 0, false) }},
		{name: "a dated one, and the one here has no date", undated: true, holds: "sk-ant-ort01-theirs", says: []string{"the one here has no end date", "sr claude addr work", "sr claude remove work --server home"},
			there: func(b *grammarBox) { b.plantLogin("work", "theirs", -day, true) }},
		{name: "one that the server has not read", holds: "sk-ant-ort01-theirs", says: []string{"has not checked it", "in a few minutes: `sr claude move work home`"},
			there: func(b *grammarBox) {
				b.plantLogin("work", "theirs", 0, false)
				armBox(b, func(b *grammarBox) { b.unchecked = true })
			}},
		{name: "this login, which the server cannot use now", holds: "sk-ant-ort01-theirs", says: []string{"cannot use it now", "sr claude addr work"},
			there: func(b *grammarBox) { b.plantLogin("work", "theirs", 0, true); fails(b, "context deadline exceeded") }},
		{name: "a server that does not say", holds: "sk-ant-ort01-theirs", says: []string{"could not read home's accounts", "in a few minutes: `sr claude move work home`"},
			there: func(b *grammarBox) {
				b.plantLogin("work", "theirs", -day, true)
				armBox(b, func(b *grammarBox) { b.noList = true })
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := noDefaultMachine(t, "home")
			m.addOAuthProfile("work")
			if tc.undated {
				login, _ := m.localCredential("work")
				login.RefreshTokenExpiresAt = 0
				if err := agentclaude.DefaultStore().ImportProfileCredential("work", *login); err != nil {
					t.Fatal(err)
				}
			}
			tc.there(m.boxes["home"])
			out, err := m.run("sr", "claude", "move", "work", "home")
			if tc.moved {
				if err != nil {
					t.Fatalf("move: %v\n%s", err, out)
				}
				m.boxes["home"].requireHolds(t, "work", tc.holds, out)
				m.requireNoLocalProfile("work")
				return
			}
			m.requireNothingMoved("work", tc.holds, out)
			for _, want := range tc.says {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("the refusal lacks %q: %v\n%s", want, err, out)
				}
			}
		})
	}
}

// The command that a refusal names for it sends the login here after all.
func TestAPersonCanSendTheLoginHereAnyway(t *testing.T) {
	m := noDefaultMachine(t, "home")
	m.addOAuthProfile("work")
	m.boxes["home"].plantLogin("work", "theirs", 0, false)
	if out, err := m.run("sr", "claude", "move", "work", "home"); err == nil {
		t.Fatalf("fixture: the move should be refused\n%s", out)
	}
	for _, args := range [][]string{{"claude", "remove", "work", "--server", "home"}, {"claude", "move", "work", "home"}} {
		if out, err := m.run("sr", args...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	m.boxes["home"].requireHolds(t, "work", newLoginRefreshToken, "")
	m.requireNoLocalProfile("work")
}

// A sign-in is newer than what the servers held then, dates or none. Somebody
// who signs in on the server after it has the newer one.
func TestAMoveKnowsThatASignInIsNewer(t *testing.T) {
	for _, later := range []bool{false, true} {
		m := noDefaultMachine(t, "home", "box2")
		for _, box := range m.boxes {
			box.plantLogin("work", "old", 0, false)
		}
		if out, err := m.run("sr", "claude", "addr", "work"); err != nil || !strings.Contains(out, "sr claude move work home") {
			t.Fatalf("fixture: the sign-in should name a move to each: %v\n%s", err, out)
		}
		if later {
			m.boxes["home"].plantLogin("work", "later", time.Hour, true)
		}
		out, err := m.run("sr", "claude", "move", "work", "home")
		if later {
			m.requireNothingMoved("work", "sk-ant-ort01-later", out)
			continue
		}
		if err != nil {
			t.Fatalf("move: %v\n%s", err, out)
		}
		m.boxes["home"].requireHolds(t, "work", newLoginRefreshToken, out)
	}
}

// What a sign-in is newer than is forgotten with the login or the name that it
// was said of.
func TestAnotherLoginOrNameIsNotKnownToBeNewer(t *testing.T) {
	m := noDefaultMachine(t, "home")
	store := agentclaude.DefaultStore()
	for name, change := range map[string]func() error{
		"imported": func() error {
			return store.ImportProfileCredential("imported", agentclaude.CredentialInfo{AccessToken: "a", RefreshToken: "r"})
		},
		"other": func() error { return store.RenameProfile("renamed", "other") },
	} {
		before := name
		if name == "other" {
			before = "renamed"
		}
		m.addOAuthProfile(before)
		if err := store.MarkProfileSupersedes(before, "home"); err != nil {
			t.Fatal(err)
		}
		if err := change(); err != nil {
			t.Fatal(err)
		}
		m.boxes["home"].plantLogin(name, "theirs", 0, false)
		out, err := m.run("sr", "claude", "move", name, "home")
		if err == nil {
			t.Fatalf("%s went over a login that may be newer\n%s", name, out)
		}
		m.requireNothingMoved(name, "sk-ant-ort01-theirs", out)
	}
}

// Claude Code takes the tokens out of a login that the provider refused.
func TestALoginThatClaudeCodeClearedIsNotMarkedAsMoving(t *testing.T) {
	m := noDefaultMachine(t, "home")
	m.addOAuthProfile("work")
	m.boxes["home"].plantLogin("work", "theirs", -day, true)
	writeCredentialAsClaudeCode(t, "work", "", "", time.Time{})
	out, err := m.run("sr", "claude", "move", "work", "home")
	if err == nil || !strings.Contains(err.Error(), "sr claude addr work") {
		t.Fatalf("move: %v\n%s", err, out)
	}
	m.requireMarked("work", "")
	m.boxes["home"].requireHolds(t, "work", "sk-ant-ort01-theirs", out)
}

type answers func(*http.Request) *http.Response

func (a answers) RoundTrip(req *http.Request) (*http.Response, error) { return a(req), nil }

// A push copies a setup token, and a revoked one goes nowhere either.
func TestARevokedSetupTokenIsNotPushed(t *testing.T) {
	m := noDefaultMachine(t, "home")
	m.addSetupTokenProfile("st")
	m.boxes["home"].plantLogin("st", "theirs", 0, false)
	daemon, err := proxy.OpenAccountRef(accounts.DefaultCodexStore(), agentclaude.DefaultStore(), &http.Client{Transport: answers(func(req *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Header: http.Header{}, Request: req,
			Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked."}}`))}
	})})
	if err != nil {
		t.Fatal(err)
	}
	daemon.UsageStatuses(context.Background())
	out, err := m.run("sr", "claude", "push", "st", "home")
	if err == nil || !strings.Contains(err.Error(), "revoked") || !strings.Contains(err.Error(), "sr claude add st") {
		t.Fatalf("push: %v\n%s", err, out)
	}
	m.boxes["home"].requireHolds(t, "st", "sk-ant-ort01-theirs", out)
}

// The daemon makes another profile the active one every few minutes, and a push
// takes a login that renews itself off this machine. So with two profiles it
// asks for the name, and a script is told the names and stops (found 2026-12-29).
func TestAPushWithoutANameTakesNoneOfTwoProfiles(t *testing.T) {
	m := noDefaultMachine(t, "home")
	m.addOAuthProfile("work")
	m.addOAuthProfile("play")
	out, err := m.run("sr", "claude", "push")
	if err == nil || !strings.Contains(err.Error(), "play, work") || m.boxes["home"].importsSeen() != 0 {
		t.Fatalf("%d logins were sent (%v)\n%s", m.boxes["home"].importsSeen(), err, out)
	}
	m.requireRefreshToken("work")
	m.requireRefreshToken("play")
	for typed, want := range map[string]string{"2\n": "work", "play\n": "play", "\n": "", "3\n": "out of range"} {
		var asked bytes.Buffer
		name, err := claudeRunner{store: agentclaude.DefaultStore(), in: strings.NewReader(typed), out: &asked}.loginToPush(true)
		if err != nil && !strings.Contains(err.Error(), cmp.Or(want, "no error")) || err == nil && name != want || !strings.Contains(asked.String(), "1) play\n  2) work\n") {
			t.Errorf("%q chooses %q (%v), want %q\n%s", typed, name, err, want, asked.String())
		}
	}
}

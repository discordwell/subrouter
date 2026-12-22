package main

// PATCHES 161: a name on the server's list is no proof that an upload landed,
// because a sign-in usually replaces an older login of the same name there. On
// 2026-12-22 a new login that never left the laptop was removed that way, and
// it was the only copy.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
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

// failingTailscale pins the box to a made-up Tailscale node, so that every
// request to it first runs `tailscale status`. The function it returns makes
// the next runs fail.
func (m *grammarMachine) failingTailscale(boxName string) func(runs int) {
	m.t.Helper()
	box := m.boxes[boxName]
	armBox(box, func(b *grammarBox) { b.pinned = true })
	port := box.URL[strings.LastIndex(box.URL, ":")+1:]
	writeServersJSON(m.t, fmt.Sprintf(`{"servers":[{"name":%q,"url":"http://0.0.0.0:%s","tailscaleNodeId":"node-1","adminToken":"box-admin"}]}`, boxName, port))
	fail := filepath.Join(m.home, "tailscale-fails")
	binary := filepath.Join(m.home, "tailscale-stub")
	script := "#!/bin/sh\nleft=$(cat '" + fail + "' 2>/dev/null || echo 0)\n" +
		"if [ \"$left\" -gt 0 ]; then echo $((left - 1)) > '" + fail + "'; exit 1; fi\n" +
		`printf '{"Self":{"ID":"self","Online":true},"Peer":{"k":{"ID":"node-1","DNSName":"box.example.ts.net.","TailscaleIPs":["127.0.0.1","0.0.0.0"],"Online":true}}}'` + "\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		m.t.Fatal(err)
	}
	m.t.Setenv(tailscaleBinaryEnv, binary)
	return func(runs int) {
		if err := os.WriteFile(fail, []byte(strconv.Itoa(runs)), 0o600); err != nil {
			m.t.Error(err)
		}
	}
}

// The owner's morning of 2026-12-22, step by step: a browser sign-in for a name
// that the box holds with an older login, an upload that Tailscale stopped
// before a byte left, and the move run again as the message said.
func TestASignInThatNeverLeftThisMachineIsSentByTheNextMove(t *testing.T) {
	for _, dated := range []bool{false, true} {
		t.Run(fmt.Sprintf("older login dated=%v", dated), func(t *testing.T) {
			m := noDefaultMachine(t, "home")
			box := m.boxes["home"]
			box.plantLogin("work", "old", -20*24*time.Hour, dated)
			failNext := m.failingTailscale("home")
			preflights := 0
			armBox(box, func(b *grammarBox) {
				b.onPreflight = func() {
					// The second one is the last request before the upload.
					if preflights++; preflights == 2 {
						failNext(1)
					}
				}
			})

			out, err := m.run("sr", "claude", "addr", "work")
			if err == nil || !strings.Contains(err.Error(), "could not verify Tailscale") {
				t.Fatalf("fixture: the upload should fail at Tailscale: %v\n%s", err, out)
			}
			if n := box.importsSeen(); n != 0 {
				t.Fatalf("fixture: %d uploads reached the box", n)
			}
			m.requireRefreshToken("work")

			again, err2 := m.run("sr", "claude", "move", "work")
			if err2 != nil {
				t.Fatalf("the move run again: %v\n%s", err2, again)
			}
			box.requireHolds(t, "work", newLoginRefreshToken, again)
			m.requireNoLocalProfile("work")
			if !strings.Contains(err.Error(), "nothing was sent, so it serves here again") {
				t.Fatalf("the failed add does not say that nothing was sent: %v", err)
			}
		})
	}
}

// An upload that certainly was not sent takes the mark off, although the box
// lists the name. A check that was not sent says nothing about the upload
// before it, which landed, so the mark stays.
func TestOnlyAnUploadThatNeverLeftTakesTheMarkOff(t *testing.T) {
	for _, down := range []bool{false, true} {
		t.Run(fmt.Sprintf("upload not sent, server down=%v", down), func(t *testing.T) {
			m := noDefaultMachine(t, "home")
			m.addOAuthProfile("work")
			box := m.boxes["home"]
			box.plantLogin("work", "old", 0, false)
			failNext := m.failingTailscale("home")
			preflights := 0
			armBox(box, func(b *grammarBox) {
				b.onPreflight = func() {
					// The second one is the last request before the upload.
					if preflights++; preflights == 2 && down {
						b.down = true
					} else if preflights == 2 {
						failNext(1)
					}
				}
			})
			if _, err := m.run("sr", "claude", "move", "work", "home"); err == nil || box.importsSeen() != 0 {
				t.Fatalf("fixture: the upload should fail unsent: %v", err)
			}
			m.requireMarked("work", "")
		})
	}
	t.Run("check not sent", func(t *testing.T) {
		m := noDefaultMachine(t, "home")
		m.addOAuthProfile("work")
		failNext := m.failingTailscale("home")
		armBox(m.boxes["home"], func(b *grammarBox) { b.onImport = func() { failNext(1) } })
		if _, err := m.run("sr", "claude", "move", "work", "home"); err == nil {
			t.Fatal("fixture: the check should fail")
		}
		m.boxes["home"].requireHolds(t, "work", newLoginRefreshToken, "")
		m.requireMarked("work", "home")
	})
}

// A move run again goes by which login the server holds, not by its name.
func TestAMoveRunAgainGoesByTheLoginTheServerHolds(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name    string
		there   func(*grammarBox)
		undated bool // the login here has no date
		sent    bool
		stays   bool
		holds   string
	}{
		{name: "this login, renewed there since", holds: "sk-ant-ort01-renewed",
			there: func(b *grammarBox) { b.plantLogin("work", "renewed", 0, true) }},
		{name: "an older login", sent: true, holds: newLoginRefreshToken,
			there: func(b *grammarBox) { b.plantLogin("work", "old", -20*day, true) }},
		{name: "a login that ends a millisecond sooner", sent: true, holds: newLoginRefreshToken,
			there: func(b *grammarBox) { b.plantLogin("work", "old", -time.Millisecond, true) }},
		{name: "a dead older login", sent: true, holds: newLoginRefreshToken,
			there: func(b *grammarBox) { plantDeadCopy(b, "work"); b.plantLogin("work", "old", -28*day, true) }},
		{name: "a login from before the dates", sent: true, holds: newLoginRefreshToken,
			there: func(b *grammarBox) { b.plantLogin("work", "old", 0, false) }},
		{name: "a server that keeps no dates", sent: true, stays: true, holds: "sk-ant-ort01-renewed",
			there: func(b *grammarBox) {
				b.plantLogin("work", "renewed", 0, false)
				armBox(b, func(b *grammarBox) { b.noDates = true })
			}},
		{name: "a login that the server has not read", stays: true, holds: "sk-ant-ort01-renewed",
			there: func(b *grammarBox) {
				b.plantLogin("work", "renewed", 0, false)
				armBox(b, func(b *grammarBox) { b.unchecked = true })
			}},
		{name: "a newer login", stays: true, holds: "sk-ant-ort01-newer",
			there: func(b *grammarBox) { b.plantLogin("work", "newer", day, true) }},
		{name: "the login here has no date", undated: true, stays: true, holds: "sk-ant-ort01-old",
			there: func(b *grammarBox) { b.plantLogin("work", "old", -20*day, true) }},
		{name: "neither has a date", undated: true, stays: true, holds: "sk-ant-ort01-old",
			there: func(b *grammarBox) { b.plantLogin("work", "old", 0, false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := noDefaultMachine(t, "home")
			m.addOAuthProfile("work")
			if tc.undated {
				if err := agentclaude.DefaultStore().ImportProfileCredential("work", agentclaude.CredentialInfo{
					AccessToken: "sk-ant-oat01-oauth-access", RefreshToken: newLoginRefreshToken, ExpiresAt: 4102444800000,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := agentclaude.DefaultStore().MarkProfileMoving("work", "home"); err != nil {
				t.Fatal(err)
			}
			box := m.boxes["home"]
			tc.there(box)
			out, err := m.run("sr", "claude", "move", "work", "home")
			if sent := box.importsSeen() > 0; sent != tc.sent {
				t.Fatalf("sent = %v, want %v (%v)\n%s", sent, tc.sent, err, out)
			}
			box.requireHolds(t, "work", tc.holds, out)
			if !tc.stays {
				if err != nil {
					t.Fatalf("the move run again: %v\n%s", err, out)
				}
				m.requireNoLocalProfile("work")
				return
			}
			m.requireRefreshToken("work")
			m.requireMarked("work", "home")
			if err == nil || !strings.Contains(err.Error(), "sr claude addr work") {
				t.Fatalf("the refusal does not say what to do: %v\n%s", err, out)
			}
		})
	}
}

// The answer to an upload is lost. Whether it landed is seen at the next run.
func TestAnUploadWithNoAnswerIsSettledByTheNextMove(t *testing.T) {
	for _, landed := range []bool{true, false} {
		t.Run(fmt.Sprintf("landed=%v", landed), func(t *testing.T) {
			m := noDefaultMachine(t, "home")
			box := m.boxes["home"]
			box.plantLogin("work", "old", -20*24*time.Hour, true)
			armBox(box, func(b *grammarBox) { b.cutImport, b.failImport = true, !landed })
			if out, err := m.run("sr", "claude", "addr", "work"); err == nil {
				t.Fatalf("fixture: the upload's answer should be lost\n%s", out)
			}
			m.requireMarked("work", "home")
			want := newLoginRefreshToken
			if landed {
				box.requireHolds(t, "work", newLoginRefreshToken, "")
				box.plantLogin("work", "renewed", 0, true)
				want = "sk-ant-ort01-renewed"
			}
			armBox(box, func(b *grammarBox) { b.cutImport, b.failImport, b.requests = false, false, nil })
			out, err := m.run("sr", "claude", "move", "work", "home")
			if err != nil {
				t.Fatalf("the move run again: %v\n%s", err, out)
			}
			if sent := box.sawMethod(http.MethodPost, serverAccountImportPath); sent == landed {
				t.Fatalf("landed = %v, and the move run again sent = %v\n%s", landed, sent, out)
			}
			box.requireHolds(t, "work", want, out)
			m.requireNoLocalProfile("work")
		})
	}
}

// Signing in again is what a stuck move tells a person to do. The new login
// ends that move, whatever the server holds.
func TestSigningInAgainEndsAStuckMove(t *testing.T) {
	m := noDefaultMachine(t, "home")
	m.addOAuthProfile("work")
	writeCredentialAsClaudeCode(t, "work", "sk-ant-oat01-stuck", "sk-ant-ort01-stuck", time.Now().Add(time.Hour))
	if err := agentclaude.DefaultStore().MarkProfileMoving("work", "home"); err != nil {
		t.Fatal(err)
	}
	// Newer than the login the stub signs in with, so that a move run again
	// would send nothing.
	m.boxes["home"].plantLogin("work", "old", time.Hour, true)
	out, err := m.run("sr", "claude", "addr", "work")
	if err != nil {
		t.Fatalf("sign in again: %v\n%s", err, out)
	}
	m.boxes["home"].requireHolds(t, "work", newLoginRefreshToken, out)
	m.requireNoLocalProfile("work")
}

// A Codex sign-in for a server exists only in the command that ran it. An
// upload that was not sent is tried again. One that may have arrived is not,
// since the import spends the login's refresh token.
func TestANewCodexLoginIsSentUntilItMayHaveArrived(t *testing.T) {
	interval := serverRestartRetryInterval
	serverRestartRetryInterval = time.Millisecond
	t.Cleanup(func() { serverRestartRetryInterval = interval })
	t.Run("not sent", func(t *testing.T) {
		m := noDefaultMachine(t, "home")
		failNext := m.failingTailscale("home")
		// The first failure is the read of the server's accounts after the
		// login, which the command does without. The other two are uploads.
		armBox(m.boxes["home"], func(b *grammarBox) { b.onPreflight = func() { failNext(3) } })
		out, err := m.run("sr", "server", "login", "home")
		if err != nil {
			t.Fatalf("login: %v\n%s", err, out)
		}
		if held := m.boxes["home"].codexKeys(t); len(held) != 1 || !strings.Contains(out, "could not be sent yet") {
			t.Fatalf("the box holds %v, want the new login, and the wait said\n%s", held, out)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		m := noDefaultMachine(t, "home")
		armBox(m.boxes["home"], func(b *grammarBox) { b.cutImport = true })
		out, err := m.run("sr", "server", "login", "home")
		if err == nil || !strings.Contains(out, "was not kept on this machine: sign in again") {
			t.Fatalf("login with the answer lost: %v\n%s", err, out)
		}
		if n := m.boxes["home"].importsSeen(); n != 1 {
			t.Fatalf("the login was sent %d times, want once\n%s", n, out)
		}
	})
}

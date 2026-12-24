package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// PATCHES §142: a saved reset about to expire is claimed, however much of the
// week is left. No test sends a request to a real provider.

// expiringWeek is a Claude account with used percent of its week spent, that
// holds one week reset ending in ends.
func expiringWeek(used float64, ends time.Duration) *claudeClaimProfile {
	return &claudeClaimProfile{week: used, grants: []bool{false}, usableEarly: true, ends: time.Now().Add(ends)}
}

// expiryDaemon is a daemon over profiles with every rule on, as serve sets it
// up: the owner's under-1-percent condition and §94's worth rule.
func expiryDaemon(t *testing.T, mode AutoResetMode, profiles map[string]*claudeClaimProfile) (*claudeClaimFake, *claudeClaimDaemon) {
	t.Helper()
	setAutoResetForTest(t, mode, true)
	setAutoResetWorthForTest(t, true)
	f := newClaudeClaimFake(t, profiles)
	return f, f.daemon(t, t.TempDir())
}

// passAt runs one background pass with the daemon's clock in ahead of now, and
// waits for the claim it started.
func (d *claudeClaimDaemon) passAt(in time.Duration) {
	d.t.Helper()
	setAutoResetClock(d.server, later(in))
	d.server.autoResetPass(context.Background())
	settle(d.t, d.server)
}

func (f *claudeClaimFake) wantClaims(when string, want int) {
	f.t.Helper()
	if claims, _ := f.counts(); claims != want {
		f.t.Fatalf("%s: %d claims, want %d", when, claims, want)
	}
}

// wantUses checks how many of name's resets were used, however many requests came,
// and that all of those carried one request id.
func (f *claudeClaimFake) wantUses(when, name string, want int) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if ids := slices.Compact(slices.Sorted(slices.Values(f.requests))); f.profiles[name].used != want || len(ids) > 1 {
		f.t.Fatalf("%s: %d resets used under the requests %v, want %d and one request", when, f.profiles[name].used, f.requests, want)
	}
}

// failReads answers name's usage reads with a 500 while failing says so.
func (f *claudeClaimFake) failReads(d *claudeClaimDaemon, name string, failing *bool) {
	d.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		response, err := f.anthropic(req)
		if *failing && err == nil && req.URL.Path == "/api/oauth/usage" && strings.HasSuffix(req.Header.Get("Authorization"), "tok-"+name) {
			response.StatusCode, response.Status = http.StatusInternalServerError, "500 Internal Server Error"
		}
		return response, err
	})}
}

// refuseReads answers every account's usage reads with a 429 while refusing says
// so. It returns how often a claim waited to ask again; no test sits through that.
func (f *claudeClaimFake) refuseReads(d *claudeClaimDaemon, refusing *bool) *int {
	waits, sleep := 0, claudeResetSleep
	claudeResetSleep = func(context.Context, time.Duration) error { waits++; return nil }
	f.t.Cleanup(func() { claudeResetSleep = sleep })
	next := d.server.AccountRef.client.Transport
	d.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		response, err := next.RoundTrip(req)
		if *refusing && err == nil && req.URL.Path == "/api/oauth/usage" {
			response.StatusCode, response.Status = http.StatusTooManyRequests, "429 Too Many Requests"
		}
		return response, err
	})}
	return &waits
}

// The bug: 22 Claude week resets were to be lost at their expiry, because a
// claim needed under 1% left. An account at 40% used whose reset expires in 30
// minutes claims it, with no turn at a limit and no session on it. The log line
// and the published decision say why.
func TestAResetAboutToExpireIsClaimedWithMostOfTheWeekLeft(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 30*time.Minute)})
	d.passAt(0)
	f.wantClaims("30 minutes before the reset expires", 1)
	if week := f.profiles["held"].week; week != 0 {
		t.Fatalf("the week reads %.0f%% used after the claim, want 0", week)
	}
	const why = "a claim is due because it is about to expire, however much is left: a claim gives back the 40.0% of the week that is used"
	decision := d.decision("held")
	if decision.Verdict != AutoResetClaimed || decision.Kind != "week" || decision.Moment != "expiry" || decision.Left != "60.0%" ||
		!strings.Contains(decision.Reason, why) || !strings.Contains(decision.Reason, "the reading after it shows the week back") {
		t.Fatalf("last decision %+v, want the week reset claimed because it was about to expire", decision)
	}
	for _, message := range []string{autoResetClaimingMessage, autoResetFinishedMessage} {
		if lines := jsonLogLines(d.logs, message); len(lines) != 1 || !strings.Contains(fmt.Sprint(lines[0]["reason"]), why) {
			t.Fatalf("%q lines %v, want one that says the reset was about to expire", message, lines)
		}
	}
}

// The safeties that hold at every moment hold here. The first case is the
// calibration, and a reserve does not hold a claim back at this moment, as it
// holds none back at the other two.
func TestTheExpiryMomentKeepsEverySafety(t *testing.T) {
	for _, c := range []struct {
		name   string
		mode   AutoResetMode
		change func(*testing.T, *claudeClaimFake, *claudeClaimDaemon)
		claims int
		lines  int
		// why is in the last decision's reason; "" when nothing is decided.
		why string
	}{
		{name: "real", mode: AutoResetReal, claims: 1, why: "because it is about to expire"},
		{name: "an owner's reserve", mode: AutoResetReal, claims: 1, why: "because it is about to expire", change: func(_ *testing.T, _ *claudeClaimFake, d *claudeClaimDaemon) {
			d.server.AccountReserves = map[string]float64{"held": 0.05}
		}},
		{name: "shadow", mode: AutoResetShadow, lines: 1, why: "because it is about to expire"},
		{name: "off", mode: AutoResetOff},
		{name: "a pin-only account", mode: AutoResetReal, change: func(_ *testing.T, _ *claudeClaimFake, d *claudeClaimDaemon) {
			listPinOnly(d.server, "held")
		}, why: "claimed by hand only"},
		{name: "a dead credential", mode: AutoResetReal, change: func(_ *testing.T, _ *claudeClaimFake, d *claudeClaimDaemon) {
			account, _ := d.server.autoResetOwnAccount(accounts.ProviderClaude, "held")
			d.server.AccountRef.noteCredResult(account, fmt.Errorf("Claude OAuth refresh failed: 400 invalid_grant"))
		}, why: "its credential is dead"},
		{name: "a kind this daemon does not know", mode: AutoResetReal, change: func(t *testing.T, _ *claudeClaimFake, d *claudeClaimDaemon) {
			t.Cleanup(accounts.UseResetKinds(nil))
			d.measure()
		}, why: "of a kind this daemon does not know"},
		{name: "a week given back since the last reading", mode: AutoResetReal, change: func(_ *testing.T, f *claudeClaimFake, _ *claudeClaimDaemon) {
			f.set("held", func(p *claudeClaimProfile) { p.week = 0 })
		}, why: "nothing was sent: on the live reading before the claim, a claim gives back the 0.0% of the week"},
		{name: "a reset that needs the limit reached", mode: AutoResetReal, change: func(_ *testing.T, f *claudeClaimFake, d *claudeClaimDaemon) {
			f.set("held", func(p *claudeClaimProfile) { p.usableEarly = false })
			d.measure()
		}, why: "this reset only applies at a usage limit"},
		{name: "a draining daemon", mode: AutoResetReal, change: func(_ *testing.T, _ *claudeClaimFake, d *claudeClaimDaemon) {
			d.server.Lifecycle.Drain()
		}, why: "starts no claim"},
	} {
		for _, at := range []struct {
			name    string
			ends    time.Duration
			refused bool
		}{{"half an hour before", 30 * time.Minute, false}, {"in the last minutes", 15 * time.Minute, false}, {"in the last minutes, unread", 15 * time.Minute, true}} {
			if at.refused && strings.Contains(c.why, "live reading") {
				continue
			}
			t.Run(c.name+" "+at.name, func(t *testing.T) {
				f, d := expiryDaemon(t, c.mode, map[string]*claudeClaimProfile{"held": expiringWeek(40, at.ends)})
				if c.change != nil {
					c.change(t, f, d)
				}
				f.refuseReads(d, &at.refused)
				for pass := range 3 {
					d.passAt(time.Duration(pass) * 10 * time.Second)
				}
				f.wantClaims(c.name, c.claims)
				lines := wouldClaimLines(d.logs)
				if len(lines) != c.lines {
					t.Fatalf("%d would-claim lines, want %d: %v", len(lines), c.lines, lines)
				}
				if reason := d.decision("held").Reason; (reason == "") != (c.why == "") || !strings.Contains(reason, c.why) {
					t.Fatalf("the last decision says %q, want %q", reason, c.why)
				}
			})
		}
	}
}

// An old reading does not say what was spent since. So a week that read unused is
// claimed in the last minutes when no reading can be had: that costs nothing, as
// the claim keeps the roll. A claim that may restart the seven days is not made.
func TestAnOldReadingDoesNotSayWhatAClaimAdds(t *testing.T) {
	for _, c := range []struct {
		name   string
		used   float64
		clock  accounts.ClockRestart
		claims int
	}{{"read unused", 0, accounts.ClockRestartMeasuredNo, 1}, {"read 40% used, with a clock nobody knows", 40, accounts.ClockRestartUnknown, 0}} {
		t.Run(c.name, func(t *testing.T) {
			kinds := accounts.ResetKinds()
			for i := range kinds {
				kinds[i].RestartsClock = c.clock
			}
			t.Cleanup(accounts.UseResetKinds(kinds))
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(c.used, 19*time.Minute)})
			refusing := true
			f.refuseReads(d, &refusing)
			d.server.AccountRef.InvalidateUsageStatusCache()
			d.passAt(0)
			f.wantClaims(c.name, c.claims)
		})
	}
}

// A claim that went by the last answered reading, 40% used, is settled by a later
// one that shows the week given back with a little spent since. Unsettled, it
// would hold back the account's next reset until the week rolls.
func TestAClaimOnAnOldReadingIsSettledByALaterOne(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 19*time.Minute)})
	refusing := true
	f.refuseReads(d, &refusing)
	d.server.AccountRef.InvalidateUsageStatusCache()
	d.passAt(0)
	f.wantClaims("on the last answered reading", 1)
	key := autoResetKey(accounts.Account{ID: "held", Provider: accounts.ProviderClaude})
	if why := d.server.autoResetUnsettledClaim(key, nil); why == "" {
		t.Fatal("calibration: the claim was settled with no reading after it")
	}
	refusing = false
	f.set("held", func(p *claudeClaimProfile) { p.week = 3 })
	ref := d.server.AccountRef
	ref.usageWindowsMu.Lock()
	ref.usageWindowsFailures = nil // the refused reading after the claim holds off the next one
	ref.usageWindowsMu.Unlock()
	d.measure()
	d.passAt(time.Minute)
	if why := d.server.autoResetUnsettledClaim(key, nil); why != "" {
		t.Fatalf("a reading of the week at 3%% left the claim unsettled: %q", why)
	}
}

// What the last minutes may go by when no reading can be had: one of this login
// that is under a day old. The login stays the same when the daemon renews its
// token, which it does every eight hours.
func TestTheLastMinutesGoByAReadingOfThisLoginOnly(t *testing.T) {
	store := func(access, refresh string, ends time.Duration) func(*testing.T, *AccountRef) {
		return func(t *testing.T, ref *AccountRef) {
			if err := ref.claudeStore.ImportProfileCredential("held", agentclaude.CredentialInfo{AccessToken: access, RefreshToken: refresh,
				SubscriptionType: "max", ExpiresAt: time.Now().Add(ends).UnixMilli()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	aged := func(by time.Duration) func(*testing.T, *AccountRef) {
		return func(_ *testing.T, ref *AccountRef) { ref.ageResets("held", by) }
	}
	for _, c := range []struct {
		name   string
		change func(*testing.T, *AccountRef)
		claims int
	}{
		{"a token that is renewed", store("tok-held", "refresh-held", 30*time.Second), 1},
		{"a new sign-in", store("tok-held-2", "refresh-held-2", 2*time.Hour), 0},
		{"a reading of 23 hours ago", aged(23 * time.Hour), 1},
		{"a reading of 25 hours ago", aged(25 * time.Hour), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 15*time.Minute)})
			d.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/v1/oauth/token" {
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{}, Request: req,
						Body: io.NopCloser(strings.NewReader(`{"access_token":"tok-held-2","refresh_token":"refresh-held-2","expires_in":28800}`))}, nil
				}
				if req.Header.Get("Authorization") == "Bearer tok-held-2" {
					req.Header.Set("Authorization", "Bearer tok-held")
				}
				return f.anthropic(req)
			})}
			refusing := true
			f.refuseReads(d, &refusing)
			c.change(t, d.server.AccountRef)
			d.passAt(0)
			f.wantClaims(c.name, c.claims)
		})
	}
}

// The bug of §160.1: a reset that the daemon could not claim expired without a
// line in the log. In the last hour one Warn says so for each account and
// reason, however many passes look at it, and the row's last decision says it
// too. Before the last hour nothing does.
func TestAResetNotClaimedInItsLastHourIsSaidOnce(t *testing.T) {
	setBlock := func(change func(map[string]any)) func(*testing.T, *claudeClaimFake, *claudeClaimDaemon) {
		return func(_ *testing.T, f *claudeClaimFake, d *claudeClaimDaemon) {
			f.set("held", func(p *claudeClaimProfile) { p.block = change })
			d.measure()
		}
	}
	grantOf := func(block map[string]any, i int) map[string]any { return block["grants"].([]any)[i].(map[string]any) }
	for _, c := range []struct {
		name    string
		profile func(*claudeClaimProfile)
		change  func(*testing.T, *claudeClaimFake, *claudeClaimDaemon)
		why     string
	}{
		{name: "a block that waits for the limit", why: "this reset only applies at a usage limit",
			profile: func(p *claudeClaimProfile) { p.usableEarly = false }},
		{name: "a block that says not usable, and needs no limit", why: "not usable right now", change: setBlock(func(block map[string]any) {
			grantOf(block, 0)["usable_now"], grantOf(block, 0)["use_requires_limit"] = false, false
		})},
		{name: "a paused reset", why: "paused", change: setBlock(func(block map[string]any) { grantOf(block, 0)["paused"] = true })},
		{name: "no reset offered next", why: "next_grant_id is null", change: setBlock(func(block map[string]any) { block["next_grant_id"] = nil })},
		{name: "a later reset offered next", why: "is not the one Anthropic offers next",
			profile: func(p *claudeClaimProfile) { p.grants = []bool{false, true} },
			change:  setBlock(func(block map[string]any) { block["next_grant_id"] = grantOf(block, 1)["id"] })},
		{name: "a new sign-in whose block nobody can read", why: "have not been read", change: func(t *testing.T, f *claudeClaimFake, d *claudeClaimDaemon) {
			d.passAt(-time.Minute)
			d.server.AccountRef.claudeResetStatuses["held"] = claudeResetStatusEntry{}
			setBlock(func(block map[string]any) {
				clear(block)
				block["eligible"], block["ineligible_reason"] = false, "unavailable"
			})(t, f, d)
		}},
		{name: "nothing to give back", why: "adds under 1%", profile: func(p *claudeClaimProfile) { p.week = 0 }},
		{name: "a pin-only account", why: "claimed by hand only", change: func(_ *testing.T, _ *claudeClaimFake, d *claudeClaimDaemon) {
			listPinOnly(d.server, "held")
		}},
		{name: "a dead credential", why: "its credential is dead", change: func(_ *testing.T, _ *claudeClaimFake, d *claudeClaimDaemon) {
			account, _ := d.server.autoResetOwnAccount(accounts.ProviderClaude, "held")
			d.server.AccountRef.noteCredResult(account, fmt.Errorf("Claude OAuth refresh failed: 400 invalid_grant"))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// 60 minutes and 30 seconds: the last hour starts between the first two passes.
			held := expiringWeek(40, time.Hour+30*time.Second)
			if c.profile != nil {
				c.profile(held)
			}
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": held})
			if c.change != nil {
				c.change(t, f, d)
			}
			d.passAt(0)
			if lines := jsonLogLines(d.logs, autoResetNotClaimedMessage); len(lines) != 0 {
				t.Fatalf("before the last hour: %v, want nothing said", lines)
			}
			for in := time.Minute; in < 4*time.Minute; in += 10 * time.Second {
				d.passAt(in)
			}
			f.wantClaims(c.name, 0)
			lines := jsonLogLines(d.logs, autoResetNotClaimedMessage)
			if len(lines) != 1 || lines[0]["level"] != "WARN" || lines[0]["account"] != "held" ||
				lines[0]["reset_expires_at"] != held.ends.UTC().Format(time.RFC3339) || !strings.Contains(fmt.Sprint(lines[0]["reason"]), c.why) {
				t.Fatalf("the log says %v, want one Warn that names the account, the expiry and %q", lines, c.why)
			}
			if last := autoResetRows(t, d.server)["held"].Last; last == nil || last.Moment != "expiry" || last.Verdict != AutoResetNoClaim || !strings.Contains(last.Reason, c.why) {
				t.Fatalf("the row's last decision is %+v, want no claim for %q", last, c.why)
			}
		})
	}
}

// The bug of §160.2: one refusal by Anthropic ended the last hour's tries. A
// claim answered with a definite no 59 minutes before the expiry is sent again
// after ten minutes, and lands once when Anthropic then accepts, on a daemon that
// nobody asks for its usage in between. Since §170.4 so is one whose answer leaves it
// open whether the reset was used, since the usage page still lists it. Only a reset
// that Anthropic says is used gets no second request.
func TestAClaimThatUsedNothingIsTriedAgainInTheLastHour(t *testing.T) {
	noResetWaits(t)
	for _, c := range []struct {
		status int
		body   string
		again  bool
	}{
		{http.StatusOK, `{"result":"not_limited"}`, true},
		{http.StatusOK, `{"result":"ineligible"}`, true},
		{http.StatusOK, `{"result":"cooldown"}`, true},
		{http.StatusForbidden, `{}`, true},
		{http.StatusTooManyRequests, `{}`, true},
		{http.StatusOK, `{"result":"already_used"}`, false},
		{http.StatusOK, `{"result":"unavailable"}`, true},
		{http.StatusBadRequest, `{}`, true},
		{http.StatusBadGateway, `{}`, true},
	} {
		t.Run(fmt.Sprint(c.status, c.body), func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
			f.answer = func() (int, string) { return c.status, c.body }
			d.passAt(0)
			refused, _ := f.counts()
			if refused == 0 {
				t.Fatal("calibration: no claim was sent 59 minutes before the expiry")
			}
			f.answer = nil
			d.passAt(9 * time.Minute)
			f.wantClaims("inside ten minutes of the refusal", refused)
			for in := 11 * time.Minute; in < 58*time.Minute; in += time.Minute {
				d.passAt(in)
			}
			want, week := refused, 40.0
			if c.again {
				want, week = refused+1, 0
			}
			f.wantClaims("by the end of the hour", want)
			if got := f.profiles["held"].week; got != week {
				t.Fatalf("the week reads %.0f%% used at the end of the hour, want %.0f", got, week)
			}
		})
	}
}

// A refusal at the wall two days before does not cost the last hour. At the wall
// the latch holds as it did (TestAFailedClaimLeavesTheTurnWithTodaysAnswer).
func TestARefusalAtTheWallDaysBeforeDoesNotBlockTheLastHour(t *testing.T) {
	held := expiringWeek(95, 48*time.Hour+30*time.Minute)
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": held, "spare": {week: 40}})
	setAutoResetWorthForTest(t, false)
	f.answer = func() (int, string) { return http.StatusOK, `{"result":"not_limited"}` }
	d.pinSession("conversation", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	d.turn("conversation", opusModel)
	f.wantClaims("at the wall", 1)
	f.answer = nil
	f.set("held", func(p *claudeClaimProfile) { p.week = 70 })
	d.measure()
	d.passAt(47 * time.Hour)
	f.wantClaims("before the last hour", 1)
	d.passAt(48 * time.Hour)
	f.wantClaims("in the last hour", 2)
	if week := f.profiles["held"].week; week != 0 {
		t.Fatalf("the week reads %.0f%% used after the last hour, want 0", week)
	}
}

// expiringCodex is a daemon over one Codex account, its credit list read.
func expiringCodex(t *testing.T, account *codexClaimAccount) *codexClaimFake {
	t.Helper()
	setAutoResetForTest(t, AutoResetReal, true)
	setAutoResetWorthForTest(t, true)
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: account})
	memory := f.server.AccountRef.sharedHeldResets()
	f.server.readCodexResetExpiries(context.Background(), memory, time.Now())
	memory.reads.Wait()
	return f
}

func (f *codexClaimFake) passAt(in time.Duration) {
	f.t.Helper()
	setAutoResetClock(f.server, later(in))
	f.server.autoResetPass(context.Background())
	settle(f.t, f.server)
}

// The bug of §170.1: one refusal by OpenAI, a 429 too, ended the last hour's tries
// for a Codex credit, and a refusal by a code in a 200 was even taken for a redeem.
// Neither uses a credit (§93.4), so the consume is sent again after ten minutes, and
// the credit is redeemed once when OpenAI accepts. After an answer that leaves it
// open whether the credit was used, the list of credits says that it was not
// (§170.4).
func TestARefusedConsumeIsTriedAgainInTheLastHour(t *testing.T) {
	noResetWaits(t)
	for _, c := range []struct {
		status int
		body   string
		known  bool // that no credit was used
	}{
		{http.StatusTooManyRequests, `{}`, true},
		{http.StatusUnauthorized, `{}`, true},
		{http.StatusBadRequest, `{}`, true},
		{http.StatusOK, `{"code":"nothing_to_reset","windows_reset":0}`, true},
		{http.StatusOK, `{"code":"no_credit","windows_reset":0}`, true},
		{http.StatusOK, `{"code":"a_code_nobody_knows"}`, false},
		{http.StatusOK, `{}`, false},
		{http.StatusBadGateway, `{}`, false},
	} {
		t.Run(fmt.Sprint(c.status, c.body), func(t *testing.T) {
			f := expiringCodex(t, &codexClaimAccount{used: 60, resetAfter: 5 * 24 * 3600, credits: []accounts.RateLimitResetCredit{
				autoResetTestCredit("credit-soon", 59*time.Minute), autoResetTestCredit("credit-late", 20*24*time.Hour)}})
			f.consumeStatus, f.consumeBody = c.status, c.body
			f.passAt(0)
			first, _ := f.counts()
			if first == 0 {
				t.Fatal("calibration: no consume was sent 59 minutes before the expiry")
			}
			if verdict := f.decision(heldCodex).Verdict; verdict != map[bool]AutoResetVerdict{true: AutoResetFailed, false: AutoResetMayHaveLanded}[c.known] {
				t.Fatalf("after the answer the row says %s", verdict)
			}
			f.consumeStatus = 0
			f.passAt(9 * time.Minute)
			f.wantConsumes("inside ten minutes of the answer", first)
			for in := 11 * time.Minute; in < 58*time.Minute; in += time.Minute {
				f.passAt(in)
			}
			f.wantConsumes("by the end of the hour", first+1)
			if held := f.accounts[heldCodex].credits; held[0].Status != "redeemed" || held[1].Status != "available" {
				t.Fatalf("the credits read %+v, want credit-soon redeemed and credit-late left", held)
			}
		})
	}
}

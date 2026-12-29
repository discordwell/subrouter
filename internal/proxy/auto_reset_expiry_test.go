package proxy

import (
	"context"
	"fmt"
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
// minutes claims it, with no turn at a limit and no session on it.
func TestAResetAboutToExpireIsClaimedWithMostOfTheWeekLeft(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 30*time.Minute)})
	d.passAt(0)
	f.wantClaims("30 minutes before the reset expires", 1)
	if last, week := d.decision("held"), f.profiles["held"].week; week != 0 || last.Verdict != AutoResetClaimed || last.Moment != "expiry" {
		t.Fatalf("the week reads %.0f%% used and the last decision is %+v, want 0 and a claim because of the expiry", week, last)
	}
}

// Shadow and a kind of reset that this daemon does not know hold a claim back
// at this moment too. A reserve does not, as it holds none back at the others.
func TestTheExpiryMomentKeepsEverySafety(t *testing.T) {
	for _, c := range []struct {
		name   string
		mode   AutoResetMode
		change func(*testing.T, *claudeClaimDaemon)
		claims int
	}{
		{"an owner's reserve", AutoResetReal, func(_ *testing.T, d *claudeClaimDaemon) {
			d.server.AccountReserves = keeping(map[string]float64{"held": 0.05})
		}, 1},
		{"shadow", AutoResetShadow, func(*testing.T, *claudeClaimDaemon) {}, 0},
		{"an account kept for pinned chats", AutoResetReal, func(_ *testing.T, d *claudeClaimDaemon) { listPinOnly(d.server, "held") }, 0},
		{"a kind this daemon does not know", AutoResetReal, func(t *testing.T, d *claudeClaimDaemon) {
			t.Cleanup(accounts.UseResetKinds(nil))
			d.measure()
		}, 0},
	} {
		for ends, unread := range map[time.Duration]bool{30 * time.Minute: false, 15 * time.Minute: true} {
			t.Run(fmt.Sprintf("%s, %s before", c.name, ends), func(t *testing.T) {
				f, d := expiryDaemon(t, c.mode, map[string]*claudeClaimProfile{"held": expiringWeek(40, ends)})
				c.change(t, d)
				f.refuseReads(d, &unread)
				d.passAt(0)
				f.wantClaims(c.name, c.claims)
			})
		}
	}
}

// An old reading does not say what was spent since. So a week that read unused is
// claimed in the last minutes when no reading can be had: that costs nothing, as
// the claim keeps the roll.
func TestAnOldReadingDoesNotSayWhatAClaimAdds(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(0, 25*time.Minute)})
	refusing := true
	f.refuseReads(d, &refusing)
	d.passAt(0)
	f.wantClaims("a week that has just read unused", 0)
	d.passAt(autoResetReadingMaxAge + time.Minute)
	f.wantClaims("a week that read unused some minutes ago, and no reading to be had", 1)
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

// When no reading can be had in the last minutes, an earlier one of this login
// will do. After a new sign-in it may be another account's.
func TestTheLastMinutesGoByAReadingOfThisLoginOnly(t *testing.T) {
	for login, claims := range map[string]int{"held": 1, "held-2": 0} {
		t.Run(login, func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 15*time.Minute)})
			f.profiles["held-2"] = f.profiles["held"]
			refusing := true
			f.refuseReads(d, &refusing)
			if err := d.server.AccountRef.claudeStore.ImportProfileCredential("held", agentclaude.CredentialInfo{AccessToken: "tok-" + login,
				RefreshToken: "refresh-" + login, SubscriptionType: "max", ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli()}); err != nil {
				t.Fatal(err)
			}
			d.passAt(0)
			f.wantClaims(login, claims)
		})
	}
}

// The bug of §160.1: a reset that the daemon could not claim expired without a
// line in the log. In the last hour one Warn says so for each account and
// reason, however many passes look at it, and the row's last decision says it
// too. Before the last hour nothing does. The story
// the-last-hour-of-a-saved-reset has more of the reasons.
func TestAResetNotClaimedInItsLastHourIsSaidOnce(t *testing.T) {
	block := func(f *claudeClaimFake, d *claudeClaimDaemon, change func(map[string]any)) {
		f.set("held", func(p *claudeClaimProfile) { p.block = change })
		d.measure()
	}
	for why, change := range map[string]func(*claudeClaimFake, *claudeClaimDaemon){
		"next_grant_id is null": func(f *claudeClaimFake, d *claudeClaimDaemon) {
			block(f, d, func(block map[string]any) { block["next_grant_id"] = nil })
		},
		"have not been read": func(f *claudeClaimFake, d *claudeClaimDaemon) { // a new sign-in, whose block nobody can read
			d.passAt(-time.Minute)
			d.server.AccountRef.claudeResetStatuses["held"] = claudeResetStatusEntry{}
			block(f, d, func(block map[string]any) {
				clear(block)
				block["eligible"], block["ineligible_reason"] = false, "unavailable"
			})
		},
		"its credential is dead": func(_ *claudeClaimFake, d *claudeClaimDaemon) {
			account, _ := d.server.autoResetOwnAccount(accounts.ProviderClaude, "held")
			d.server.AccountRef.noteCredResult(account, fmt.Errorf("Claude OAuth refresh failed: 400 invalid_grant"))
		},
	} {
		t.Run(why, func(t *testing.T) {
			// The last hour starts between the first two passes.
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, time.Hour+30*time.Second)})
			change(f, d)
			d.passAt(0)
			if lines := jsonLogLines(d.logs, autoResetNotClaimedMessage); len(lines) != 0 {
				t.Fatalf("before the last hour: %v, want nothing said", lines)
			}
			for in := time.Minute; in < 4*time.Minute; in += 10 * time.Second {
				d.passAt(in)
			}
			f.wantClaims(why, 0)
			lines := jsonLogLines(d.logs, autoResetNotClaimedMessage)
			if len(lines) != 1 || lines[0]["level"] != "WARN" || lines[0]["account"] != "held" || !strings.Contains(fmt.Sprint(lines[0]["reason"]), why) {
				t.Fatalf("the log says %v, want one Warn that names the account and %q", lines, why)
			}
			if last := autoResetRows(t, d.server)["held"].Last; last == nil || !strings.Contains(last.Reason, why) {
				t.Fatalf("the row's last decision is %+v, want %q", last, why)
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
	f.server.readDueCodexCredits(context.Background(), time.Now())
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

// The credit that is about to end may be used by somebody else since the list was read.
// OpenAI would then take the next one, which lasts for weeks, for an account with room.
func TestTheLastHourUsesNoOtherCreditThanTheOneThatEnds(t *testing.T) {
	f := expiringCodex(t, &codexClaimAccount{used: 60, resetAfter: 5 * 24 * 3600, credits: []accounts.RateLimitResetCredit{
		autoResetTestCredit("credit-soon", 59*time.Minute), autoResetTestCredit("credit-late", 20*24*time.Hour)}})
	f.set(heldCodex, func(a *codexClaimAccount) { a.credits[0].Status = "redeemed" })
	f.passAt(0)
	f.wantConsumes("after somebody else used the credit that ends", 0)
	if reason := f.decision(heldCodex).Reason; !strings.Contains(reason, "not in the next") {
		t.Errorf("the claim was not held back by the credit's end: %s", reason)
	}
}

// Nor does an account that is out 40 hours before its week rolls: the credit that ends tomorrow was worth that, and
// the one that lasts is not. The daemon decides by the list that it knows, which can be a day old.
func TestAClaimAtTheLimitIsDecidedForTheCreditThatItUses(t *testing.T) {
	for _, gone := range []bool{false, true} {
		f := expiringCodex(t, &codexClaimAccount{used: 60, resetAfter: 40 * 3600, credits: []accounts.RateLimitResetCredit{
			autoResetTestCredit("credit-soon", 20*time.Hour), autoResetTestCredit("credit-late", 20*24*time.Hour)}})
		f.set(heldCodex, func(a *codexClaimAccount) {
			if a.used = 100; gone {
				a.credits[0].Status = "redeemed"
			}
		})
		f.post("conversation")
		settle(t, f.server)
		f.wantConsumes(fmt.Sprintf("with the credit that ends tomorrow gone: %v", gone), map[bool]int{false: 1, true: 0}[gone])
	}
}

// autoResetUnsettledClaim says why key's last automatic claim is not settled,
// read as a decision reads its latch, or "" when it is.
func (s Server) autoResetUnsettledClaim(key string, readings map[autoResetMeter]autoResetReading) string {
	latch := s.autoResetLatchNow(key, readings)
	if !latch.unsettled() {
		return ""
	}
	return fmt.Sprintf("its %s started at %s is not settled: no reading since shows %s back, and until one does no other claim follows",
		latch.words(), latch.StartedAt.UTC().Format(time.RFC3339), autoResetMetersWords(latch.Meters))
}

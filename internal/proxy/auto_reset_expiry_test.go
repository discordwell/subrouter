package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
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

// Nothing is claimed for its expiry before the last hour, and a claim whose
// live read keeps failing is tried ten minutes apart in that hour, until the last
// twenty minutes, which need none (§169).
func TestAFailedClaimIsTriedEveryTenMinutesOfTheHourBeforeTheExpiry(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 2*time.Hour)})
	failing := false
	f.failReads(d, "held", &failing)
	d.passAt(59 * time.Minute)
	if decision := d.decision("held"); decision.Verdict != "" {
		t.Fatalf("61 minutes before the expiry the daemon decided %+v, want nothing yet", decision)
	}
	failing = true
	var tries []time.Duration
	for in := 61 * time.Minute; in < 100*time.Minute; in += 10 * time.Second {
		before := len(jsonLogLines(d.logs, autoResetClaimingMessage))
		if d.passAt(in); len(jsonLogLines(d.logs, autoResetClaimingMessage)) > before {
			tries = append(tries, in)
		}
		if decision := d.decision("held"); decision.Verdict != AutoResetFailed {
			t.Fatalf("%s in: last decision %+v, want the failed try to stay in view", in, decision)
		}
	}
	if len(tries) != 4 || tries[1]-tries[0] < 10*time.Minute || tries[1]-tries[0] > 11*time.Minute {
		t.Fatalf("tries at %v, want 4, ten minutes apart", tries)
	}
	f.wantClaims("while the live read fails", 0)
	if reason := d.decision("held").Reason; !strings.Contains(reason, "nothing was sent: the live reading before the claim failed") {
		t.Fatalf("the failed try says %q", reason)
	}
}

// A try after a failed one claims, once the read answers again.
func TestTheNextTryClaimsOnceTheReadAnswers(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 55*time.Minute)})
	failing := true
	f.failReads(d, "held", &failing)
	d.passAt(0)
	failing = false
	d.passAt(5 * time.Minute)
	f.wantClaims("inside ten minutes of the failed try", 0)
	d.passAt(11 * time.Minute)
	f.wantClaims("at the next try", 1)
}

// What a claim must add, on facts, 30 minutes before the reset expires. The
// pool needs nothing and every meter is far from its limit, so §93's
// condition, §94's rule and §103's gate would each stop these.
func TestAClaimBeforeTheExpiryMustAddOnePercent(t *testing.T) {
	const day = 24 * time.Hour
	for _, c := range []struct {
		name   string
		kind   autoResetKind
		left   float64
		toRoll time.Duration
		claim  bool
		why    string
	}{
		{"a Claude week with nothing used", autoResetKindWeek, 1, 3 * day, false, "gives back the 0.0% of the week that is used"},
		{"a Claude week 1% used", autoResetKindWeek, 0.99, 3 * day, true, "gives back the 1.0%"},
		{"a Claude week, ten hours to its roll", autoResetKindWeek, 0.6, 10 * time.Hour, true, "gives back the 40.0%"},
		{"a Fable meter 30% used", autoResetKindFable, 0.7, 3 * day, true, "gives back the 30.0% of the Fable meter"},
		// 84 hours is half a week.
		{"a Codex week ahead of pace", autoResetKindCodexCredit, 0.2, 84 * time.Hour, true, "skips the 84h to the roll, 50.0% of a 168h window, and throws away the 20.0%"},
		{"a Codex week on pace", autoResetKindCodexCredit, 0.5, 84 * time.Hour, false, "adds under 1%"},
		{"a Codex week behind pace, 10% used", autoResetKindCodexCredit, 0.9, 84 * time.Hour, false, "adds under 1%"},
		{"a Codex week 60% used, ten hours to its roll", autoResetKindCodexCredit, 0.4, 10 * time.Hour, false, "adds under 1%"},
		{"a Codex week that just began", autoResetKindCodexCredit, 1, 7 * day, false, "adds under 1%"},
		{"a Codex week at its limit", autoResetKindCodexCredit, 0, 5 * day, true, "skips the 120h to the roll"},
		{"a Claude week that rolls first", autoResetKindWeek, 0.3, 20 * time.Minute, false, "comes first and gives it back free"},
		{"a Codex week that rolls first", autoResetKindCodexCredit, 0, 20 * time.Minute, false, "comes first and gives it back free"},
	} {
		f := worthFixture{kind: c.kind, left: c.left, toRoll: c.toRoll, expires: 30 * time.Minute}.facts(false)
		f.moment = autoResetBeforeExpiry
		d := decideAutoReset(f)
		want := AutoResetNoClaim
		if c.claim {
			want = AutoResetWouldClaim
		}
		if d.Verdict != want || !strings.Contains(d.Reason, c.why) {
			t.Errorf("%s: %s, want %s for %q: %s", c.name, d.Verdict, want, c.why, d.Reason)
		}
	}
}

// The week rolls 20 minutes from now and the reset expires in 50. The claim
// waits for the roll, sends nothing while the new week is unspent, and then
// gives back what was spent since.
func TestAWeekThatRollsBeforeTheExpiryIsClaimedAfterItsRoll(t *testing.T) {
	held := expiringWeek(70, 50*time.Minute)
	held.roll = 20 * time.Minute
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": held})
	d.passAt(0)
	f.wantClaims("before the roll", 0)
	if reason := d.decision("held").Reason; !strings.Contains(reason, "comes first and gives it back free") {
		t.Fatalf("before the roll the decision says %q", reason)
	}
	d.passAt(21 * time.Minute)
	f.wantClaims("after the roll, on a reading from before it", 0)
	f.set("held", func(p *claudeClaimProfile) { p.week, p.roll = 0, 7*24*time.Hour })
	d.measure()
	d.passAt(22 * time.Minute)
	f.wantClaims("after the roll, with nothing spent", 0)
	f.set("held", func(p *claudeClaimProfile) { p.week = 3 })
	d.measure()
	d.passAt(40 * time.Minute)
	f.wantClaims("after the roll, with 3% spent", 1)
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

// The bug of §169: when Anthropic refused every reading of the last hour, nothing
// was claimed and the resets lapsed. Twelve accounts reach one expiry, and every
// reading is refused from 65 minutes before it. Before the last twenty minutes
// nothing is sent. Then each reset is used once, a pass apart, with no wait for a
// reading, and the later reset that each account holds stays.
func TestTwelveResetsAreUsedOnceWhenEveryReadingIsRefused(t *testing.T) {
	profiles := map[string]*claudeClaimProfile{}
	for i := range 12 {
		held := expiringWeek(float64(20+6*i), 65*time.Minute)
		held.grants = []bool{false, true}
		profiles[fmt.Sprintf("held-%02d", i)] = held
	}
	f, d := expiryDaemon(t, AutoResetReal, profiles)
	refusing := true
	waits := f.refuseReads(d, &refusing)
	for in := time.Duration(0); in < 45*time.Minute; in += 10 * time.Second {
		d.passAt(in)
	}
	f.wantClaims("before the last twenty minutes", 0)
	if *waits == 0 {
		t.Fatal("calibration: before the last twenty minutes no try waited for a reading")
	}
	*waits = 0
	for pass := range 13 {
		d.passAt(45*time.Minute + time.Duration(pass)*10*time.Second)
	}
	f.wantClaims("two minutes into the last twenty", 12)
	if *waits != 0 {
		t.Fatalf("the claims waited %d times for a reading", *waits)
	}
	for in := 48 * time.Minute; in < 65*time.Minute; in += time.Minute {
		d.passAt(in)
	}
	f.wantClaims("by the expiry", 12)
	for name, held := range f.profiles {
		if held.week != 0 || !reflect.DeepEqual(held.grants, []bool{true}) {
			t.Fatalf("%s has %.0f%% of its week used and holds %v, want its week back and the later reset left", name, held.week, held.grants)
		}
	}
}

// The bug of §170.7: a usage page that answers, and says nothing of the resets or
// calls them unavailable, counted as an answer, so the last minutes claimed nothing.
// It is no answer about the resets, and what it says of the week still counts: with
// nothing used, nothing is claimed. By hand the same.
func TestAPageThatIsSilentAboutResetsIsNoAnswer(t *testing.T) {
	unavailable := func(block map[string]any) {
		clear(block)
		block["eligible"], block["ineligible_reason"] = false, "unavailable"
	}
	for _, c := range []struct {
		name   string
		silent bool
		used   float64
		uses   int
	}{{"no resets in it", true, 40, 1}, {"resets unavailable", false, 40, 1}, {"no resets in it, and an unused week", true, 0, 0}} {
		held := func() *claudeClaimProfile { return expiringWeek(40, 30*time.Minute) }
		hide := func(p *claudeClaimProfile) {
			if p.week, p.silent = c.used, c.silent; !c.silent {
				p.block = unavailable
			}
		}
		t.Run(c.name, func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": held()})
			f.set("held", hide)
			d.passAt(0)
			f.wantClaims("before the last twenty minutes", 0)
			for in := 11 * time.Minute; in < 29*time.Minute; in += time.Minute {
				d.passAt(in)
			}
			f.wantUses("by the expiry", "held", c.uses)
		})
		t.Run(c.name+", by hand", func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": held()})
			f.set("held", hide)
			key := "held\x00" + string(accounts.ProviderClaude)
			d.server.AccountRef.usageWindowsMu.Lock()
			entry := d.server.AccountRef.usageWindows[key]
			entry.resetAt = entry.resetAt.Add(-time.Hour)
			d.server.AccountRef.usageWindows[key] = entry
			d.server.AccountRef.usageWindowsMu.Unlock()
			if response := d.byHand(); response.Result != "reset" || response.StatusSource != "cache" {
				t.Fatalf("by hand: %+v, want the claim made on the last answered reading", response)
			}
		})
	}
}

// A try that sent nothing, 20 minutes and 10 seconds before the expiry, does not
// hold off the first one inside the last twenty minutes. A claim that was sent
// keeps its ten minutes there, and so does a try inside them that sent nothing.
func TestOnlyASentClaimHoldsOffTheLastMinutes(t *testing.T) {
	const last = 10 * time.Second // the last twenty minutes begin
	start := func(t *testing.T, refusing *bool) (*claudeClaimFake, *claudeClaimDaemon) {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 20*time.Minute+last)})
		f.refuseReads(d, refusing)
		return f, d
	}
	t.Run("nothing was sent before them", func(t *testing.T) {
		refusing := true
		f, d := start(t, &refusing)
		d.passAt(0)
		if tries := len(jsonLogLines(d.logs, autoResetClaimingMessage)); tries != 1 {
			t.Fatalf("calibration: %d tries before the last twenty minutes, want 1", tries)
		}
		f.wantClaims("before the last twenty minutes", 0)
		d.passAt(last + time.Second)
		f.wantClaims("at their beginning", 1)
	})
	t.Run("a refused claim was sent before them", func(t *testing.T) {
		refusing := false
		f, d := start(t, &refusing)
		f.answer = func() (int, string) { return http.StatusOK, `{"result":"cooldown"}` }
		d.passAt(0)
		f.answer = nil
		d.passAt(last + time.Second)
		d.passAt(9 * time.Minute)
		f.wantClaims("inside ten minutes of the refusal", 1)
		d.passAt(11 * time.Minute)
		f.wantClaims("after them", 2)
	})
	t.Run("nothing was sent inside them", func(t *testing.T) {
		refusing := true
		f, d := start(t, &refusing)
		refs, next := d.server.AccountRef, d.server.AccountRef.client
		refs.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/oauth/profile" {
				return nil, fmt.Errorf("no answer")
			}
			return next.Transport.RoundTrip(req)
		})}
		d.passAt(time.Minute)
		refs.client = next
		d.passAt(10 * time.Minute)
		f.wantClaims("inside ten minutes of the try", 0)
		d.passAt(12 * time.Minute)
		f.wantClaims("after them", 1)
	})
}

// Never twice, on an account whose usage row is gone, as every row of a daemon is
// once one of its claims has landed. The claim is carried out, its answer gets lost,
// and the usage page shows the old figures on and on: the week 40% used, and both
// resets. Whether the claim went by a reading of its own or by the last answered
// one, no other request follows, here or from the next worker, but the same one
// again, which uses nothing more. Before §169 the 40% counted as back, since the
// record began with no reading, and the next claim was a second one.
func TestALostAnswerInTheLastHourNeverUsesASecondReset(t *testing.T) {
	for _, c := range []struct {
		name string
		ends time.Duration
		read bool
	}{{"on a fresh reading", 59 * time.Minute, true}, {"on the last answered reading", 19 * time.Minute, false}} {
		t.Run(c.name, func(t *testing.T) {
			held := expiringWeek(40, c.ends)
			held.grants = []bool{false, false}
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": held})
			refusing := !c.read
			f.refuseReads(d, &refusing)
			d.server.AccountRef.InvalidateUsageStatusCache()
			f.lost, f.behind = true, true
			d.passAt(0)
			f.wantClaims("the claim whose answer got lost", 1)
			f.lost, f.behind = false, false
			d.passAt(9 * time.Minute)
			f.wantClaims("nine minutes later", 1)
			d.passAt(11 * time.Minute)
			f.wantUses("eleven minutes later", "held", 1)
			refusing = false
			d.measure()
			d.passAt(12 * time.Minute)
			f.wantUses("once the week reads 40% used", "held", 1)
			next := f.daemon(t, d.server.AutoResetStateDir)
			for in := 13 * time.Minute; in < c.ends; in += time.Minute {
				next.passAt(in)
			}
			f.wantUses("the next worker", "held", 1)
		})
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
		return func(_ *testing.T, ref *AccountRef) {
			key := "held\x00" + string(accounts.ProviderClaude)
			ref.usageWindowsMu.Lock()
			entry := ref.usageWindows[key]
			entry.resetAt = entry.resetAt.Add(-by)
			ref.usageWindows[key] = entry
			ref.usageWindowsMu.Unlock()
		}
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
		{name: "a block that can no longer be read", why: "have not been read", change: func(t *testing.T, f *claudeClaimFake, d *claudeClaimDaemon) {
			d.passAt(-time.Minute)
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

// A second reason and a second account each get a line of their own, and a
// claim that no reading has settled says that no other follows it.
func TestEachReasonAndEachAccountNotClaimedGetsItsOwnLine(t *testing.T) {
	waits := func() *claudeClaimProfile {
		held := expiringWeek(40, 55*time.Minute)
		held.usableEarly = false
		return held
	}
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"a": waits(), "b": waits(), "c": expiringWeek(40, 55*time.Minute)})
	f.answer = func() (int, string) { return http.StatusOK, `{"result":"already_used"}` }
	said := func() map[string][]string {
		out := map[string][]string{}
		for _, line := range jsonLogLines(d.logs, autoResetNotClaimedMessage) {
			account, reason := fmt.Sprint(line["account"]), fmt.Sprint(line["reason"])
			out[account] = append(out[account], strings.TrimSpace(reason[:strings.IndexAny(reason, ":(")]))
		}
		return out
	}
	want := map[string][]string{"a": {"not usable now"}, "b": {"not usable now"}}
	d.passAt(0)
	d.passAt(5 * time.Minute)
	if got := said(); !reflect.DeepEqual(got, want) {
		t.Fatalf("while c's claim is ten minutes young the log says %v, want %v", got, want)
	}
	f.set("a", func(p *claudeClaimProfile) {
		p.block = func(block map[string]any) { block["grants"].([]any)[0].(map[string]any)["paused"] = true }
	})
	d.measure()
	d.passAt(20 * time.Minute)
	d.passAt(30 * time.Minute)
	want["a"], want["c"] = append(want["a"], "Anthropic has paused this saved reset"), []string{"never twice"}
	f.wantClaims("in all", 1)
	if got := said(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the log says %v, want %v", got, want)
	}
}

// Only the daemon that holds an account claims for it.
func TestAPeersExpiringResetIsLeftToThePeer(t *testing.T) {
	boxFake, box := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"on-the-box": expiringWeek(40, 30*time.Minute)})
	laptopFake, laptop := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"on-the-laptop": expiringWeek(40, 30*time.Minute)})
	laptop.server.RemotePool = NewRemotePool(box.proxy.URL, "", "")
	laptop.passAt(0)
	laptopFake.wantClaims("the laptop's own account", 1)
	boxFake.wantClaims("the box's account, after the laptop's pass", 0)
	box.passAt(0)
	boxFake.wantClaims("the box's account, after its own pass", 1)
}

// Never twice. Anthropic's answer leaves it unknown whether the reset was used, and
// its usage page shows no resets after it, as on 2026-11-23 for an hour (§102).
// Readings that still show the week 40% used settle nothing, so no second claim
// follows in the hour; one that shows it back does.
func TestAnUnsettledClaimBeforeTheExpiryIsNotRepeated(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
	f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
	d.passAt(0)
	f.wantClaims("the first try", 1)
	if decision := d.decision("held"); decision.Verdict != AutoResetMayHaveLanded {
		t.Fatalf("last decision %+v, want a claim that may have landed", decision)
	}
	f.answer = nil
	f.set("held", func(p *claudeClaimProfile) {
		p.block = func(block map[string]any) {
			clear(block)
			block["eligible"], block["ineligible_reason"] = false, "unavailable"
		}
	})
	for _, in := range []time.Duration{11 * time.Minute, 30 * time.Minute, 50 * time.Minute} {
		d.measure()
		d.passAt(in)
		f.wantClaims(in.String()+" later, the week still at 40%", 1)
	}
	if decision := d.decision("held"); decision.Verdict != AutoResetMayHaveLanded || !strings.Contains(decision.Reason, "it is not known whether the claim of ") {
		t.Fatalf("last decision %+v, want it to say that nobody knows yet", decision)
	}
	key := autoResetKey(accounts.Account{ID: "held", Provider: accounts.ProviderClaude})
	if why := d.server.autoResetUnsettledClaim(key, nil); !strings.Contains(why, "is not settled") {
		t.Fatalf("a reading at 40%% settled the claim: %q", why)
	}
	f.set("held", func(p *claudeClaimProfile) { p.week = 0 })
	d.measure()
	d.passAt(51 * time.Minute)
	if why := d.server.autoResetUnsettledClaim(key, nil); why != "" {
		t.Fatalf("a reading of the week back left the claim unsettled: %q", why)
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

// A claim that Anthropic refuses every time is sent six times in the hour.
func TestARefusedClaimIsSentSixTimesInTheHour(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, time.Hour)})
	f.answer = func() (int, string) { return http.StatusOK, `{"result":"not_limited"}` }
	for in := 10 * time.Second; in < time.Hour; in += 10 * time.Second {
		d.passAt(in)
	}
	f.wantClaims("in the hour", 6)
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

// The next worker reads the refusal from disk: it waits out the ten minutes and
// then claims.
func TestARefusalIsRememberedOverARestart(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
	f.answer = func() (int, string) { return http.StatusOK, `{"result":"not_limited"}` }
	d.passAt(0)
	f.wantClaims("the refused try", 1)
	f.answer = nil
	next := f.daemon(t, d.server.AutoResetStateDir)
	next.passAt(5 * time.Minute)
	f.wantClaims("the next worker, inside the ten minutes", 1)
	next.passAt(11 * time.Minute)
	next.passAt(30 * time.Minute)
	f.wantClaims("the next worker, after them", 2)
}

// The bug of §165: a worker that took over while the old one's claim ran, and had
// looked at its record, went on taking that claim for one that may have landed.
// When Anthropic had refused it, the reset lapsed.
func TestAWorkerThatSawAClaimRunLearnsHowItEnded(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		again  bool
	}{
		{http.StatusOK, `{"result":"cooldown"}`, true},
		{http.StatusOK, `{"result":"already_used"}`, false},
	} {
		t.Run(fmt.Sprint(c.status, c.body), func(t *testing.T) {
			f, old := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
			fresh := f.daemon(t, old.server.AutoResetStateDir)
			f.hold = make(chan struct{})
			f.answer = func() (int, string) { return c.status, c.body }
			setAutoResetClock(old.server, later(0))
			old.server.autoResetPass(context.Background())
			waitClaiming(t, f)
			fresh.passAt(time.Minute)
			f.wantClaims("the new worker, while the old one's claim runs", 1)
			close(f.hold)
			settle(t, old.server)
			f.answer = nil
			fresh.passAt(5 * time.Minute)
			f.wantClaims("the new worker, inside the ten minutes", 1)
			fresh.passAt(11 * time.Minute)
			fresh.passAt(30 * time.Minute)
			want := 1
			if c.again {
				want = 2
			}
			f.wantClaims("the new worker, after them", want)
		})
	}
}

// Four accounts reach one expiry together, and one of them cannot be read. The
// daemon starts one claim a pass, and the one that fails holds up none of the
// rest.
func TestAccountsThatExpireTogetherAreClaimedAPassApart(t *testing.T) {
	names := []string{"a", "b", "c", "d"}
	profiles := map[string]*claudeClaimProfile{}
	for _, name := range names {
		profiles[name] = expiringWeek(40, 55*time.Minute)
	}
	f, d := expiryDaemon(t, AutoResetReal, profiles)
	failing := true
	f.failReads(d, "a", &failing)
	for pass := range names {
		d.passAt(time.Duration(pass) * 10 * time.Second)
		if started := len(jsonLogLines(d.logs, autoResetClaimingMessage)); started != pass+1 {
			t.Fatalf("after pass %d the daemon had started %d claims, want one a pass", pass+1, started)
		}
	}
	f.wantClaims("after four passes", 3)
	left := map[string]float64{}
	for name, profile := range f.profiles {
		left[name] = profile.week
	}
	if want := map[string]float64{"a": 40, "b": 0, "c": 0, "d": 0}; !reflect.DeepEqual(left, want) {
		t.Fatalf("weeks used %v, want %v", left, want)
	}
	failing = false
	d.passAt(12 * time.Minute)
	f.wantClaims("once the failed one is tried again", 4)
}

// A claim that takes long holds up neither the next account's claim nor the
// turns on its own account, which is not at its limit.
func TestASlowClaimBeforeTheExpiryHoldsUpNothing(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{
		"a": expiringWeek(40, 55*time.Minute), "b": expiringWeek(40, 55*time.Minute)})
	f.hold = make(chan struct{})
	d.pinSession("conversation", "a")
	d.server.autoResetPass(context.Background())
	waitClaiming(t, f)
	answered := make(chan claudeAnswer, 1)
	go func() { answered <- d.ask("conversation", opusModel, nil) }()
	select {
	case answer := <-answered:
		if answer.status != http.StatusOK || !strings.Contains(answer.body, "msg_a") {
			t.Fatalf("a turn during the claim got %+v, want its own account's answer", answer)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a turn waited for a claim on an account that is not at its limit")
	}
	d.server.autoResetPass(context.Background())
	waitClaiming(t, f)
	close(f.hold)
	settle(t, d.server)
	f.wantClaims("both accounts", 2)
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

// A Codex credit about to expire is redeemed on an account ahead of pace, and
// left on one behind it, where a claim would throw away more than it skips. A
// credit that expires later is never spent for the one that expires now.
func TestACodexCreditAboutToExpireIsRedeemedWhenItAddsTime(t *testing.T) {
	credits := func() []accounts.RateLimitResetCredit {
		return []accounts.RateLimitResetCredit{autoResetTestCredit("credit-late", 20*24*time.Hour), autoResetTestCredit("credit-soon", 30*time.Minute)}
	}
	held := func(f *codexClaimFake) (left []string) {
		for _, credit := range f.accounts[heldCodex].credits {
			if credit.Status == "available" {
				left = append(left, credit.ID)
			}
		}
		return left
	}
	const fiveDays = int64(5 * 24 * 3600)

	ahead := expiringCodex(t, &codexClaimAccount{used: 60, resetAfter: fiveDays, credits: credits()})
	ahead.passAt(0)
	ahead.passAt(11 * time.Minute)
	if got := held(ahead); !reflect.DeepEqual(got, []string{"credit-late"}) {
		t.Fatalf("60%% used with five days to the roll left credits %v, want credit-soon spent alone", got)
	}
	if decision := ahead.decision(heldCodex); decision.Verdict != AutoResetClaimed ||
		!strings.Contains(decision.Reason, "a claim is due because it is about to expire") || !strings.Contains(decision.Reason, "the credit credit-soon was redeemed") {
		t.Fatalf("last decision %+v, want credit-soon redeemed because it was about to expire", decision)
	}

	behind := expiringCodex(t, &codexClaimAccount{used: 20, resetAfter: fiveDays, credits: credits()})
	behind.passAt(0)
	if got := held(behind); len(got) != 2 {
		t.Fatalf("20%% used with five days to the roll left credits %v, want both", got)
	}

	// A plan metered over 30 days, just begun: 30 days to the roll is the whole
	// window and not four weeks of one.
	const thirtyDays = int64(30 * 24 * 3600)
	monthly := expiringCodex(t, &codexClaimAccount{window: thirtyDays, resetAfter: thirtyDays, credits: credits()})
	monthly.passAt(0)
	if got := held(monthly); len(got) != 2 {
		t.Fatalf("an unused 30-day window left credits %v, want both", got)
	}

	// The credit was spent elsewhere since the list was read: the live list
	// offers only the one that expires in 20 days.
	elsewhere := expiringCodex(t, &codexClaimAccount{used: 60, resetAfter: fiveDays, credits: credits()})
	elsewhere.set(heldCodex, func(a *codexClaimAccount) { a.credits[1].Status = "redeemed" })
	elsewhere.passAt(0)
	if got := held(elsewhere); !reflect.DeepEqual(got, []string{"credit-late"}) {
		t.Fatalf("credits left %v, want credit-late untouched", got)
	}
	if reason := elsewhere.decision(heldCodex).Reason; !strings.Contains(reason, "nothing was sent") {
		t.Fatalf("the decision says %q, want nothing sent", reason)
	}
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

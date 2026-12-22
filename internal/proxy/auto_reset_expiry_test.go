package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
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
// live read keeps failing is tried six times in that hour, ten minutes apart.
func TestAFailedClaimIsTriedSixTimesInTheHourBeforeTheExpiry(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 2*time.Hour)})
	failing := false
	f.failReads(d, "held", &failing)
	d.passAt(59 * time.Minute)
	if decision := d.decision("held"); decision.Verdict != "" {
		t.Fatalf("61 minutes before the expiry the daemon decided %+v, want nothing yet", decision)
	}
	failing = true
	var tries []time.Duration
	for in := 61 * time.Minute; in < 121*time.Minute; in += 10 * time.Second {
		before := len(jsonLogLines(d.logs, autoResetClaimingMessage))
		if d.passAt(in); len(jsonLogLines(d.logs, autoResetClaimingMessage)) > before {
			tries = append(tries, in)
		}
		if decision := d.decision("held"); in < 119*time.Minute && decision.Verdict != AutoResetFailed {
			t.Fatalf("%s in: last decision %+v, want the failed try to stay in view", in, decision)
		}
	}
	if len(tries) != 6 || tries[1]-tries[0] < 10*time.Minute || tries[1]-tries[0] > 11*time.Minute {
		t.Fatalf("tries at %v, want 6, ten minutes apart", tries)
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
		t.Run(c.name, func(t *testing.T) {
			f, d := expiryDaemon(t, c.mode, map[string]*claudeClaimProfile{"held": expiringWeek(40, 30*time.Minute)})
			if c.change != nil {
				c.change(t, f, d)
			}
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
// claim whose answer is unsettled says that no other follows it.
func TestEachReasonAndEachAccountNotClaimedGetsItsOwnLine(t *testing.T) {
	waits := func() *claudeClaimProfile {
		held := expiringWeek(40, 55*time.Minute)
		held.usableEarly = false
		return held
	}
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"a": waits(), "b": waits(), "c": expiringWeek(40, 55*time.Minute)})
	f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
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

// Never twice. Anthropic's answer leaves it unknown whether the reset was used.
// Later readings that still show the week 40% used settle nothing, so no second
// claim follows in the hour; one that shows it back does.
func TestAnUnsettledClaimBeforeTheExpiryIsNotRepeated(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
	f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
	d.passAt(0)
	f.wantClaims("the first try", 1)
	if decision := d.decision("held"); decision.Verdict != AutoResetMayHaveLanded {
		t.Fatalf("last decision %+v, want a claim that may have landed", decision)
	}
	for _, in := range []time.Duration{11 * time.Minute, 30 * time.Minute, 50 * time.Minute} {
		d.measure()
		d.passAt(in)
		f.wantClaims(in.String()+" later, the week still at 40%", 1)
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
// nobody asks for its usage in between. An answer that leaves it open whether the
// reset was used gets no second request, though Anthropic would accept that too.
func TestOnlyADefiniteRefusalIsTriedAgainInTheLastHour(t *testing.T) {
	sleep := claudeResetSleep
	claudeResetSleep = func(context.Context, time.Duration) error { return nil }
	t.Cleanup(func() { claudeResetSleep = sleep })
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
		{http.StatusOK, `{"result":"unavailable"}`, false},
		{http.StatusBadRequest, `{}`, false},
		{http.StatusBadGateway, `{}`, false},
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
// then claims. A record from a build that did not say whether the claim was
// refused counts as one that may have landed.
func TestARefusalIsRememberedOverARestart(t *testing.T) {
	for _, older := range []bool{false, true} {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
		f.answer = func() (int, string) { return http.StatusOK, `{"result":"not_limited"}` }
		d.passAt(0)
		f.wantClaims("the refused try", 1)
		f.answer = nil
		stateDir := d.server.AutoResetStateDir
		if older {
			for _, name := range latchFiles(t, stateDir) {
				path := filepath.Join(stateDir, "auto-reset", filepath.Base(name))
				var record map[string]any
				raw, err := os.ReadFile(path)
				if err != nil || json.Unmarshal(raw, &record) != nil {
					t.Fatalf("the record %s did not read: %v: %s", path, err, raw)
				}
				delete(record, "refused")
				raw, _ = json.Marshal(record)
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		next := f.daemon(t, stateDir)
		next.passAt(5 * time.Minute)
		f.wantClaims("the next worker, inside the ten minutes", 1)
		next.passAt(11 * time.Minute)
		next.passAt(30 * time.Minute)
		want := 2
		if older {
			want = 1
		}
		f.wantClaims(fmt.Sprintf("the next worker, after them (an older record: %v)", older), want)
	}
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
		{http.StatusBadGateway, `{}`, false},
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

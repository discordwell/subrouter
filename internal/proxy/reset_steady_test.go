package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// PATCHES §96: need holds its answer near its bar, a choice keeps its place
// through a short gap in the pool's need, and an account whose automatic
// claim has not settled is not chosen. Every provider here is a fake.

// weekNeed is the Claude week's need read through needs at now, with its
// 24-hour pressure day and its 6-hour pressure six rising by trend (nil for
// none yet).
// choiceNow is the clock of these tests.
var choiceNow = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

func wantWords(t *testing.T, what, text string, words ...string) {
	t.Helper()
	for _, w := range words {
		if !strings.Contains(text, w) {
			t.Fatalf("%s: %q does not say %q", what, text, w)
		}
	}
}

func weekNeed(needs *resetNeeds, now time.Time, day, six float64, trend *float64) MeterNeed {
	pressure := map[string]Pressure{"1h": measured(six), "6h": measured(six), "24h": measured(day)}
	return readNeed(needs, now, needOf(pressure, trend))
}

func readNeed(needs *resetNeeds, now time.Time, raw MeterNeed) MeterNeed {
	meters := []UsagePoolMeter{{Provider: string(accounts.ProviderClaude), Meter: usageMeterWeek, Need: &raw}}
	needs.hold(meters, now)
	return *meters[0].Need
}

func wantNeed(t *testing.T, what string, got MeterNeed, answer ResetNeed, held bool, words ...string) {
	t.Helper()
	if got.Answer != answer || got.Held != held {
		t.Fatalf("%s: need %s (held %v), want %s (held %v): %s", what, got.Answer, got.Held, answer, held, got.Why)
	}
	wantWords(t, what, got.Why, words...)
}

// 1. Need holds near its bar. From yes, 0.98 and 0.95 stay yes and say so,
// with where it turns no; 0.89 is no. From no, 0.98 is no and 1.0 is yes.
// The rising case turns it yes and holds it the same way.
func TestNeedHoldsItsYesUntilThePressureFallsUnderTheHoldBar(t *testing.T) {
	needs := &resetNeeds{}
	at := func(minutes int) time.Time { return choiceNow.Add(time.Duration(minutes) * time.Minute) }
	wantNeed(t, "1.02", weekNeed(needs, at(0), 1.02, 1.02, nil), ResetNeedYes, false, "the 24-hour pressure is 1.02, at or above 1.0")
	for i, pressure := range []float64{0.98, 0.95} {
		if raw := needOf(map[string]Pressure{"24h": measured(pressure), "6h": measured(pressure)}, nil); raw.Answer != ResetNeedNo {
			t.Fatalf("calibration: the figures alone at %.2f answer %s", pressure, raw.Answer)
		}
		got := weekNeed(needs, at(1+i), pressure, pressure, nil)
		wantNeed(t, "after a yes", got, ResetNeedYes, true, fmt.Sprintf("still yes: the 24-hour pressure is %.2f, and it turns no under 0.9", pressure))
		if got.Window != "24h" {
			t.Fatalf("a held yes reads the window %q, want 24h", got.Window)
		}
	}
	wantNeed(t, "0.89", weekNeed(needs, at(3), 0.89, 0.89, nil), ResetNeedNo, false, "the 24-hour pressure is 0.89, under 1.0")
	wantNeed(t, "0.98 from no", weekNeed(needs, at(4), 0.98, 0.98, nil), ResetNeedNo, false, "the 24-hour pressure is 0.98, under 1.0")
	wantNeed(t, "1.0 from no", weekNeed(needs, at(5), 1.0, 1.0, nil), ResetNeedYes, false, "at or above 1.0")

	rising := &resetNeeds{}
	wantNeed(t, "rising to 1.15", weekNeed(rising, at(0), 0.8, 0.95, figure(0.2)), ResetNeedYes, false, "is 1.15, at or above 1.1")
	held := weekNeed(rising, at(1), 0.8, 0.9, figure(0.05))
	wantNeed(t, "rising 0.95", held, ResetNeedYes, true,
		"still yes: the 24-hour pressure is 0.80, and the 6-hour pressure 0.90 plus its trend +0.05 is 0.95, and it turns no under 0.9")
	if held.Window != "6h" {
		t.Fatalf("a yes the rising case holds reads the window %q, want 6h", held.Window)
	}
	wantNeed(t, "rising 0.85", weekNeed(rising, at(2), 0.8, 0.85, figure(0)), ResetNeedNo, false, "is 0.85, under 1.1")
}

// 2. Without a figure a yes holds for 30 minutes, then need is unknown and
// the yes is gone. A daemon that has just started answers from the figures
// alone.
func TestAYesHoldsThirtyMinutesWithoutAFigure(t *testing.T) {
	none := needOf(map[string]Pressure{}, nil)
	needs := &resetNeeds{}
	wantNeed(t, "1.02", weekNeed(needs, choiceNow, 1.02, 1.02, nil), ResetNeedYes, false)
	for _, after := range []time.Duration{10 * time.Minute, 30 * time.Minute} {
		wantNeed(t, "no figure "+after.String()+" on", readNeed(needs, choiceNow.Add(after), none), ResetNeedYes, true,
			"still yes: no window has a pressure now, and the last one said yes "+shortDuration(after)+" ago", "a yes holds for 30m")
	}
	wantNeed(t, "no figure 31 minutes on", readNeed(needs, choiceNow.Add(31*time.Minute), none), ResetNeedUnknown, false,
		"no window has enough history")
	wantNeed(t, "0.95 once the yes is gone", weekNeed(needs, choiceNow.Add(32*time.Minute), 0.95, 0.95, nil), ResetNeedNo, false)

	started := &resetNeeds{}
	wantNeed(t, "a new daemon at 0.95", weekNeed(started, choiceNow, 0.95, 0.95, nil), ResetNeedNo, false)
	wantNeed(t, "a new daemon with no figure", readNeed(started, choiceNow, none), ResetNeedUnknown, false)
}

// claudeWeekHistory is a usage history as worthClaude seeds it: each
// account's Claude week rising at its rate for 49 hours, its clock 100 hours
// before the live readings.
func claudeWeekHistory(t *testing.T, burns map[string]float64) *UsageHistory {
	t.Helper()
	now := time.Now().Add(-100 * time.Hour).Truncate(time.Second)
	h := burnHistory(t, now)
	for id, rate := range burns {
		seedSeries(h, accounts.Account{ID: id, Provider: accounts.ProviderClaude}, now, 49*time.Hour, 0,
			func(ago time.Duration, _ time.Time) []accounts.UsageWindow {
				return claudeWeek(100*line(0.10, rate, 49*time.Hour)(ago), now.Add(3*burnDay))
			})
	}
	return h
}

// wallDecision sends a turn on held that meets the week's wall, and returns
// the decision made there.
func (d *autoResetClaude) wallDecision(session string) AutoResetDecision {
	d.t.Helper()
	d.clearMarks("held")
	d.pinSession(session, "held")
	d.turn(session, opusModel, "")
	decision, _ := d.decision("held")
	if decision.Moment != "wall" {
		d.t.Fatalf("calibration: no decision at the wall: %+v", decision)
	}
	return decision
}

func weekNeedOf(t *testing.T, server Server) MeterNeed {
	t.Helper()
	need := poolMeter(t, burnReport(t, server), string(accounts.ProviderClaude), usageMeterWeek).Need
	if need == nil {
		t.Fatal("burn.json publishes no need on the Claude week")
	}
	return *need
}

// 3. One answer per daemon. Held is read at 95% of a week rolling in 60
// hours, with a week reset, and spare's week rises at 1.02 and then at 0.95.
// burn.json and the decision at held's wall say yes at 1.02, and still yes at
// 0.95, where a daemon that has just started says no in both. A yes that burn.json
// alone read at 1.02, or a background pass alone, is the one the decision reads at
// 0.95: on a machine whose page nobody asks for, only the passes read the pool.
func TestBurnJSONTheDecisionAndThePassReadOneNeed(t *testing.T) {
	setAutoResetWorthForTest(t, true)
	ends := time.Now().Add(17 * burnDay)
	daemon := func(rate float64) *autoResetClaude {
		return worthClaude(t, AutoResetShadow, map[string]float64{"spare": rate}, heldAtTheWall(ends, false, 0))
	}
	d := daemon(1.02)
	wantNeed(t, "burn.json at 1.02", weekNeedOf(t, d.server), ResetNeedYes, false, "the 24-hour pressure is 1.02")
	if decision := d.wallDecision("first"); decision.Verdict != AutoResetWouldClaim || decision.Rule == nil || decision.Rule.Need != ResetNeedYes {
		t.Fatalf("the decision at 1.02: %+v", decision)
	}
	d.server.AccountRef.SetUsageHistory(claudeWeekHistory(t, map[string]float64{"spare": 0.95}))
	const stillYes = "still yes: the 24-hour pressure is 0.95, and it turns no under 0.9"
	decision := d.wallDecision("second")
	if decision.Verdict != AutoResetWouldClaim || decision.Rule == nil || decision.Rule.Need != ResetNeedYes || !strings.Contains(decision.Reason, stillYes) {
		t.Fatalf("the decision at 0.95: %+v", decision)
	}
	wantNeed(t, "burn.json at 0.95", weekNeedOf(t, d.server), ResetNeedYes, true, stillYes)

	fresh := daemon(0.95)
	wantNeed(t, "calibration: burn.json of a new daemon at 0.95", weekNeedOf(t, fresh.server), ResetNeedNo, false, "the 24-hour pressure is 0.95, under 1.0")
	if decision := fresh.wallDecision("first"); decision.Verdict != AutoResetHeldBack {
		t.Fatalf("calibration: the decision of a new daemon at 0.95: %+v", decision)
	}

	for reader, reads := range map[string]func(*autoResetClaude){
		"burn.json":         func(d *autoResetClaude) { weekNeedOf(t, d.server) },
		"a background pass": func(d *autoResetClaude) { d.pass() },
	} {
		shared := daemon(1.02)
		reads(shared)
		shared.server.AccountRef.SetUsageHistory(claudeWeekHistory(t, map[string]float64{"spare": 0.95}))
		if decision := shared.wallDecision("first"); decision.Verdict != AutoResetWouldClaim || !strings.Contains(decision.Reason, stillYes) {
			t.Fatalf("the decision after %s alone read the yes: %+v", reader, decision)
		}
	}
}

// 3, under -race. burn.json is read while passes choose and a turn meets the
// wall, all reading need through the one memory; the race detector finds
// nothing, and burn.json then still says yes.
func TestNeedIsReadWhilePassesHoldIt(t *testing.T) {
	setAutoResetWorthForTest(t, true)
	d := worthClaude(t, AutoResetShadow, map[string]float64{"spare": 1.02}, heldAtTheWall(time.Now().Add(17*burnDay), false, 0))
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 10 {
				rec := httptest.NewRecorder()
				d.server.handleUsageBurn(rec, loopbackRequest(http.MethodGet, UsageBurnPath, ""))
			}
		}()
		go func() {
			defer wg.Done()
			for range 10 {
				d.server.autoResetPass(context.Background())
			}
		}()
	}
	d.wallDecision("during")
	wg.Wait()
	wantNeed(t, "after the readers", weekNeedOf(t, d.server), ResetNeedYes, false, "the 24-hour pressure is 1.02")
}

func minutes(n int) time.Duration { return time.Duration(n) * time.Minute }

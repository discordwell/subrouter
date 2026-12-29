package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

func wantNeed(t *testing.T, what string, got MeterNeed, answer ResetNeed, held bool, words ...string) {
	t.Helper()
	if got.Answer != answer || got.Held != held {
		t.Fatalf("%s: need %s (held %v), want %s (held %v): %s", what, got.Answer, got.Held, answer, held, got.Why)
	}
	for _, w := range words {
		if !strings.Contains(got.Why, w) {
			t.Fatalf("%s: %q does not say %q", what, got.Why, w)
		}
	}
}

func weekNeedOf(t *testing.T, server Server) MeterNeed {
	t.Helper()
	need := poolMeter(t, burnReport(t, server), string(accounts.ProviderClaude), usageMeterWeek).Need
	if need == nil {
		t.Fatal("burn.json publishes no need on the Claude week")
	}
	return *need
}

// Within a minute three daemons read the pressure on one pool as 0.98, 1.02 and 1.04 (2026-11-23),
// and at 1.0 a pool uses its resets. So a yes holds for a while when the pressure falls a little, and
// there is one answer on a machine: the page that somebody reads, the passes of a machine at which
// nobody looks, and the decision about a chat at its limit all go by it. A new daemon knows of no yes.
func TestAYesHoldsForAllWhoGoByIt(t *testing.T) {
	setAutoResetWorthForTest(t, true)
	pace := func(d *autoResetClaude, rate float64) {
		now := time.Now().Add(-100 * time.Hour).Truncate(time.Second)
		h := burnHistory(t, now)
		seedSeries(h, accounts.Account{ID: "spare", Provider: accounts.ProviderClaude}, now, 49*time.Hour, 0, func(ago time.Duration, _ time.Time) []accounts.UsageWindow {
			return claudeWeek(100*line(0.10, rate, 49*time.Hour)(ago), now.Add(3*burnDay))
		})
		d.server.AccountRef.SetUsageHistory(h)
	}
	for who, reads := range map[string]func(*autoResetClaude){
		"nobody": nil, "the page": func(d *autoResetClaude) { weekNeedOf(t, d.server) }, "a pass": func(d *autoResetClaude) { d.pass() },
	} {
		d := worthClaude(t, AutoResetShadow, map[string]float64{"spare": 1.02}, heldAtTheWall(time.Now().Add(17*burnDay), false, 0))
		want := map[bool]ResetNeed{false: ResetNeedNo, true: ResetNeedYes}[reads != nil]
		if reads != nil {
			reads(d)
		}
		pace(d, 0.95)
		d.pinSession("chat", "held")
		d.turn("chat", opusModel, "")
		if decision, _ := d.decision("held"); decision.Rule == nil || decision.Rule.Need != want {
			t.Errorf("%s read the pool at 1.02. At 0.95 the decision about a chat goes by %+v, want %s", who, decision.Rule, want)
		}
		if got := weekNeedOf(t, d.server); got.Answer != want {
			t.Errorf("%s read the pool at 1.02. At 0.95 the page says %s, want %s: %s", who, got.Answer, want, got.Why)
		}
		for _, rate := range []float64{0.85, 0.95} { // once it is over it does not come back by itself
			if pace(d, rate); weekNeedOf(t, d.server).Answer != ResetNeedNo {
				t.Errorf("%s read the pool at 1.02, and at %v the page still says yes", who, rate)
			}
		}
	}
}

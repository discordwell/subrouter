package selectacct

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/account"
)

// A reading says when its five-hour window fills up again. From then on the
// window is empty, also when nobody has read the account since: a quiet daemon
// refused every new chat until its next sweep, with a reason already past.
func TestAFiveHourWindowThatHasRolledIsEmpty(t *testing.T) {
	const roll, week = 45 * time.Second, 79 * time.Hour
	for name, tc := range map[string]struct {
		short, long float64 // percent used
		marked      bool    // a 429 has marked the account too
		usable      bool    // after the roll
	}{
		"spent":                   {short: 100, long: 40, usable: true},
		"spent and refused":       {short: 100, long: 40, marked: true, usable: true},
		"under the floor":         {short: 97, long: 40, usable: true},
		"with its week spent too": {short: 100, long: 100, usable: false},
	} {
		for _, provider := range []account.Provider{account.ProviderClaude, account.ProviderCodex} {
			t.Run(name+" on "+string(provider), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					now := time.Now()
					score := ScoreFromLimitWindowsAt("a", 0, []LimitWindow{
						{Name: "five", UsedPercent: tc.short, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: int64(roll.Seconds()), ResetAt: now.Add(roll)},
						{Name: "week", UsedPercent: tc.long, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: int64(week.Seconds()), ResetAt: now.Add(week)},
					}, now)
					score.Provider, score.Fresh = provider, true
					ref := NewSchedulerRef(NewScheduler(nil))
					if tc.marked {
						ref.MarkExhaustedUntil(provider, "a", "", now.Add(roll))
					}
					ref.Set(NewScheduler([]Score{score}))
					usable := func() bool {
						return ref.Get().ForModel("claude-opus-5-6").UsableForNewSession(provider, "a")
					}
					if usable() {
						t.Fatal("usable before the roll")
					}
					time.Sleep(roll + time.Second)
					if got := usable(); got != tc.usable {
						t.Fatalf("usable after the roll: %v, want %v (%+v)", got, tc.usable, ref.Get().ScoreFor(provider, "a"))
					}
					if want := 1 - tc.long/100; tc.usable && ref.Get().ScoreFor(provider, "a").Headroom != want {
						t.Fatalf("headroom after the roll = %v, want the week's %v", ref.Get().ScoreFor(provider, "a").Headroom, want)
					}
				})
			})
		}
	}
}

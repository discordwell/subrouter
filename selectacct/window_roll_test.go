package selectacct

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/account"
)

// A reading says when its five-hour window fills up again. From then on the
// window is empty, also when nobody has read the account since: a quiet daemon
// refused every new chat until its next sweep, with a reason already past
// (2026-12-22).
func TestAFiveHourWindowThatHasRolledIsEmpty(t *testing.T) {
	const roll, week = 45 * time.Second, 79 * time.Hour
	for name, tc := range map[string]struct {
		short, long float64 // percent used
		marked      bool    // a 429 has marked the account too
	}{
		"spent":                   {short: 100, long: 40},
		"spent and refused":       {short: 100, long: 40, marked: true},
		"under the floor":         {short: 97, long: 40},
		"with its week spent too": {short: 100, long: 100},
	} {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now()
			score := ScoreFromLimitWindowsAt("a", 0, []LimitWindow{
				{Name: "five", UsedPercent: tc.short, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: int64(roll.Seconds()), ResetAt: now.Add(roll)},
				{Name: "week", UsedPercent: tc.long, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: int64(week.Seconds()), ResetAt: now.Add(week)},
			}, now)
			score.Provider, score.Fresh = account.ProviderClaude, true
			ref := NewSchedulerRef(NewScheduler(nil))
			if tc.marked {
				ref.MarkExhaustedUntil(account.ProviderClaude, "a", "", now.Add(roll))
			}
			ref.Set(NewScheduler([]Score{score}))
			usable := func() bool {
				return ref.Get().ForModel("claude-opus-5-6").UsableForNewSession(account.ProviderClaude, "a")
			}
			if usable() {
				t.Errorf("%s: usable before the roll", name)
			}
			time.Sleep(roll + time.Second)
			if after := ref.Get().ScoreFor(account.ProviderClaude, "a"); usable() != (tc.long < 100) || after.Headroom != 1-tc.long/100 {
				t.Errorf("%s: after the roll usable %v, %+v", name, usable(), after)
			}
		})
	}
}

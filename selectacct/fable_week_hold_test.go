package selectacct

import (
	"math"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// fableMeterWindows is a Claude account's reading as the proxy scores it: the
// 5h window, the general week rolling in roll seconds, and the Fable meter
// with its own reset, with the two account-wide windows copied into the Fable
// feature. fableUsed 0 with fableReset 0 is the unused placeholder the proxy
// appends when Anthropic reports no Fable bucket.
func fableMeterWindows(generalUsed, fableUsed float64, roll, fableReset int64) []LimitWindow {
	const (
		fiveHour = int64(5 * 3600)
		sevenDay = int64(7 * 24 * 3600)
	)
	base := []LimitWindow{
		{Name: "5h", UsedPercent: 10, LimitWindowSeconds: fiveHour, ResetAfterSeconds: 2 * 3600},
		{Name: "7d", UsedPercent: generalUsed, LimitWindowSeconds: sevenDay, ResetAfterSeconds: roll},
	}
	windows := append([]LimitWindow(nil), base...)
	windows = append(windows, LimitWindow{Name: "oauth-apps-weekly", UsedPercent: fableUsed, LimitWindowSeconds: sevenDay,
		ResetAfterSeconds: fableReset, Feature: "claude-fable"})
	for _, b := range base {
		b.Feature = "claude-fable"
		windows = append(windows, b)
	}
	return windows
}

// The owner, 2026-11-29 (PATCHES §118): an account holds back half its week for an
// untouched Fable meter and less for one in use, over what its owner keeps, except
// in its last day and where a reset behind the week gives the Fable back. A meter
// that nobody has read holds nothing. The rule is parked (fable_week_hold.go).
func TestTheShareOfAWeekThatFableNeeds(t *testing.T) {
	now := time.Now()
	const roll = int64(100 * 3600)
	elapsed := fableMeterWindows(60, 20, roll, roll)
	for i := range elapsed {
		if elapsed[i].Name == "oauth-apps-weekly" {
			elapsed[i].ResetAt = now.Add(-time.Minute)
		}
	}
	for _, c := range []struct {
		name    string
		windows []LimitWindow
		change  func(*Score)
		share   float64
		held    bool
		factor  float64
	}{
		{name: "no Fable window", windows: fableMeterWindows(60, 0, roll, roll)[:2], factor: 1},
		{name: "the unused placeholder", windows: fableMeterWindows(60, 0, roll, 0), factor: 1},
		{name: "a reading from before the roll", windows: elapsed, factor: 1},
		{name: "a spent meter", windows: fableMeterWindows(60, 100, roll, roll), factor: 2},
		{name: "an untouched meter, 40% of the week left", windows: fableMeterWindows(60, 0, roll, roll), share: 0.5, held: true, factor: 1},
		{name: "an untouched meter, 55% left", windows: fableMeterWindows(45, 0, roll, roll), share: 0.5, factor: 1},
		{name: "the same, and its owner keeps a tenth", windows: fableMeterWindows(45, 0, roll, roll),
			change: func(s *Score) { s.Reserve = 0.1 }, share: 0.5, held: true, factor: 1},
		{name: "a meter 60% used", windows: fableMeterWindows(60, 60, roll, roll), share: 0.2, factor: 1.6},
		{name: "the last day", windows: fableMeterWindows(70, 20, 20*3600, 20*3600), share: 0.4, factor: 1.2},
		{name: "a reset is used next", windows: fableMeterWindows(70, 20, roll, roll),
			change: func(s *Score) { s.Budget = &budget.Account{ResetNext: true} }, share: 0.4, factor: 1.2},
		{name: "requests on their way count for nothing", windows: fableMeterWindows(45, 0, roll, roll),
			change: func(s *Score) { *s = ApplyLiveDebit(*s, 10) }, share: 0.5, factor: 1},
		{name: "a peer's account is its holder's answer", windows: fableMeterWindows(0, 0, roll, roll),
			change: func(s *Score) { s.Remote, s.PeerVerdict = true, &NewSessionVerdict{Eligible: true, FableHeld: true} }, share: 0.5, held: true, factor: 1},
	} {
		score := ScoreFromLimitWindowsAt("a", 0, c.windows, now)
		score.Provider = account.ProviderClaude
		if c.change != nil {
			c.change(&score)
		}
		if math.Abs(score.FableWeekHold-c.share) > 1e-9 || score.FableHeld(now) != c.held || math.Abs(score.FableSpentFactor()-c.factor) > 1e-9 {
			t.Errorf("%s: share %v, held %v, factor %v; want %v, %v, %v", c.name, score.FableWeekHold, score.FableHeld(now), score.FableSpentFactor(), c.share, c.held, c.factor)
		}
	}
}

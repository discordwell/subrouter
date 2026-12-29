package proxy

import (
	"cmp"
	"encoding/json"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
)

func figure(v float64) *float64 { return &v }

func measured(v float64) Pressure { return Pressure{state: pressureMeasured, value: v} }

// The owner, 2026-11-22: "only reset if we are over burn rate, or the second derivative is taking it well over 1.0 to 1.1".
// That, and a pool that sat at its limit for six hours, rest on this table alone: every other test of a claim takes the
// pool's need from it. Where nobody has watched for a day yet, the last six hours decide, and then the last one.
func TestNeedFollowsThePressureAndItsTrend(t *testing.T) {
	spent, unread := Pressure{state: pressureAllAtLimit}, Pressure{}
	for name, c := range map[string]struct {
		day, six, hour Pressure
		trend          *float64
		want           ResetNeed
	}{
		"as fast as the week lasts":             {measured(1), measured(0.5), measured(0.5), figure(0), ResetNeedYes},
		"a little slower":                       {measured(0.99), measured(0.99), measured(0.99), figure(0), ResetNeedNo},
		"slower, and rising fast":               {measured(0.8), measured(0.9), measured(1.2), figure(0.25), ResetNeedYes},
		"slower, and rising":                    {measured(0.8), measured(0.9), measured(1.2), figure(0.1), ResetNeedNo},
		"slower, and nobody knows whether":      {measured(0.8), measured(0.9), measured(1.2), nil, ResetNeedNo},
		"all are spent":                         {spent, spent, spent, nil, ResetNeedYes},
		"all are spent since six hours":         {measured(0.8), spent, spent, nil, ResetNeedYes},
		"six hours are known, and are fast":     {unread, measured(1), measured(0.2), nil, ResetNeedYes},
		"six hours are known, and are not":      {unread, measured(0.95), measured(3), figure(0.5), ResetNeedNo},
		"the last hour is known, and is fast":   {unread, unread, measured(1.3), nil, ResetNeedYes},
		"the last hour is known, and it is not": {unread, unread, measured(0.4), nil, ResetNeedNo},
		"nothing is known":                      {unread, unread, unread, nil, ResetNeedUnknown},
	} {
		if need := needOf(map[string]Pressure{"24h": c.day, "6h": c.six, "1h": c.hour}, c.trend); need.Answer != c.want {
			t.Errorf("%s: %s, want %s: %s", name, need.Answer, c.want, need.Why)
		}
	}
}

// What a claim gives back is what can still be spent of it before the week rolls: by the pace of the account, or of its pool if
// that is faster, since its chats go there. One that starts the seven days anew is worth the time until the roll.
func TestWhatAClaimGivesBack(t *testing.T) {
	keeps, anew := accounts.ClockRestartMeasuredNo, accounts.ClockRestartAssumedYes
	spent := Pressure{state: pressureAllAtLimit}
	for name, c := range map[string]struct {
		clock          accounts.ClockRestart
		burns, limited float64 // the account, of the last day
		pool           Pressure
		rolls          time.Duration
		want           float64
	}{
		"three weeks a week, and a sixth of one to go": {keeps, 3, 0, Pressure{}, 28 * time.Hour, 0.5},
		"no more than a week":                          {keeps, 3, 0, Pressure{}, 70 * time.Hour, 1},
		"it was at its limit half of the day":          {keeps, 1, 0.5, Pressure{}, 28 * time.Hour, 1. / 3},
		"the pool is faster":                           {keeps, 0.5, 0, measured(1.5), 28 * time.Hour, 0.25},
		"the pool is spent":                            {keeps, 0.5, 0, spent, 28 * time.Hour, 1},
		"nobody knows how fast":                        {keeps, -1, 0, Pressure{}, 28 * time.Hour, 1. / 6},
		"the seven days start anew":                    {anew, 3, 0, spent, 42 * time.Hour, 0.25},
	} {
		own := UsageMeterBurn{"24h": {Burn: figure(c.burns), Covered: 1, AtLimit: c.limited}}
		if c.burns < 0 {
			own = nil
		}
		rate := claimRateOf(own, c.pool)
		if got := claimValueOf(c.clock, c.rolls, rate); !got.known || math.Abs(got.value-c.want) > 0.001 {
			t.Errorf("%s: %.3f of a week, want %.3f: %s", name, got.value, c.want, got.why)
		}
	}
}

// The owner, 2026-11-22: from "about 24 hours before a reset expires" it goes at the next limit, whatever the pool needs. Earlier,
// if those who hold such resets, here and on the boxes, could not spend by then what they have left.
func TestFromWhenAResetGoesAtTheNextLimit(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ends := now.Add(20 * burnDay)
	before := func(rate float64, holders ...AccountUsageStatus) time.Duration {
		t.Helper()
		week := UsageMeterBurn{"24h": {Burn: figure(rate), Covered: 1}}
		if rate >= 100 { // spent
			week = UsageMeterBurn{"24h": {Burn: figure(0), Covered: 1, AtLimit: 1}}
		}
		for i := range holders {
			if holders[i].ID, holders[i].Provider = cmp.Or(holders[i].ID, strconv.Itoa(i)), accounts.ProviderClaude; rate >= 0 {
				holders[i].Burn = UsageBurn{usageMeterWeek: week, "fable": {"24h": {Burn: figure(4 * rate), Covered: 1}}}
			}
		}
		page, _ := json.Marshal(holders[1:])
		box := boxOf(config.Box{Address: "http://127.0.0.1:1"})
		box.shows(string(page), 0)
		window, ok := Server{PeerSet: boxes(box), AccountRef: &AccountRef{}}.resetPoolOf(holders[:1], now).window("claude", holders[0].Resets[0])
		if !ok {
			return 0
		}
		return ends.Sub(window.OpensAt)
	}
	holds := func(used float64, resets int) AccountUsageStatus {
		row := AccountUsageStatus{Resets: []accounts.HeldReset{{Kind: accounts.ResetKindClaudeWeek, Count: resets, ExpiresAt: ends.Format(time.RFC3339), Expiry: accounts.ResetExpiryRead}}}
		if used >= 0 {
			row.Windows = claudeWeek(used, now.Add(3*burnDay))
		}
		return row
	}
	const unread, spent = -1, 100
	half, same, fable := before(1, holds(50, 1)), holds(50, 1), holds(50, 1)
	fable.Resets[0].Kind = accounts.ResetKindClaudeFable
	same.ID = "0"
	both := holds(50, 1)
	both.Resets = append(both.Resets, accounts.HeldReset{Kind: accounts.ResetKindClaudeFable, Count: 1, ExpiresAt: ends.Format(time.RFC3339), Expiry: accounts.ResetExpiryRead})
	if want := time.Duration(resetWindowMargin * float64(oneWeek/2)); half != want {
		t.Errorf("half a week is left, and goes in half a week: %v before it ends, want %v", half, want)
	}
	for name, c := range map[string]struct{ got, more, less time.Duration }{
		"most is spent":            {before(1, holds(95, 1)), 24*time.Hour - 1, 24*time.Hour + 1},
		"the pool is spent":        {before(spent, holds(50, 1)), 24*time.Hour - 1, 24*time.Hour + 1},
		"nobody knows its pace":    {before(unread, holds(50, 1)), 24*time.Hour - 1, 24*time.Hour + 1},
		"the pool is faster":       {before(2, holds(50, 1)), 24 * time.Hour, half},
		"it holds two":             {before(1, holds(50, 2)), half, 20 * burnDay},
		"nobody has read its week": {before(1, holds(unread, 1)), half, 20 * burnDay},
		"a box holds one with more left, and spends as fast": {before(1, holds(50, 1), holds(10, 1)), half, 20 * burnDay},
		"it holds one for Fable too":                         {before(1, both), half - 1, half + 1},
		"one for Fable, which goes four times as fast":       {before(1, fable), 24 * time.Hour, half},
		"a box has the same account":                         {before(1, holds(50, 1), same), half - 1, half + 1},
		"nothing is spent":                                   {before(0, holds(50, 1)), 20*burnDay - 1, 20*burnDay + 1},
	} {
		if c.got <= c.more || c.got >= c.less {
			t.Errorf("%s: %v before it ends, want between %v and %v", name, c.got, c.more, c.less)
		}
	}
	for name, change := range map[string]func(*accounts.HeldReset){
		"has ended":    func(h *accounts.HeldReset) { h.ExpiresAt = now.Add(-time.Hour).Format(time.RFC3339) },
		"nobody knows": func(h *accounts.HeldReset) { h.Kind = accounts.ResetKindUnknown },
		"is used":      func(h *accounts.HeldReset) { h.Count = 0 },
	} {
		row := holds(50, 1)
		if change(&row.Resets[0]); before(1, row) != 0 {
			t.Errorf("a reset that %s has a time to use it", name)
		}
	}
}

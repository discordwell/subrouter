package proxy

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The owner's rulings on a limit that comes back by itself within a day. 2026-11-24: no reset is
// used on it, except one that ends before that, and one for Fable is used whatever is left of the
// week. 2026-12-21: one that is good for longer waits for the roll, unless less is lost before it.
// The stories what-uses-up-a-saved-reset and the-last-hour-of-a-saved-reset play them for a minute
// each night, and this table says them at each push.
func TestAResetWaitsForARollWithinADay(t *testing.T) {
	const h = time.Hour
	week := worthFixture{kind: autoResetKindWeek, left: 0.004, toRoll: 18 * h, expires: 17 * burnDay, pool: 1.2, own: 3}
	fable := worthFixture{kind: autoResetKindFable, toRoll: 72 * h, expires: 100 * burnDay, pool: 1.2, own: 1.2, week: 0.5}
	with := func(w worthFixture, change func(*worthFixture)) worthFixture { change(&w); return w }
	for name, c := range map[string]struct {
		worthFixture
		want AutoResetVerdict
	}{
		"18 hours before the roll":                        {week, AutoResetHeldBack},
		"a minute less than a day before it":              {with(week, func(w *worthFixture) { w.toRoll = 24*h - time.Minute }), AutoResetHeldBack},
		"a day before it":                                 {with(week, func(w *worthFixture) { w.toRoll = 24 * h }), AutoResetWouldClaim},
		"a Codex credit, 20 hours before it":              {with(week, func(w *worthFixture) { w.kind, w.toRoll = autoResetKindCodexCredit, 20*h }), AutoResetHeldBack},
		"it ends before the roll":                         {expiring(week, 15*h), AutoResetWouldClaim},
		"it ends 61 hours after the roll (2026-12-21)":    {windowOpen(expiring(with(week, func(w *worthFixture) { w.toRoll = 20*h + 30*time.Minute }), 82*h)), AutoResetHeldBack},
		"it ends 19 hours after it, and less is lost now": {with(expiring(week, 37*h), func(w *worthFixture) { w.next = true }), AutoResetWouldClaim},
		"for Fable, six hours before the roll":            {with(fable, func(w *worthFixture) { w.toRoll, w.own = 6*h, 7 }), AutoResetHeldBack},
		"for Fable, with half the week left":              {fable, AutoResetWouldClaim},
		"for Fable, with a fiftieth of the week left":     {with(fable, func(w *worthFixture) { w.week = 0.02 }), AutoResetWouldClaim},
		"for Fable, and nobody has read the week":         {with(fable, func(w *worthFixture) { w.weekUnread = true }), AutoResetWouldClaim},
	} {
		if got := decideAutoReset(c.facts(true)); got.Verdict != c.want {
			t.Errorf("%s: %s, want %s: %s", name, got.Verdict, c.want, got.Reason)
		}
	}
	unread := windowOpen(week).facts(true)
	if unread.worth.roll = (time.Time{}); decideAutoReset(unread).Verdict != AutoResetNoClaim {
		t.Error("a reset is used, and nobody knows when the week rolls")
	}
}

// A claim reads the account once more before it goes out, and that page may say that the week
// comes back within a day, where the one that it was decided on had two. Then nothing is sent, and
// a turn that waited goes on elsewhere.
func TestThePageBeforeAClaimDecidesAgain(t *testing.T) {
	setAutoResetWorthForTest(t, true)
	setAutoResetForTest(t, AutoResetReal, true)
	for name, claims := range map[string]func(t *testing.T, roll time.Duration) int{
		"Claude, on a reading": func(t *testing.T, roll time.Duration) int { return claudeClaimsWithARollIn(t, roll, false) },
		"Claude, by a turn":    func(t *testing.T, roll time.Duration) int { return claudeClaimsWithARollIn(t, roll, true) },
		"Codex": func(t *testing.T, roll time.Duration) int {
			f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 99.6, credits: []accounts.RateLimitResetCredit{autoResetTestCredit("credit", 20*burnDay)}}})
			now := time.Now().Add(-100 * time.Hour).Truncate(time.Second)
			h := burnHistory(t, now)
			seedSeries(h, accounts.Account{ID: heldCodex, Provider: accounts.ProviderCodex}, now, 49*time.Hour, 0, codexRising(line(0.10, 1.3, 49*time.Hour), fixedRoll(now.Add(3*burnDay))))
			f.server.AccountRef.SetUsageHistory(h)
			f.pinSession("warm", heldCodex)
			f.set(heldCodex, func(a *codexClaimAccount) { a.resetAfter = int64(roll.Seconds()) })
			f.server.autoResetReadings(t.Context())
			settle(t, f.server)
			consumes, _ := f.counts()
			return consumes
		},
	} {
		t.Run(name, func(t *testing.T) {
			if late, soon := claims(t, 48*time.Hour), claims(t, 23*time.Hour); late != 1 || soon != 0 {
				t.Errorf("%d resets used on a week that rolls in two days, and %d on one that rolls in 23 hours", late, soon)
			}
		})
	}
}

// claudeClaimsWithARollIn is how many resets go for an account whose week rolls in two days, as the
// daemon has read, and in roll, as the page says from then on.
func claudeClaimsWithARollIn(t *testing.T, roll time.Duration, turn bool) int {
	held := &claudeClaimProfile{week: 99.6, fable: 20, grants: []bool{false}, usableEarly: true, roll: 48 * time.Hour}
	if turn { // its reset cannot be used yet, so the claim has to read the page
		held.week, held.usableEarly = 95, false
	}
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": held, "spare": {week: 40, fable: 10, roll: 100 * time.Hour}})
	d := f.daemon(t, "")
	d.server.AccountRef.SetUsageHistory(claudeWeekBurns(t, map[string]float64{"spare": 1.2, "held": 3.0}))
	d.pinSession("conversation", "held")
	f.set("held", func(p *claudeClaimProfile) { p.roll = roll })
	if turn {
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		if answer := d.turn("conversation", opusModel); answer.status != 200 {
			t.Errorf("the turn got %d %.200s", answer.status, answer.body)
		}
	} else {
		d.server.autoResetReadings(t.Context())
		settle(t, d.server)
	}
	claims, _ := f.counts()
	return claims
}

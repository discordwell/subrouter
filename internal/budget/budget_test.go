package budget

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

const week = 7 * 24 * time.Hour

var now = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

func in(h float64) time.Time { return now.Add(time.Duration(h * float64(time.Hour))) }

// account has left of its week, which refills in hours.
func account(id string, left, hours float64) *Account {
	return &Account{ID: id, Meters: []Meter{{Size: 1, Left: left, Window: week, Refills: in(hours)}}}
}

func (a *Account) with(r Reset) *Account { a.Resets = append(a.Resets, r); return a }

func (a *Account) running(n int) *Account { a.Sessions = n; return a }

func place(t *testing.T, model string, pool ...*Account) Offer {
	t.Helper()
	c, ok := Place(pool, model, now)
	if !ok {
		t.Fatal("nothing could take the session")
	}
	return c
}

func TestASessionGoesWhereBudgetIsLostFirst(t *testing.T) {
	slow := account("slow", 0.9, 40)
	slow.Meters = append(slow.Meters, Meter{Size: 0.15, Left: 0.15, Window: 5 * time.Hour})
	for _, c := range []struct {
		name string
		pool []*Account
		want string
		why  string
	}{
		{"the week that refills first", []*Account{account("a", 1, 90), account("b", 0.4, 9)},
			"b", "loses 40% of a week in 9h, when its week rolls"},
		{"a reset that expires before any week refills", []*Account{account("a", 0.5, 60), account("b", 0.7, 90).with(Reset{Expires: in(30)})},
			"b", "loses 70% of a week in 30h, when its saved reset expires"},
		{"of two that lose it together, the one nearer its limit", []*Account{account("a", 0.8, 50), account("b", 0.3, 50)},
			"b", "loses 30% of a week in 50h, when its week rolls"},
		{"an account that takes 30h to spend, before one that refills sooner", []*Account{account("a", 0.9, 20), slow},
			"slow", "loses 90% of a week in 40h, when its week rolls"},
		{"a week that has not started, before all", []*Account{account("a", 0.9, 2), {ID: "b", Meters: []Meter{{Size: 1, Left: 1, Window: week}}}},
			"b", "its week has not started, and this session starts the clock"},
		{"not where the running sessions will use what is left", []*Account{account("a", 0.1, 9).running(2), account("b", 1, 90)},
			"b", "loses a full week in 90h, when its week rolls"},
		{"where they will, when the week refills before they can", []*Account{account("a", 0.1, 2).running(2), account("b", 1, 90)},
			"a", "loses 10% of a week in 2h, when its week rolls"},
		{"not a second one to start a week", []*Account{{ID: "a", Sessions: 1, Meters: []Meter{{Size: 1, Left: 1, Window: week}}}, account("b", 1, 90)},
			"b", "loses a full week in 90h, when its week rolls"},
		{"not past the owner's 64 sessions", []*Account{account("a", 1, 1).running(64), account("b", 1, 90)},
			"b", "loses a full week in 90h, when its week rolls"},
		{"where each session has most room, once every account is taken", []*Account{account("a", 0.1, 9).running(2), account("b", 0.3, 90).running(5)},
			"b", "its 5 sessions are expected to use the 30% of a week it has"},
	} {
		if got := place(t, "opus", c.pool...); got.ID != c.want || got.Why(now) != c.why || got.Claim {
			t.Errorf("%s: went to %s because it %s", c.name, got.ID, got.Why(now))
		}
	}
}

// The owner, 2026-10-15, of the accounts that hold a saved reset: "whether they're
// remote or on-laptop they're 2x the on-laptop".
func TestAnAccountWhoseResetExpiresCountsDoubleToAnAgentHere(t *testing.T) {
	for expires, holderFirst := range map[float64]bool{110: true, 130: false} {
		holder, other := account("holder", 0.5, 150).with(Reset{Expires: in(expires)}).Offer("opus", now), account("other", 0.5, 60).Offer("opus", now)
		if Compare(holder.SeenHere(), other.SeenHere(), now) < 0 != holderFirst || Compare(holder, other, now) < 0 {
			t.Errorf("a reset that expires in %.0fh, against a week that rolls in 60h: it goes first for an agent here %v, want %v", expires, !holderFirst, holderFirst)
		}
	}
}

// Measured on 2026-12-22: an account 10.7 hours from its roll with 86% of its
// week left, whose sessions spent 0.004 of a week an hour each. It was allowed
// 14 sessions, and fewer as the week emptied, and needs 20 all the way.
func TestAnAccountTakesTheSessionsThatFinishItsWeek(t *testing.T) {
	for _, burn := range []float64{0.004, 0.015, 0.03} {
		a := account("a", 0.86, 10.7)
		a.Burn = burn
		for hours := 10.7; hours > 0.1; hours -= 0.1 {
			a.Meters[0].Refills = in(hours)
			sessions := a.Most("opus", now)
			if enough := a.Meters[0].Left / (hours * burn); float64(sessions) < min(enough, float64(config.InForce().MostChats())) {
				t.Fatalf("at %.3f of a week an hour each, with %.0f%% left and %.1fh to go, it takes %d sessions and needs %.1f",
					burn, 100*a.Meters[0].Left, hours, sessions, enough)
			}
			a.Meters[0].Left = max(0, a.Meters[0].Left-0.1*burn*float64(sessions))
		}
		if a.Meters[0].Left > 0.01 {
			t.Errorf("at %.3f of a week an hour each, the week rolled with %.0f%% left", burn, 100*a.Meters[0].Left)
		}
	}
}

// The owner, 2026-12-28, with three accounts that ended within 15 hours: "there are multiple
// accounts in the burn down and in that scenario I think it makes sense also to be more
// aggressive about prioritizing those accounts".
func TestChatsAreSharedOutOverAccountsThatEndTogether(t *testing.T) {
	const chats = 40
	ends := []*Account{account("a", 0.93, 9), account("b", 0.79, 9.3), account("c", 0.23, 11)}
	pool, left := append(ends, account("later", 1, 30)), 0.0
	for _, a := range pool {
		a.Burn, a.Hours = 0.0055, 1.7 // as measured that evening
	}
	for _, a := range ends {
		left += a.week().Left
	}
	for range chats {
		to := place(t, "opus", pool...).ID
		pool[slices.IndexFunc(pool, func(a *Account) bool { return a.ID == to })].Sessions++
	}
	for _, a := range ends {
		if of := chats * a.week().Left / left; math.Abs(float64(a.Sessions)-of) > 1 {
			t.Errorf("%s, with %.0f%% left, got %d of %d chats, and its share is %.1f", a.ID, 100*a.week().Left, a.Sessions, chats, of)
		}
	}
	if later := pool[3]; later.Sessions > 0 {
		t.Errorf("%d chats went where the week ends a day later, while the others had room", later.Sessions)
	}
	// Used up, an account with a reset goes on, so those are spent one after the other.
	holder := func(id string, hours float64) *Account { return account(id, 0.9, 100).with(Reset{Expires: in(hours)}) }
	if got := place(t, "opus", holder("first", 9).running(5), holder("second", 10)); got.ID != "first" {
		t.Errorf("a chat went to the %s of two accounts whose resets end in 9 and 10 hours", got.ID)
	}
}

// Whoever asks the boxes sorts their offers in one order. A cycle would have two machines
// send chats back and forth.
func TestOffersHaveOneOrder(t *testing.T) {
	var offers []Offer
	for _, hours := range []float64{-1, 0.2, 3, 11.9, 12, 12.1, 13, 23.9, 24.1, 30, 45} {
		for _, a := range []*Account{account("a", 0.9, hours), account("b", 0.3, hours).running(3), account("c", 0.5, hours+9).with(Reset{Expires: in(hours)}), account("d", 0.9, hours).running(9)} {
			goesLast := a.Offer("opus", now)
			goesLast.Last = true
			offers = append(offers, a.Offer("opus", now), a.Offer("opus", now).SeenHere(), goesLast)
		}
	}
	for standing := Open; standing <= Spent; standing++ {
		offers = append(offers, Offer{Standing: standing, Room: 0.4}, Offer{Standing: standing, Room: 0.4, Last: true}, Offer{Standing: standing, Room: 0.4, Wished: true})
	}
	for _, x := range offers {
		for _, y := range offers {
			if Compare(x, y, now) != -Compare(y, x, now) {
				t.Fatalf("%+v and %+v: each goes before the other", x, y)
			}
			for _, z := range offers {
				if Compare(x, y, now) <= 0 && Compare(y, z, now) <= 0 && Compare(x, z, now) > 0 {
					t.Fatalf("%+v goes before %+v, that before %+v, and that before the first", x, y, z)
				}
			}
		}
	}
}

func TestHowManySessionsAnAccountTakes(t *testing.T) {
	const any = 1000
	usual := account("a", 1, 120).Most("opus", now)
	windowed := account("a", 0.9, 5)
	windowed.Meters = append(windowed.Meters, Meter{Size: 0.22, Left: 0.05, Window: 5 * time.Hour, Refills: in(2)})
	utmost := config.InForce().MostChats()
	first := account("a", 0.08, 48).running(usual - 1)
	first.First = true
	for name, c := range map[string]struct {
		a           *Account
		least, most int
	}{
		"the usual number with days to go":                    {account("a", 0.8, 90), usual, usual},
		"more as its roll comes near":                         {account("a", 0.9, 5), usual + 1, utmost},
		"more as its reset's expiry comes near":               {account("a", 0.9, 90).with(Reset{Expires: in(5)}), usual + 1, utmost},
		"never more than the most":                            {account("a", 0.9, 0.5), utmost, utmost},
		"fewer where they would empty it long before it ends": {account("a", 0.1, 20), 1, usual - 1},
		"no more than the provider was found to serve":        {&Account{Cap: 11, Meters: account("a", 0.9, 5).Meters}, 11, 11},
		"no more than its five-hour window holds":             {windowed, 1, usual - 1},
		"more on a larger plan":                               {&Account{Meters: []Meter{{Size: 15, Left: 15, Window: week}}}, usual + 1, any},
		"fewer on a smaller one":                              {&Account{Meters: []Meter{{Size: 0.25, Left: 0.25, Window: week}}}, 1, usual - 1},
		"the most when it is put first":                       {first, utmost, utmost},
	} {
		c.a.Burn = 0.005
		if got := c.a.Most("opus", now); got < c.least || got > c.most {
			t.Errorf("%s: %d sessions, want %d to %d", name, got, c.least, c.most)
		}
	}
}

// The owner, 2026-12-23, of the laptop's account on its last day, with 87% left and
// 13.5 hours to go: it took 17 chats, "just enough", spent 4% an hour where 6.4% was
// needed, and sent others away. "Can I put on more load so I need less later?" What
// goes on for long gets the number that it always got.
func TestAnAccountOnItsLastDayTakesWhatEndsByItself(t *testing.T) {
	takes := func(left, toGo, hours float64) int {
		a := account("a", left, toGo)
		a.Burn, a.Hours = 0.0075, hours
		return a.Most("opus", now)
	}
	for _, c := range []struct{ left, toGo float64 }{{0.87, 13.5}, {0.4, 6}, {0.1, 6}} {
		always, long, short := takes(c.left, c.toGo, 0), takes(c.left, c.toGo, 12), takes(c.left, c.toGo, 2)
		if long != always || short <= always {
			t.Errorf("%.0f%% left and %vh to go: it takes %d, %d of what goes on for long and %d of what soon ends", 100*c.left, c.toGo, always, long, short)
		}
	}
	if always, short := takes(0.87, 30, 0), takes(0.87, 30, 2); short != always {
		t.Errorf("the day before it takes %d, and %d of what soon ends", always, short)
	}
}

func TestAMeterForOneModelBindsThatModelAlone(t *testing.T) {
	a, b := account("a", 1, 9), account("b", 1, 90)
	a.Meters = append(a.Meters, Meter{Model: "fable", Size: 0.5, Window: week, Refills: in(9)})
	if got := place(t, "fable", a, b).ID; got != "b" {
		t.Errorf("a Fable session went to %s, whose Fable meter is empty", got)
	}
	if got := place(t, "opus", a, b).ID; got != "a" {
		t.Errorf("an Opus session went to %s, though the other loses its week sooner", got)
	}
	b.Resets = []Reset{{Expires: in(5), Model: "fable"}}
	if got := place(t, "opus", a, b).ID; got != "a" {
		t.Errorf("a Fable reset about to expire drew an Opus session to %s, and it gives Opus nothing back", got)
	}
}

func TestAnOwnersReserveIsNotRoom(t *testing.T) {
	a := account("a", 0.05, 90)
	a.Kept = 0.05
	if _, ok := Place([]*Account{a.with(Reset{Expires: in(50)})}, "opus", now); ok {
		t.Error("a session was placed on what the owner keeps back")
	}
}

// The owner, 2026-12-23, of an account with 6% left, 18 hours before its week
// refilled, whose reset was good for 19 hours after that: "do I spend it before
// the roll or after?" It took one session, and nobody asked before it was empty.
func TestAResetGoesToTheSideOfTheRefillThatLosesLess(t *testing.T) {
	holder := func(left, refills, after float64) *Account {
		return account("a", left, refills).with(Reset{Expires: in(refills + after)})
	}
	usual := account("a", 1, 120).Most("opus", now)
	months := holder(0.5, 6, 2000)
	months.Meters = append(months.Meters, Meter{Model: "fable", Size: 0.5, Window: week, Refills: in(6)})
	months.Resets[0].Model = "fable"
	codex := func(refills, after float64) *Account {
		return account("a", 0, refills).with(Reset{Expires: in(refills + after), Restarts: true})
	}
	for _, c := range []struct {
		name         string
		a            *Account
		agents       float64
		many, claims bool // sessions while it has something left, and its reset once it is empty
	}{
		{"the account of 2026-12-23", holder(0.06, 18, 19), 4, true, true},
		{"the same when nobody runs", holder(0.06, 18, 19), 0, false, false},
		{"the claim of 2026-12-21, with days after the refill and few agents", holder(0, 20.5, 61.5), 4, false, false},
		{"the same with many", holder(0, 20.5, 61.5), 12, false, true},
		{"on Codex, whose reset starts a new week, soon before the refill", codex(7, 16), 0.2, false, false},
		{"the same long before it", codex(16, 16), 0.2, false, true},
		{"it expires before the refill, and nobody runs", holder(0.1, 60, -23), 0, true, true},
		{"the same with days to go before that", holder(0.1, 100, -23), 4, false, true},
		{"the claim of 2026-11-24, a Fable reset good for months", months, 40, true, false},
		{"a week reset good for months, in the last day", holder(0, 20, 2000), 40, false, false},
		{"the same days before", holder(0, 48, 2000), 40, false, true},
	} {
		c.a.Burn = 0.0075
		Choose([]*Account{c.a}, c.agents, now)
		if got := c.a.Most("opus", now); (got >= usual) != c.many {
			t.Errorf("%s: it takes %d sessions", c.name, got)
		}
		c.a.Meters[0].Left, c.a.Sessions = 0, 1
		Choose([]*Account{c.a}, c.agents, now)
		if why, got := Claim([]*Account{c.a}, c.a, []string{"opus"}, now); got != c.claims {
			t.Errorf("%s: claimed %v (%s)", c.name, got, why)
		}
	}
}

// Nobody counts the agents that run Fable, so its reset is no part of the choice.
func TestAFableResetWaitsForTheRefill(t *testing.T) {
	a := account("a", 0.5, 18).with(Reset{Expires: in(37), Model: "fable"})
	a.Meters = append(a.Meters, Meter{Model: "fable", Size: 0.5, Window: week, Refills: in(18)})
	Choose([]*Account{a}, 12, now)
	if why, due := Claim([]*Account{a}, a, []string{"fable"}, now); due {
		t.Errorf("18 hours before the refill it was claimed: %s", why)
	}
}

// The owner, 2026-12-23: "since there are so many accounts, maybe it decides which
// accounts to burn down and then aggressively reset".
func TestFewSessionsEmptyOneAccountAfterTheOther(t *testing.T) {
	const agents, burn = 12, 0.0075
	var pool []*Account
	for _, id := range []string{"a", "b", "c"} {
		a := account(id, 0.1, 18).with(Reset{Expires: in(37)})
		a.Burn = burn
		pool = append(pool, a)
	}
	pool = append(pool, account("full", 1, 120))
	pool[3].Burn = burn
	Choose(pool, agents, now)
	for range agents {
		best, _ := Place(pool, "opus", now)
		for _, a := range pool {
			if a.ID == best.ID {
				a.Sessions++
			}
		}
	}
	if pool[0].Sessions < 10 {
		t.Errorf("of 12 sessions %d are on the first of three accounts that hold a reset, %d and %d on the others, and %d on one with days to go",
			pool[0].Sessions, pool[1].Sessions, pool[2].Sessions, pool[3].Sessions)
	}
	// Another refills sooner, and has more to burn down before its reset: the one
	// nearest its end still goes first.
	pool[1].Meters[0].Left, pool[1].Meters[0].Refills = 0.3, in(17)
	if Choose(pool, agents, now); !pool[0].ResetNext || pool[1].ResetNext {
		t.Errorf("the account with 10%% left uses its reset next: %v, and the one with 30%%: %v", pool[0].ResetNext, pool[1].ResetNext)
	}
	pool[1].Meters[0].Refills = in(18)
	// The first has used its reset. The 12 can't spend a second fresh week in time.
	pool[0].Meters[0].Left, pool[0].Resets = 1, nil
	pool[1].Meters[0].Left, pool[1].Sessions = 0, 1
	Choose(pool, agents, now)
	if why, due := Claim(pool, pool[1], []string{"opus"}, now); due {
		t.Errorf("a second reset was used beside a week that nobody had begun: %s", why)
	}
}

func TestWhenAResetIsClaimed(t *testing.T) {
	keeps := func(hours float64) Reset { return Reset{Expires: in(hours)} }
	restarts := func(hours float64) Reset { return Reset{Expires: in(hours), Restarts: true} }
	for _, c := range []struct {
		name string
		a    *Account
		want bool
	}{
		{"at the limit, so that the sessions stay", account("a", 0, 60).with(keeps(80)).running(1), true},
		{"not at 2% left", account("a", 0.02, 60).with(keeps(50)).running(1), false},
		{"not hours before the free refill, with days left after it", account("a", 0, 10).with(keeps(80)).running(1), false},
		{"but there if the refill leaves less time than there is now", account("a", 0, 10).with(keeps(12)).running(1), true},
		{"not a reset that skips only 10h, with days left after them", account("a", 0, 10).with(restarts(80)).running(1), false},
		{"but one that skips four days", account("a", 0, 100).with(restarts(110)).running(1), true},

		{"once its sessions have left", account("a", 0, 90).with(keeps(80)), true},

		{"whatever is left, in the last hour", account("a", 0.6, 60).with(keeps(1)), true},
		{"not before", account("a", 0.6, 60).with(keeps(1.1)), false},
		{"not on a full account", account("a", 1, 60).with(keeps(0.5)), false},
		{"not when the week refills first", account("a", 0.1, 0.4).with(keeps(0.5)), false},
		{"not when it wipes more than the wait it skips", account("a", 0.6, 16).with(restarts(0.5)), false},
		{"but when it wipes less", account("a", 0.05, 16).with(restarts(0.5)), true},
	} {
		Choose([]*Account{c.a}, 1, now)
		if why, got := Claim([]*Account{c.a}, c.a, []string{"opus"}, now); got != c.want {
			t.Errorf("%s: claimed %v (%s)", c.name, got, why)
		}
	}
}

// The owner, 2026-12-22, of a Claude account with a five-hour window: it "limits
// how fast you can spend it down that changes the 12 hour rule to a 25 hour
// one".
func TestShortWindowsMakeAWeekTakeLonger(t *testing.T) {
	windowed := func(a *Account) *Account {
		a.Meters = append(a.Meters, Meter{Size: 0.22, Left: 0.22, Window: 5 * time.Hour})
		return a
	}
	// Half a day before the refill, with days after it, only a week that takes no longer is worth a claim.
	reset := Reset{Expires: in(72)}
	for a, want := range map[*Account]bool{account("a", 0, 12).with(reset): true, windowed(account("a", 0, 12)).with(reset): false} {
		a.Sessions = 1
		Choose([]*Account{a}, 20, now)
		if why, got := Claim([]*Account{a}, a, []string{"opus"}, now); got != want {
			t.Errorf("with %d limits: claimed %v (%s)", len(a.Meters), got, why)
		}
	}
	// To be empty when its reset expires in 60h it has to be started a day before that.
	rolled := windowed(account("rolled", 1, 160)).with(Reset{Expires: in(60)})
	for hours, want := range map[float64]string{20: "other", 55: "rolled"} {
		if got := place(t, "opus", rolled, account("other", 1, hours)).ID; got != want {
			t.Errorf("beside a week that rolls in %.0fh a session went to %s, want %s", hours, got, want)
		}
	}
}

// The owner's two ways to meet a limit (2026-12-21): the sessions stay through
// a claim, unless other budget would be lost while they spend the fresh week.
func TestSessionsLeaveAnEmptyAccountWhenOtherBudgetIsLostSooner(t *testing.T) {
	empty := func() *Account { return account("empty", 0, 120).with(Reset{Expires: in(80)}).running(2) }
	gone := account("empty", 0, 60).with(Reset{Expires: in(80)})
	if why, got := Claim([]*Account{gone, account("other", 0.7, 50)}, gone, []string{"opus"}, now); got {
		t.Errorf("with its sessions gone and its week refilling before the reset expires, it was claimed: %s", why)
	}
	for _, c := range []struct {
		name  string
		other *Account
		stay  bool
	}{
		{"another holder has budget its reset cannot give back", account("other", 0.7, 130).with(Reset{Expires: in(80)}), false},
		{"another week refills sooner", account("other", 0.7, 100), false},
		{"another week refills later", account("other", 0.7, 130), true},
		{"the sessions on it will use what the other has", account("other", 0.1, 100).running(2), true},
	} {
		a := empty()
		pool := []*Account{a, c.other}
		if why, got := Claim(pool, a, []string{"opus"}, now); got != c.stay {
			t.Errorf("%s: claimed with its sessions on it: %v (%s)", c.name, got, why)
		}
		if got := place(t, "opus", pool...); (got.ID == "empty") != c.stay || got.Claim != c.stay {
			t.Errorf("%s: a session went to %s because %s", c.name, got.ID, got.Why(now))
		}
	}
}

// An account that takes no more chats says which of its limits is met.
func TestWhyAFullAccountIsFull(t *testing.T) {
	full := func(left, rolls float64, sessions, limit int, others ...Meter) *Account {
		a := account("", left, rolls)
		a.Sessions, a.Cap, a.Meters = sessions, limit, append(a.Meters, others...)
		return a
	}
	fiveHours := Meter{Size: 0.16, Left: 0.1, Window: 5 * time.Hour, Refills: in(3)}
	for want, a := range map[string]*Account{
		"its 5 chats are expected to use the 8% of a week it has left":    full(0.08, 60, 5, 0),
		"its chat is expected to use the 8% of a week it has left":        full(0.08, 60, 1, 0),
		"no more than 9 chats can be served on it at once now":            full(0.9, 20, 9, 9),
		"it has 64 chats, as many as an account takes":                    full(0.9, 0.5, 64, 0),
		"its 4 chats are expected to use what its 5-hour window has left": full(0.9, 60, 4, 0, fiveHours),
	} {
		if got := a.Full("", now); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

func TestWhatAPersonReads(t *testing.T) {
	week := Reset{Expires: in(83)}
	for want, a := range map[string]*Account{
		"loses 40% of a week in 9h, when its week rolls":                     account("", 0.4, 9).with(week),
		"loses 90% of a week in 83h, when its saved reset expires":           account("", 0.9, 120).with(week),
		"loses 6% of a week and its saved reset in 60h, when its week rolls": account("", 0.06, 60).with(week),
		"empty, rolls in 40h": account("", 0, 40),
		"empty, rolls in 3h, and its saved reset is kept for the week after":                    account("", 0, 3).with(week),
		"empty, rolls in 60h, and its saved reset is claimed before that if a session needs it": account("", 0, 60).with(week),
		"empty, and its saved reset is claimed next":                                            account("", 0, 120).with(week),
		"a full week that starts with its first session":                                        {Meters: []Meter{{Size: 1, Left: 1}}},
	} {
		Choose([]*Account{a}, 1, now)
		if got := a.Status(true, now); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// What is lost when, by the pace of now: the earliest deadline is served first.
func TestPace(t *testing.T) {
	named := func(id string, a *Account) *Account { a.ID = id; return a }
	restarts := Reset{Expires: in(30), Restarts: true}
	for _, c := range []struct {
		name   string
		pool   []*Account
		spends float64
		needs  float64
		until  float64
		lost   string
	}{
		{"one account that one machine reaches", []*Account{named("a", account("", 0.99, 18))}, 0.01, 0.055, 18, "a 0.81 in 18h"},
		{"fast enough", []*Account{named("a", account("", 0.99, 18))}, 0.055, 0.055, 18, ""},
		{"a reset before the roll: what is left, then a week", []*Account{named("a", account("", 0.4, 100).with(Reset{Expires: in(20)}))}, 0.01, 0.02, 20, "a 0.20 in 20h, a 0.20 in 100h"},
		{"a reset after the roll: the free week is lost with it", []*Account{named("a", account("", 0.1, 10).with(Reset{Expires: in(30)}))}, 0.01, 0.0367, 30, "a 0.80 in 30h"},
		{"and the reset's own week lasts to the roll after", []*Account{named("a", account("", 0.1, 10).with(Reset{Expires: in(30)}))}, 0.004, 0.0367, 30, "a 0.06 in 10h, a 0.92 in 30h, a 0.41 in 178h"},
		{"one that starts a new week is good for a week more", []*Account{named("a", account("", 0.3, 20).with(restarts))}, 0.01, 0.015, 20, "a 0.10 in 20h"},
		{"the sooner loss goes first, and a rich pool hides nothing of it", []*Account{named("late", account("", 1, 100)), named("soon", account("", 0.5, 5))}, 0.02, 0.1, 5, "soon 0.40 in 5h"},
		{"a reset for one model is no week", []*Account{named("a", account("", 0, 50).with(Reset{Expires: in(20), Model: "fable"}))}, 0, 0, 0, ""},
		{"nothing measured, nothing left", []*Account{named("a", account("", 0, 50))}, 0, 0, 0, ""},
	} {
		var dues []Due
		for _, a := range c.pool {
			dues = append(dues, a.Dues()...)
		}
		pace := PaceOf(c.spends, dues, now)
		var lost []string
		for _, l := range pace.Losses {
			lost = append(lost, fmt.Sprintf("%s %.2f in %.0fh", l.ID, l.Weeks, l.At.Sub(now).Hours()))
		}
		if got := strings.Join(lost, ", "); got != c.lost || math.Abs(pace.Needs-c.needs) > 0.0005 || c.needs > 0 && !pace.Until.Equal(in(c.until)) {
			t.Errorf("%s: needs %.4f until %v, loses %q; want %.4f until %v, %q", c.name, pace.Needs, pace.Until, got, c.needs, in(c.until), c.lost)
		}
	}
}

// An account that somebody put first goes before every other one that is open,
// whatever it loses and wherever it is. It is no reason to use a reset, or to crowd
// an account that is full.
func TestAnAccountThatSomebodyPutFirst(t *testing.T) {
	first := func(a *Account) *Account { a.First = true; return a }
	soon := Reset{Expires: in(60)}
	for _, c := range []struct {
		name string
		pool []*Account
		want string
	}{
		{"it loses its budget last", []*Account{account("soon", 0.9, 5), first(account("wish", 0.2, 160))}, "wish"},
		{"two of them: the usual order", []*Account{first(account("late", 0.9, 160)), first(account("soon", 0.9, 30)), account("sooner", 0.9, 5)}, "soon"},
		{"it is empty", []*Account{account("late", 0.9, 160), first(account("wish", 0, 5))}, "late"},
		{"it is empty, with a reset that is no sooner for it", []*Account{account("soon", 0.9, 5), first(account("wish", 0, 100).with(soon))}, "soon"},
		{"it has as many as the provider serves", []*Account{account("late", 0.9, 160), first(&Account{ID: "wish", Meters: account("", 0.9, 5).Meters, Sessions: 4, Cap: 4})}, "late"},
	} {
		if got := place(t, "opus", c.pool...); got.ID != c.want {
			t.Errorf("%s: %s, want %s", c.name, got.ID, c.want)
		}
	}
	if why := first(account("wish", 0.9, 160)).Offer("opus", now).Why(now); why != "somebody put it first" {
		t.Errorf("why: %q", why)
	}
}

// What the owner said of Fable on 2026-11-12, 11-24 and 11-29 (PATCHES §65, §118),
// as far as it runs short. half has half of its week and all of its Fable, spent has
// the same week for longer and no Fable.
func TestWhereAnotherModelGoesWhenOneRunsShort(t *testing.T) {
	for _, c := range []struct {
		name          string
		scarce        float64
		week, fable   float64 // left of the week and of the Fable on half
		hours, longer float64
		change        func(half, spent *Account)
		opus          string // where a session of Opus goes
		of            Standing
	}{
		{"Fable is hardly used", 0, 0.5, 0.5, 60, 100, nil, "half", Open},
		{"it runs short, and the week of half is all Fable's", 1, 0.5, 0.5, 60, 100, nil, "spent", Open},
		{"there is week above it, and spent counts twice", 1, 0.9, 0.5, 60, 100, nil, "spent", Open},
		{"but not when it loses its week more than twice as late", 1, 0.9, 0.5, 40, 100, nil, "half", Open},
		{"a little short: the week above the share is first", 0.2, 0.9, 0.5, 60, 100, nil, "half", Open},
		{"no other account can take it", 1, 0.5, 0.5, 60, 100, func(_, spent *Account) { spent.Meters[0].Left = 0 }, "half", Rationed},
		{"the other has its number of sessions", 1, 0.5, 0.5, 60, 100, func(_, spent *Account) { spent.Sessions = 16 }, "half", Rationed},
		{"the last day", 1, 0.5, 0.5, 20, 100, nil, "half", Open},
		{"a week reset is in hand", 1, 0.5, 0.5, 40, 100, func(half, _ *Account) { half.with(Reset{Expires: in(300)}) }, "half", Open},
	} {
		half, spent := account("half", c.week, c.hours), account("spent", 0.5, c.longer)
		half.Meters = append(half.Meters, Meter{Model: "fable", Size: 0.5, Left: c.fable, Window: week, Refills: in(c.hours), Scarce: c.scarce})
		spent.Meters = append(spent.Meters, Meter{Model: "fable", Size: 0.5, Window: week, Refills: in(c.longer), Scarce: c.scarce})
		if c.change != nil {
			c.change(half, spent)
		}
		if got := place(t, "opus", half, spent); got.ID != c.opus || got.Standing != c.of {
			t.Errorf("%s: Opus goes to %s, which is %s; want %s, %s", c.name, got.ID, got.Standing, c.opus, c.of)
		}
		if got := place(t, "fable", half, spent); got.ID != "half" || got.Standing != Open {
			t.Errorf("%s: Fable goes to %s, which is %s", c.name, got.ID, got.Standing)
		}
	}
}

func TestScarcity(t *testing.T) {
	fable := func(left, hours float64) *Account {
		a := account("a", 1, hours)
		a.Meters = append(a.Meters, Meter{Model: "fable", Size: 0.5, Left: left, Window: week, Refills: in(hours)})
		return a
	}
	for _, c := range []struct {
		name   string
		pool   []*Account
		spends float64 // weeks an hour
		want   float64
	}{
		{"nobody uses it", []*Account{fable(0.5, 100), fable(0.5, 50)}, 0, 0},
		{"half of it would be lost", []*Account{fable(0.5, 100)}, 0.0025, 0},
		{"a quarter would be lost", []*Account{fable(0.5, 100)}, 0.00375, 0.5},
		{"none would be", []*Account{fable(0.5, 100)}, 0.005, 1},
		{"however much more is asked for", []*Account{fable(0.5, 100)}, 1, 1},
		{"what the week cannot pay for is not there", []*Account{{ID: "a", Meters: []Meter{{Size: 1, Left: 0.25, Window: week, Refills: in(100)}, {Model: "fable", Size: 0.5, Left: 0.5, Window: week, Refills: in(100)}}}}, 0.0025, 1},
		{"a reset for it counts, and the refill before that", []*Account{fable(0.5, 100).with(Reset{Expires: in(200), Model: "fable"})}, 0.005, 0.79},
		{"all of it is spent", []*Account{fable(0, 100)}, 0, 0},
	} {
		var dues []Due
		for _, a := range c.pool {
			dues = append(dues, a.ModelDues(a.Meters[1], now)...)
		}
		if got := Scarcity(c.spends, dues, now); math.Abs(got-c.want) > 0.01 {
			t.Errorf("%s: %.2f, want %.2f", c.name, got, c.want)
		}
	}
}

// Chats that are on their way to an account fill it, though its holder has not counted them
// yet. Else all of forty that begin together are sent to one.
func TestChatsOnTheirWayFillAnAccount(t *testing.T) {
	now := time.Now()
	a := &Account{ID: "a", Meters: []Meter{{Size: 1, Left: 0.9, Window: 7 * 24 * time.Hour, Refills: now.Add(100 * time.Hour)}}, Sessions: 3}
	offer := a.Unclaimed("", now)
	for more, want := range map[int]Standing{0: Open, config.InForce().ChatsPerAccount - 4: Open, config.InForce().ChatsPerAccount - 3: Crowded, 40: Crowded} {
		if got := offer.With(more); got.Standing != want || got.Sessions != 3+more {
			t.Errorf("with %d more on their way: %v with %d chats, want %v", more, got.Standing, got.Sessions, want)
		}
	}
}

package budget

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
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

// The owner, 2026-12-22: "The 2x priority is only for local system accounts ...
// all box accounts are considered the same."
func TestAnAgentCountsItsOwnMachinesAccountsDouble(t *testing.T) {
	for _, c := range []struct {
		name     string
		own, box *Account
		want     string
	}{
		{"less than twice as far off", account("own", 0.5, 100), account("box", 0.5, 60), "own"},
		{"more than twice as far off", account("own", 0.5, 100), account("box", 0.5, 40), "box"},
		{"lost on a box within a day", account("own", 0.5, 30), account("box", 0.5, 20), "box"},
		{"lost in the same hour, and the box has less left", account("own", 0.8, 20), account("box", 0.3, 20), "own"},
		{"a reset on a box expires first", account("own", 0.5, 100), account("box", 0.5, 150).with(Reset{Expires: in(60)}), "box"},
		{"both taken, and a chat has 60% as much room here", account("own", 0.06, 90).running(9), account("box", 0.1, 90).running(9), "own"},
		{"both taken, and a chat has 40% as much room here", account("own", 0.04, 90).running(9), account("box", 0.1, 90).running(9), "box"},
	} {
		own, box := c.own.Offer("opus", now), c.box.Offer("opus", now)
		first := "own"
		if Compare(own.SeenHere(true), box.SeenHere(false), now) > 0 {
			first = "box"
		}
		if first != c.want {
			t.Errorf("%s: %s goes first, want %s", c.name, first, c.want)
		}
	}
	// It is about machines: the accounts of one keep their order.
	for x := 1.0; x < 168; x += 1.7 {
		for y := 1.0; y < 168; y += 2.3 {
			a, b := account("a", 0.8, x).Offer("opus", now), account("b", 0.3, y).Offer("opus", now)
			if alone, here := Compare(a, b, now), Compare(a.SeenHere(true), b.SeenHere(true), now); alone != here {
				t.Fatalf("weeks that roll in %.1fh and %.1fh compare as %d, and as %d to an agent here", x, y, alone, here)
			}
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
			if enough := a.Meters[0].Left / (hours * burn); float64(sessions) < min(enough, MostSessions) {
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

func TestHowManySessionsAnAccountTakes(t *testing.T) {
	burning := func(a *Account, burn float64) *Account { a.Burn = burn; return a }
	windowed := burning(account("a", 0.8, 10), 0.005)
	windowed.Meters = append(windowed.Meters, Meter{Size: 0.22, Left: 0.05, Window: 5 * time.Hour, Refills: in(2)})
	first := func(a *Account) *Account { a.First = true; return burning(a, 0.005) }
	pro := burning(account("a", 0, 90), 0.005)
	pro.Meters[0].Size, pro.Meters[0].Left = 15, 15
	for _, c := range []struct {
		name string
		a    *Account
		want int
	}{
		{"the usual 16 with days to go", burning(account("a", 1, 120), 0.005), 16},
		{"the same before its week has started", &Account{Burn: 0.005, Meters: []Meter{{Size: 1, Left: 1, Window: week}}}, 16},
		{"what spends the week as its roll comes near", burning(account("a", 0.9, 9), 0.005), 20},
		{"the same as its reset's expiry comes near", burning(account("a", 0.9, 90), 0.005).with(Reset{Expires: in(9)}), 20},
		{"never more than 64", burning(account("a", 0.9, 2), 0.005), 64},
		{"one or two of what is nearly empty, with 20 hours to go", burning(account("a", 0.02, 20), 0.005), 1},
		{"what lasts to the roll, once 16 would empty it before they end", burning(account("a", 0.15, 10), 0.005), 3},
		{"16 while that is hours away", burning(account("a", 0.2, 10), 0.005), 16},
		{"what the provider was found to serve", &Account{Burn: 0.005, Cap: 11, Meters: []Meter{{Size: 1, Left: 1, Window: week, Refills: in(9)}}}, 11},
		{"what its five-hour window holds", windowed, 5},
		{"more on a larger plan", pro, 240},
		{"64 when it is put first", first(account("a", 0.08, 48)), 64},
		{"the same until its sessions have an hour left", first(account("a", 0.08, 48).running(15)), 64},
		{"then what lasts to the roll", first(account("a", 0.08, 48).running(17)), 1},
		{"fewer on a smaller one", &Account{Burn: 0.005, Meters: []Meter{{Size: 0.25, Left: 0.25, Window: week, Refills: in(90)}}}, 4},
	} {
		if got := c.a.Most("opus", now); got != c.want {
			t.Errorf("%s: %d sessions, want %d", c.name, got, c.want)
		}
	}
}

// The owner, 2026-12-23, of the laptop's account on its last day, with 87% left and
// 13.5 hours to go: it took 17 chats, "just enough", spent 4% an hour where 6.4% was
// needed, and sent others away. "Can I put on more load so I need less later?" What
// goes on for long gets the number that it always got.
func TestAnAccountOnItsLastDayTakesWhatEndsByItself(t *testing.T) {
	for _, c := range []struct{ left, toGo, burn, hours, want float64 }{
		{0.87, 13.5, 0.0075, 0, 16},   // nobody measures
		{0.87, 13.5, 0.0075, 12, 16},  // long chats
		{0.87, 13.5, 0.0075, 7.4, 16}, // half of them
		{0.87, 13.5, 0.0075, 3.6, 33}, // one in ten
		{0.87, 13.5, 0.0075, 2.7, 43}, // subagents alone
		{0.87, 13.5, 0.0039, 2.7, 64}, // light ones
		{0.40, 6, 0.0075, 2.7, 20},
		{0.10, 6, 0.0075, 2.7, 5},
		{0.10, 6, 0.0075, 12, 3}, // just as many as spend it by then
		{0.02, 1, 0.0075, 2.7, 3},
		{0.87, 25, 0.0075, 2.7, 16}, // the day before
	} {
		a := account("a", c.left, c.toGo)
		a.Burn, a.Hours = c.burn, c.hours
		if got := a.Most("opus", now); got != int(c.want) {
			t.Errorf("%.0f%% left, %v hours to go, sessions that go on for %v at %v an hour: it takes %d, want %v", 100*c.left, c.toGo, c.hours, c.burn, got, c.want)
		}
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
	const fable = "fable"
	holder := func(left, refills, after float64) *Account {
		a := account("a", left, refills).with(Reset{Expires: in(refills + after)})
		a.Burn = 0.0075
		return a
	}
	months := func(left, refills float64) *Account {
		a := holder(left, refills, 2000)
		a.Meters = append(a.Meters, Meter{Model: fable, Size: 0.5, Window: week, Refills: in(refills)})
		a.Resets[0].Model = fable
		return a
	}
	codex := func(refills, after float64) *Account {
		return account("a", 0, refills).with(Reset{Expires: in(refills + after), Restarts: true})
	}
	for _, c := range []struct {
		name   string
		a      *Account
		agents float64
		takes  int
		claims bool // once it is empty, which it is at the pace of its agents
	}{
		{"the account of 2026-12-23, with 4 agents", holder(0.06, 18, 19), 4, 16, true},
		{"the same with 12", holder(0.06, 18, 19), 12, 16, true},
		{"the same with 2", holder(0.06, 18, 19), 2, 16, true},
		{"the same 8 hours earlier, when there was more to gain", holder(0.1, 26, 19), 4, 16, true},
		{"two days before the refill, with 19 hours after it", holder(0.4, 48, 19), 4, 16, true},
		{"the claim of 2026-12-21, 20.5 hours before the refill and 61.5 after it, with few agents", holder(0, 20.5, 61.5), 4, 0, false},
		{"the same with as many as spend a week in 11 hours", holder(0, 20.5, 61.5), 12, 0, true},
		{"6.4 hours before the refill, with 4 agents and 60 hours after it", holder(0.02, 6.4, 60), 4, 1, false},
		{"both sides can spend the whole week", holder(0.05, 20, 30), 40, 16, true},
		{"nobody runs", holder(0.06, 18, 19), 0, 1, false},
		{"one agent, 12 hours before the refill and 60 after it: more may come", holder(0, 12, 60), 1, 0, false},
		{"40 agents, who can't all be there at once, 8 hours before the refill", holder(0, 8, 60), 40, 0, false},
		{"hardly any agent on Codex, whose reset starts a new week", codex(7, 16), 0.2, 0, false},
		{"the same with the refill as far off as the expiry after it", codex(16, 16), 0.2, 0, true},
		{"it expires before the refill, in 37 hours", holder(0.1, 60, -23), 4, 16, true},
		{"the same with more than two days to go", holder(0.1, 80, -23), 4, 1, true},
		{"the same with nobody", holder(0.1, 60, -23), 0, 16, true},
		{"the claim of 2026-11-24, a Fable reset good for months, 6.4 hours before the refill", months(0.5, 6.4), 40, 16, false},
		{"a week reset good for months, 20 hours before the refill", holder(0, 20, 2000), 40, 0, false},
		{"the same 25 hours before", holder(0, 25, 2000), 40, 0, true},
	} {
		Choose([]*Account{c.a}, c.agents, now)
		if got := c.a.Most("opus", now); got != c.takes {
			t.Errorf("%s: it takes %d sessions, want %d", c.name, got, c.takes)
		}
		empty := *c.a
		empty.Meters = slices.Clone(c.a.Meters)
		empty.Meters[0].Left, empty.Sessions = 0, 1
		Choose([]*Account{&empty}, c.agents, now)
		if why, got := Claim([]*Account{&empty}, &empty, []string{"opus"}, now); got != c.claims {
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
	windowed := func(a *Account, share float64) *Account {
		a.Meters = append(a.Meters, Meter{Size: share, Left: share, Window: 5 * time.Hour})
		return a
	}
	const claude, codex, none = 0.22, 0.159, 1 // a week takes 23h, 31h and, for 20 sessions, 3h
	for _, c := range []struct {
		name  string
		share float64
		rolls float64
		want  bool
	}{
		{"with 12h to its roll and days after it", claude, 12, false},
		{"the same without such a window", none, 12, true},
		{"with 20h to its roll, where a week takes 31h", codex, 20, false},
		{"with 20h to its roll, where a week takes 23h", claude, 20, true},
	} {
		a := windowed(account("a", 0, c.rolls), c.share).with(Reset{Expires: in(c.rolls + 60)}).running(1)
		Choose([]*Account{a}, 20, now)
		if why, got := Claim([]*Account{a}, a, []string{"opus"}, now); got != c.want {
			t.Errorf("%s: claimed %v (%s)", c.name, got, why)
		}
	}

	// It has rolled, and its reset expires in 60h: to be empty by then it has to
	// be started 23h before.
	rolled := windowed(account("rolled", 1, 160), claude).with(Reset{Expires: in(60)})
	for hours, want := range map[float64]string{30: "other", 45: "rolled", 60: "rolled"} {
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
		"the provider lately refused it more than 9 chats at once":        full(0.9, 20, 9, 9),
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
		if got := a.Status(now); got != want {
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
	far, own := first(account("wish", 0.9, 160)).Offer("opus", now), account("own", 0.9, 5).Offer("opus", now)
	if Compare(far.SeenHere(false), own.SeenHere(true), now) >= 0 {
		t.Error("an account of the agent's own machine goes before it")
	}
	if why := far.Why(now); why != "somebody put it first" {
		t.Errorf("why: %q", why)
	}
}

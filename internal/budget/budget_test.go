package budget

import (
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
		{"fewer on a smaller one", &Account{Burn: 0.005, Meters: []Meter{{Size: 0.25, Left: 0.25, Window: week, Refills: in(90)}}}, 4},
	} {
		if got := c.a.Most("opus", now); got != c.want {
			t.Errorf("%s: %d sessions, want %d", c.name, got, c.want)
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
	const claude, codex = 0.22, 0.159 // a week takes 23h and 31h
	for _, c := range []struct {
		name  string
		share float64
		rolls float64
		want  bool
	}{
		{"with most of a day to its roll and more after it", claude, 20, false},
		{"with a day and a half to its roll", claude, 36, true},
		{"with 28h to its roll, where a week takes 31h", codex, 28, false},
		{"with 28h to its roll, where a week takes 23h", claude, 28, true},
	} {
		a := windowed(account("a", 0, c.rolls), c.share).with(Reset{Expires: in(c.rolls + 60)}).running(1)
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

func TestWhatAPersonReads(t *testing.T) {
	week := Reset{Expires: in(83)}
	for want, a := range map[string]*Account{
		"loses 40% of a week in 9h, when its week rolls":           account("", 0.4, 9).with(week),
		"loses 90% of a week in 83h, when its saved reset expires": account("", 0.9, 120).with(week),
		"empty, rolls in 40h": account("", 0, 40),
		"empty, rolls in 3h, and its saved reset is kept for the week after":                    account("", 0, 3).with(week),
		"empty, rolls in 60h, and its saved reset is claimed before that if a session needs it": account("", 0, 60).with(week),
		"empty, and its saved reset is claimed next":                                            account("", 0, 120).with(week),
		"a full week that starts with its first session":                                        {Meters: []Meter{{Size: 1, Left: 1}}},
	} {
		if got := a.Status(now); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

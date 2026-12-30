package selectacct

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// What an account is good for, by its page and its owner's settings: whether a new chat gets it, whether the chats on it leave,
// and that is one answer for the account and for each model with a limit of its own. The account rolls first, so by its budget
// alone it would get every chat; the other one has nearly spent its five hours and gets a chat only when this one may not.
func TestWhatAnAccountIsGoodFor(t *testing.T) {
	now := time.Now()
	const h = time.Hour
	fresh, week := limit{10, h}, limit{40, 100 * h}
	key := ScoreKey(account.ProviderClaude, "first")
	keeps := func(name string) func(Scheduler) Scheduler {
		return func(s Scheduler) Scheduler { return s.WithReserves(map[string]float64{name: 0.05}) }
	}
	held := func(resetNext bool) func(Scheduler) Scheduler {
		return func(s Scheduler) Scheduler {
			holds := *s.budgets[key]
			holds.Resets, holds.ResetNext = []budget.Reset{{Expires: now.Add(20 * h)}}, resetNext
			return s.WithBudgets(map[string]*budget.Account{key: &holds})
		}
	}
	for _, c := range []struct {
		name              string
		five, week, fable limit
		attach            func(Scheduler) Scheduler
		reason            string
		leave             bool // the chats on it
	}{
		{"room", fresh, week, week, nil, VerdictEligible, false},
		{"its five hours are spent", limit{100, h}, week, week, nil, VerdictExhausted, true},
		{"nearly", limit{96, time.Minute}, week, week, nil, VerdictShortFloor, false},
		{"it spends them too fast", limit{70, 14000 * time.Second}, week, week, nil, VerdictBurnProjection, false},
		{"they refill before that matters", limit{80, 4 * time.Minute}, week, week, nil, VerdictEligible, false},
		{"its week is spent", fresh, limit{100, 100 * h}, week, nil, VerdictExhausted, true},
		// The owner, 2026-11-03: a week is spent to its last percent. That night an account had 4% left, no five hours on its page, and
		// 98 minutes to its roll.
		{"the last percent of a week", fresh, limit{99, 98 * time.Minute}, week, nil, VerdictEligible, false},
		{"the same with no five hours on its page", limit{}, limit{99, 98 * time.Minute}, week, nil, VerdictEligible, false},
		// What an owner keeps is of the account's week, and given free in its last day (PATCHES §60), whenever its Fable rolls.
		{"its owner keeps what is left", fresh, limit{96, 25 * h}, limit{98, 10 * h}, keeps("first"), VerdictHoldout, true},
		{"the same, by the account's whole key", fresh, limit{96, 25 * h}, limit{98, 10 * h}, keeps(key), VerdictHoldout, true},
		{"its owner keeps more than is left, and the week ends today", fresh, limit{96, 23 * h}, limit{98, 72 * h}, keeps("first"), VerdictEligible, false},
		{"its owner keeps some, and the page says nothing of a week", fresh, limit{}, limit{}, keeps("first"), VerdictEligible, false},
		{"its queue is closed", fresh, week, week, func(s Scheduler) Scheduler { return s.WithClosedAccounts(map[string]bool{key: true}) }, VerdictQueueClosed, false},
		{"it is for pins", fresh, week, week, func(s Scheduler) Scheduler { return s.WithPinOnlyAccounts(map[string]bool{"first": true}) }, VerdictPinOnly, false},
		{"it has as many chats as Anthropic serves", fresh, week, week, func(s Scheduler) Scheduler {
			holds := *s.budgets[key]
			holds.Cap = 9
			return s.WithBudgets(map[string]*budget.Account{key: &holds}).WithLiveSessionCounts(map[string]int{key: 9})
		}, VerdictAtCap, false},
		{"it has the same number, and no such limit", fresh, week, week, func(s Scheduler) Scheduler {
			return s.WithLiveSessionCounts(map[string]int{key: 9})
		}, VerdictEligible, false},
		// The owner, 2026-12-23: a chat at the limit "shouldn't switch immediately if it was going to do a reset". After a refusal no
		// reset came.
		{"its week is spent, and a reset is next", fresh, limit{100, 40 * h}, week, held(true), VerdictExhausted, false},
		{"its week is spent, and its reset is for later", fresh, limit{100, 40 * h}, week, held(false), VerdictExhausted, true},
		{"it has refused, and the reset was not used", limit{100, h}, limit{100, 40 * h}, week, held(true), VerdictExhausted, true},
	} {
		for _, model := range []string{"", "claude-opus", "claude-fable"} {
			first, other := claudeSeat("first", c.five, c.week, c.fable, now), claudeSeat("other", limit{96, h}, limit{0, 150 * h}, limit{0, 150 * h}, now)
			s := onBudget(first, other)
			if c.attach != nil {
				s = c.attach(s)
			}
			// What is attached holds whichever comes first.
			later := onBudget(first, other).ForModel(model)
			if c.attach != nil {
				later = c.attach(later)
			}
			for _, s := range []Scheduler{s.ForModel(model), later} {
				verdict := s.NewSessionVerdict(account.ProviderClaude, "first", now)
				if verdict.Reason != c.reason || verdict.Eligible != (c.reason == VerdictEligible) || verdict.Evicted != c.leave {
					t.Errorf("%s, for %q: %+v, want %s, and its chats leave: %v", c.name, model, verdict, c.reason, c.leave)
				}
				if got := s.UsableForStickySession(account.ProviderClaude, "first"); got != (verdict.Takes() || c.reason == VerdictQueueClosed) {
					t.Errorf("%s, for %q: a chat that is on it goes on there: %v", c.name, model, got)
				}
				if c.reason == VerdictShortFloor || c.reason == VerdictBurnProjection {
					continue // neither has room, and none is better
				}
				if got := pickID(t, s, oauth(account.ProviderClaude, "first"), oauth(account.ProviderClaude, "other")); (got == "first") != verdict.Takes() {
					t.Errorf("%s, for %q: a new chat goes to %s", c.name, model, got)
				}
			}
		}
	}
}

// An account that its owner has go last loses its week first, so without that each chat would go there. It comes after every other
// with something to give, and before those that have nothing to spare or go on past their plan.
func TestAnAccountThatGoesLast(t *testing.T) {
	now := time.Now()
	const h = time.Hour
	first, other := ScoreKey(account.ProviderClaude, "home"), ScoreKey(account.ProviderClaude, "other")
	change := func(key string, change func(*budget.Account)) func(Scheduler) Scheduler {
		return func(s Scheduler) Scheduler {
			budgets := maps.Clone(s.budgets)
			holds := *budgets[key]
			change(&holds)
			budgets[key] = &holds
			return s.WithBudgets(budgets)
		}
	}
	for _, c := range []struct {
		name   string
		attach func(Scheduler) Scheduler
		want   string
	}{
		{"the other has room", func(s Scheduler) Scheduler { return s }, "other"},
		{"nobody has read the other", func(s Scheduler) Scheduler {
			return s.WithBudgets(map[string]*budget.Account{first: s.budgets[first]})
		}, "other"},
		{"Fable needs what the other has", change(other, func(a *budget.Account) {
			a.Meters = append(slices.Clone(a.Meters), budget.Meter{Model: ModelKey("claude-fable"), Size: 1, Left: 1, Refills: now.Add(90 * h), Window: budgetWeek, Scarce: 1})
		}), "other"},
		{"the other has all the chats that it takes", change(other, func(a *budget.Account) { a.Cap = 1 }), "home"},
		{"the other goes on with its credits", func(s Scheduler) Scheduler {
			spent := s.scores[other]
			spent.Headroom, spent.ShortHeadroom, spent.Credits, spent.ModelScores = 0, 0, true, nil
			return s.WithScore(spent)
		}, "home"},
		{"the chat's launch names it", func(s Scheduler) Scheduler { return s.WithWish(account.ProviderClaude, "home") }, "home"},
		{"somebody has put it first for a time", change(first, func(a *budget.Account) { a.First = true }), "home"},
		{"the other goes last too", func(s Scheduler) Scheduler { return s.WithLast(map[string]bool{"home": true, "other": true}) }, "home"},
	} {
		s := onBudget(claudeSeat("home", limit{10, h}, limit{40, 20 * h}, limit{40, 20 * h}, now), claudeSeat("other", limit{10, h}, limit{10, 90 * h}, limit{10, 90 * h}, now)).
			withAccountAliasMap(map[string][]string{first: {"me@example.com"}}).WithLiveSessionCounts(map[string]int{first: 1, other: 1})
		if got := pickID(t, c.attach(s).ForModel("claude-opus"), oauth(account.ProviderClaude, "home"), oauth(account.ProviderClaude, "other")); got != "home" && c.want == "home" {
			t.Errorf("%s, and nobody has set anything: a new chat goes to %s", c.name, got)
		}
		s = c.attach(s.WithLast(map[string]bool{"Me@example.com": true})).ForModel("claude-opus")
		if got := pickID(t, s, oauth(account.ProviderClaude, "home"), oauth(account.ProviderClaude, "other")); got != c.want {
			t.Errorf("%s: a new chat goes to %s, want %s", c.name, got, c.want)
		}
	}
}

// budgetPool is a random pool: accounts with and without a reading, rolls that differ by hours or by seconds, saved resets,
// five-hour windows, a reserve, closed queues, accounts for pins, some that go last and an API key.
func budgetPool(r *rand.Rand, now time.Time, n int) (Scheduler, []account.Account) {
	hours := func(h float64) time.Time { return now.Add(time.Duration(h * float64(time.Hour))) }
	budgets, live := map[string]*budget.Account{}, map[string]int{}
	closed, pins, reserves, goLast := map[string]bool{}, map[string]bool{}, map[string]float64{}, map[string]bool{}
	var scores []Score
	var accts []account.Account
	for i := range n {
		id := fmt.Sprintf("a%02d", i)
		key := ScoreKey(account.ProviderClaude, id)
		left := []float64{0, 0.004, 0.03, 0.3, 0.3, 1, r.Float64()}[r.Intn(7)]
		rolls := hours([]float64{10, 10 + r.Float64()/60, 50, 160 * r.Float64()}[r.Intn(4)] + 0.01)
		score := Score{AccountID: id, Provider: account.ProviderClaude, Headroom: left, ShortHeadroom: 1,
			WeeklyHeadroom: left, WeeklyRemaining: left, WeeklyResetAt: rolls, Fresh: true}
		if r.Intn(4) == 0 {
			score.ShortHeadroom, score.ShortWindowSeconds, score.ShortResetAfterSeconds = r.Float64(), 18000, int64(r.Intn(18000))
			score.Headroom = min(score.Headroom, score.ShortHeadroom)
		}
		holds := &budget.Account{ID: id, Meters: []budget.Meter{{Size: 1, Left: left, Window: budgetWeek, Refills: rolls}}}
		if r.Intn(8) == 0 {
			holds.Meters[0].Refills = time.Time{}
		}
		if r.Intn(2) == 0 {
			holds.Meters = append(holds.Meters, budget.Meter{Model: "claudefable", Size: 0.5, Left: r.Float64() / 2, Window: budgetWeek, Refills: rolls})
		}
		if r.Intn(2) == 0 {
			holds.Resets = []budget.Reset{{Expires: hours(80)}}
		}
		if r.Intn(8) == 0 {
			holds = &budget.Account{ID: id, Billed: true, Meters: []budget.Meter{{Size: 1, Left: left}}}
		}
		if r.Intn(6) == 0 {
			holds = nil
		}
		live[key] = r.Intn(6) * r.Intn(4)
		mode := account.AuthModeOAuth
		switch r.Intn(12) {
		case 3:
			closed[key] = true
		case 4:
			pins[id] = true
		case 5:
			reserves[key] = 0.05
		case 6:
			mode = account.AuthModeAPIKey
		case 7, 8:
			goLast[id] = true
		}
		if holds != nil {
			budgets[key] = holds
		}
		scores = append(scores, score)
		accts = append(accts, account.Account{ID: id, Provider: account.ProviderClaude, AuthMode: mode})
	}
	return NewScheduler(scores).WithClock(func() time.Time { return now }).WithBudgets(budgets).
		WithLiveSessionCounts(live).WithClosedAccounts(closed).WithPinOnlyAccounts(pins).WithReserves(reserves).WithLast(goLast), accts
}

// A box is asked for its verdicts and a daemon goes by its ranking. In any pool the one that is picked is eligible if any account
// is, but for one billed by use, which comes after a crowded plan. And the ranking is one order: with a clause that breaks it,
// among the gates and the budgets, who is first depends on who else is asked for.
func TestTheVerdictAndTheRankingAgree(t *testing.T) {
	now := time.Now()
	r := rand.New(rand.NewSource(147))
	reasons := map[string]int{}
	for round := range 2000 {
		s, all := budgetPool(r, now, 7)
		s = s.ForModel([]string{"", "claude-opus", "claude-fable"}[round%3])
		ranked, _ := s.Explain(all)
		for i, a := range ranked {
			for _, b := range ranked[i+1:] {
				if two, _ := s.Explain([]account.Account{b.Account, a.Account}); two[0].Account.ID != a.Account.ID {
					t.Fatalf("round %d: %s goes before %s among all, and after it among the two", round, a.Account.ID, b.Account.ID)
				}
			}
		}
		plans := slices.DeleteFunc(all, func(a account.Account) bool { return a.AuthMode != account.AuthModeOAuth })
		eligible := 0
		for _, a := range plans {
			v, standing := s.NewSessionVerdict(a.Provider, a.ID, now), s.Offer(a, now).Standing
			reasons[v.Reason]++
			if v.Eligible && standing != budget.Billed {
				eligible++
			}
			if v.AtCap != (standing == budget.Crowded) || v.Eligible && (standing == budget.Crowded || standing == budget.Spent) {
				t.Fatalf("round %d: %s is %s and its verdict is %+v", round, a.ID, standing, v)
			}
		}
		if len(plans) == 0 {
			continue
		}
		picked := pickID(t, s, plans...)
		if v := s.NewSessionVerdict(account.ProviderClaude, picked, now); eligible > 0 && !v.Eligible {
			t.Fatalf("round %d: %s was picked over %d eligible accounts, and its verdict is %+v", round, picked, eligible, v)
		}
	}
	for _, want := range []string{VerdictEligible, VerdictAtCap, VerdictExhausted, VerdictPinOnly, VerdictQueueClosed, VerdictShortFloor, VerdictBurnProjection} {
		if reasons[want] == 0 {
			t.Errorf("no pool gave the verdict %q: %v", want, reasons)
		}
	}
}

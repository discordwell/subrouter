package selectacct

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// PATCHES §146.3: new sessions ranked on budget, behind this package's gates.

const budgetWeek = 7 * 24 * time.Hour

// budgetPool is a random pool: local and peers' accounts with and without a
// reading, rolls that differ by hours or by seconds, saved resets, five-hour
// windows, a reserve, closed queues, pin-only accounts and an API key.
func budgetPool(r *rand.Rand, now time.Time, n int) (Scheduler, []account.Account) {
	hours := func(h float64) time.Time { return now.Add(time.Duration(h * float64(time.Hour))) }
	budgets, live := map[string]*budget.Account{}, map[string]int{}
	closed, pins, reserves := map[string]bool{}, map[string]bool{}, map[string]float64{}
	paces := map[string]Pace{}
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
			holds.Meters = append(holds.Meters, budget.Meter{Model: claudeFablePoolKey, Size: 0.5, Left: r.Float64() / 2, Window: budgetWeek, Refills: rolls})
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
		case 0, 1, 2:
			own := NewScheduler([]Score{score}).WithBudgets(map[string]*budget.Account{key: holds}).RankOnBudget(true).WithLiveSessionCounts(live)
			verdict := own.NewSessionVerdict(account.ProviderClaude, id, now)
			score.Remote, score.Budget, score.PeerVerdict, score.LiveSessions = true, holds, &verdict, live[key]
		case 3:
			closed[key] = true
		case 4:
			pins[id] = true
		case 5:
			reserves[key] = 0.05
		case 6:
			paces[key] = Pace{Backpressure: now.Add(-time.Minute)}
		case 7:
			mode = account.AuthModeAPIKey
		}
		if holds != nil {
			budgets[key] = holds
		}
		scores = append(scores, score)
		accts = append(accts, account.Account{ID: id, Provider: account.ProviderClaude, AuthMode: mode})
	}
	return NewScheduler(scores).WithClock(func() time.Time { return now }).WithBudgets(budgets).RankOnBudget(true).
		WithLiveSessionCounts(live).WithClosedAccounts(closed).WithPinOnlyAccounts(pins).WithReserves(reserves).withPaces(paces), accts
}

func TestRankingOnBudgetIsAStrictWeakOrdering(t *testing.T) {
	now := time.Now()
	r := rand.New(rand.NewSource(146))
	for round := range 400 {
		s, accts := budgetPool(r, now, 9)
		s = s.ForModel([]string{"", "claude-opus", "claude-fable"}[round%3])
		less := func(a, b account.Account) bool { first, _ := s.compare(a, b, now, true); return first }
		for _, a := range accts {
			if less(a, a) {
				t.Fatalf("round %d: %s sorts before itself", round, a.ID)
			}
			for _, b := range accts {
				if a.ID != b.ID && less(a, b) == less(b, a) {
					t.Fatalf("round %d: %s and %s are not in one order", round, a.ID, b.ID)
				}
				for _, c := range accts {
					if less(a, b) && less(b, c) && !less(a, c) {
						t.Fatalf("round %d: %s < %s < %s but not %s < %s", round, a.ID, b.ID, c.ID, a.ID, c.ID)
					}
				}
			}
		}
	}
}

// A peer goes by the verdicts of this daemon's accounts and this daemon by its
// ranking, and both read one offer: a pick is eligible whenever any account is,
// but for one billed by use, which comes after a crowded plan.
func TestTheVerdictAndTheRankingAgree(t *testing.T) {
	now := time.Now()
	r := rand.New(rand.NewSource(147))
	reasons := map[string]int{}
	for round := range 2000 {
		s, accts := budgetPool(r, now, 6)
		s = s.ForModel([]string{"", "claude-opus", "claude-fable"}[round%3])
		accts = slices.DeleteFunc(accts, func(a account.Account) bool {
			return a.AuthMode != account.AuthModeOAuth || s.ScoreFor(a.Provider, a.ID).Remote
		})
		eligible := 0
		for _, a := range accts {
			v := s.NewSessionVerdict(a.Provider, a.ID, now)
			reasons[v.Reason]++
			standing := s.Offer(a, now).Standing
			if v.Eligible && standing != budget.Billed {
				eligible++
			}
			if v.AtCap != (standing == budget.Crowded) || v.Eligible && (standing == budget.Crowded || standing == budget.Spent) {
				t.Fatalf("round %d: %s is %s and its verdict is %+v", round, a.ID, standing, v)
			}
		}
		if len(accts) == 0 {
			continue
		}
		picked, err := s.Pick(accts)
		if err != nil {
			t.Fatal(err)
		}
		if v := s.NewSessionVerdict(picked.Provider, picked.ID, now); eligible > 0 && !v.Eligible {
			t.Fatalf("round %d: %s was picked over %d eligible accounts, and its verdict is %+v", round, picked.ID, eligible, v)
		}
	}
	for _, want := range []string{VerdictEligible, VerdictAtCap, VerdictExhausted, VerdictPinOnly, VerdictQueueClosed, VerdictShortFloor, VerdictBurnProjection} {
		if reasons[want] == 0 {
			t.Errorf("no pool gave the verdict %q: %v", want, reasons)
		}
	}
}

// Every gate holds against the account whose budget is lost first by far.
func TestEveryGateHoldsAgainstTheAccountThatLosesFirst(t *testing.T) {
	now := time.Now()
	holds := func(left, hours float64) *budget.Account {
		return &budget.Account{Meters: []budget.Meter{{Size: 1, Left: left, Window: budgetWeek, Refills: now.Add(time.Duration(hours * float64(time.Hour)))}}}
	}
	first, other := ScoreKey(account.ProviderClaude, "first"), ScoreKey(account.ProviderClaude, "other")
	for _, c := range []struct {
		name, reason string
		score        func(*Score)
		attach       func(Scheduler) Scheduler
	}{
		{"no gate", VerdictEligible, nil, nil},
		{"a spent five-hour window", VerdictExhausted, func(s *Score) { s.ShortHeadroom = 0 }, nil},
		{"under 5% of the five-hour window", VerdictShortFloor, func(s *Score) { s.ShortHeadroom, s.ShortWindowSeconds, s.ShortResetAfterSeconds = 0.04, 18000, 60 }, nil},
		{"a five-hour window burning too fast", VerdictBurnProjection, func(s *Score) { s.ShortHeadroom, s.ShortWindowSeconds, s.ShortResetAfterSeconds = 0.3, 18000, 14000 }, nil},
		{"its owner's reserve", VerdictHoldout, func(s *Score) { s.WeeklyRemaining = 0.05 }, func(s Scheduler) Scheduler { return s.WithReserves(map[string]float64{first: 0.05}) }},
		{"a closed queue", VerdictQueueClosed, nil, func(s Scheduler) Scheduler { return s.WithClosedAccounts(map[string]bool{first: true}) }},
		{"pin-only", VerdictPinOnly, nil, func(s Scheduler) Scheduler { return s.WithPinOnlyAccounts(map[string]bool{"first": true}) }},
		{"as many sessions as the provider serves", VerdictAtCap, nil, func(s Scheduler) Scheduler {
			capped := holds(0.6, 100)
			capped.Cap = 9
			return s.WithBudgets(map[string]*budget.Account{first: capped, other: holds(0.6, 150)}).WithLiveSessionCounts(map[string]int{first: 9})
		}},
		{"a minute after a burst 429, with more than four sessions", VerdictEligible, nil, func(s Scheduler) Scheduler {
			return s.withPaces(map[string]Pace{first: {Backpressure: now.Add(-time.Minute)}}).WithLiveSessionCounts(map[string]int{first: 9})
		}},
	} {
		score := func(id string) Score {
			return Score{AccountID: id, Provider: account.ProviderClaude, Headroom: 0.6, ShortHeadroom: 1, WeeklyHeadroom: 0.6, WeeklyRemaining: 0.6, WeeklyResetAt: now.Add(100 * time.Hour), Fresh: true}
		}
		one := score("first")
		if c.score != nil {
			c.score(&one)
		}
		s := NewScheduler([]Score{one, score("other")}).WithBudgets(map[string]*budget.Account{first: holds(0.6, 100), other: holds(0.6, 150)}).RankOnBudget(true)
		if c.attach != nil {
			s = c.attach(s)
		}
		verdict := s.NewSessionVerdict(account.ProviderClaude, "first", now)
		picked, _ := s.Pick([]account.Account{claudeAccount("first"), claudeAccount("other")})
		if verdict.Reason != c.reason || verdict.Eligible != (c.reason == VerdictEligible) || (picked.ID == "first") != verdict.Eligible {
			t.Errorf("%s: picked %s, and the verdict is %+v", c.name, picked.ID, verdict)
		}
	}
}

// Turns this daemon routed since the last reading are a guess at what they
// cost, and close no account the reading leaves open.
func TestTheLiveDebitClosesNothingOnBudget(t *testing.T) {
	now := time.Now()
	key := ScoreKey(account.ProviderClaude, "a")
	score := Score{AccountID: "a", Provider: account.ProviderClaude, Headroom: 0.5, ShortHeadroom: 0.9, ShortWindowSeconds: 18000, ShortResetAfterSeconds: 3600,
		WeeklyHeadroom: 0.5, WeeklyRemaining: 0.5, WeeklyResetAt: now.Add(100 * time.Hour), Fresh: true}
	s := NewScheduler([]Score{score}).WithLiveDebits(map[string]int{key: 60}).RankOnBudget(true).WithBudgets(map[string]*budget.Account{
		key: {Meters: []budget.Meter{{Size: 1, Left: 0.5, Window: budgetWeek, Refills: now.Add(100 * time.Hour)}}}})
	if v := s.NewSessionVerdict(account.ProviderClaude, "a", now); !v.Eligible || v.AllowedSessions != 16 || v.RefugeeCap.Slots != 16 {
		t.Errorf("after 60 turns the verdict is %+v", v)
	}
}

// The owner, 2026-12-23: a chat at the limit "shouldn't switch immediately if it was
// going to do a reset". Once a refusal has marked the account, no reset came.
func TestAChatStaysForAResetUntilItIsRefused(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name               string
		resetNext, refused bool
		leaves             bool
	}{
		{"a reading says the week is spent, and its reset is next", true, false, false},
		{"no reset is next", false, false, true},
		{"the provider refused, and the reset was not used", true, true, true},
	} {
		holds := &budget.Account{ID: "a", ResetNext: c.resetNext, Resets: []budget.Reset{{Expires: now.Add(20 * time.Hour)}},
			Meters: []budget.Meter{{Size: 1, Window: 7 * 24 * time.Hour, Refills: now.Add(40 * time.Hour)}}}
		score := Score{AccountID: "a", Provider: account.ProviderClaude, ShortHeadroom: 1, Fresh: true}
		if c.refused {
			score.ShortHeadroom = 0
		}
		s := NewScheduler([]Score{score}).WithBudgets(map[string]*budget.Account{ScoreKey(account.ProviderClaude, "a"): holds}).RankOnBudget(true)
		if got := s.Evicted(account.ProviderClaude, "a"); got != c.leaves {
			t.Errorf("%s: its chats leave %v, want %v", c.name, got, c.leaves)
		}
	}
}

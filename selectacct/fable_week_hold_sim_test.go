package selectacct

import (
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// A pool short of both meters, placed by the real Scheduler, with and without
// the Fable week hold (PATCHES §118). It measures the Fable meter left unspent
// at each account's roll, which is the Fable the pool lost.
//
// The pool: 24 Claude accounts, their rolls spread over the week, a full
// Fable meter costing kTrue of a week (measured 0.48 to 0.57; the sim runs
// 0.50 and 0.55 against the rule's 0.5). Sessions arrive at random, last 1 to
// 23 hours, and spend at measured rates: an Opus session 3% of a week an hour
// (one spent 28% in 9 hours), a Fable session 5% of its Fable meter an hour.
// Demand is set so that the sim's own 24-hour pressures, computed as §94
// computes them (the burn among the accounts that could still spend), come
// out near the pool's of 2026-11-30: 3.0 on the week and 4.4 on Fable
// (holdSimCalibrated). A
// session is placed by Pick on its model's pool and stays until its account
// cannot serve its model; then it is placed again. With the hold, an Opus
// session on an account at its line moves once when Pick finds one that is
// not held. Demand that finds no account is lost for that hour.
//
// What it cannot say: real demand is not Poisson and its mix changes through
// the day; a turn's cost varies far more than a fixed hourly burn; the sim
// reads every meter exactly every hour, where the daemon reads every few
// minutes and in whole percents; it has no peers, reserves, 5h brake or saved
// resets.

const (
	holdSimAccounts    = 24
	holdSimHours       = 3 * 168
	holdSimMeasureFrom = 168
	holdSimOpusBurn    = 0.03 // week per session-hour
	holdSimFableBurn   = 0.05 // Fable meter per session-hour
)

// holdSimDemand is each model's demand as a multiple of the supply of the
// meter it is limited by: Opus of the pool's week, Fable of its Fable meters.
// Sessions last 1 to hours hours, 7 when zero.
type holdSimDemand struct {
	opus, fable float64
	hours       int
}

// holdSimCalibrated is the demand whose pressures, with the hold off, come
// nearest 2026-11-30's: 2.5 on the week and 5.1 on Fable, with 3.7 of the 24
// accounts stranded at a time (six of 23 that day). Together the two models
// ask 1.12 times the pool's week.
var holdSimCalibrated = holdSimDemand{opus: 0.55, fable: 1.1, hours: 23}

type holdSimAccount struct {
	week, fable float64 // used, 0..1
	rollHour    int
}

type holdSimSession struct {
	fable   bool
	account int
	left    int // hours
}

type holdSimResult struct {
	fableLost, weekLost   float64 // meters unspent at the rolls, accounts' worth a week
	fableServed, opusWeek float64 // per week
	moves                 float64 // Opus sessions moved off a held account, per week
	// weekPressure and fablePressure are §94's 24-hour figures, averaged.
	weekPressure, fablePressure float64
	// stranded is the mean count of accounts whose week is spent with 20% or
	// more of their Fable meter unspent (six of 23 on 2026-11-30).
	stranded float64
}

func runHoldSim(t *testing.T, hold bool, kTrue float64, demand holdSimDemand, seed int64) holdSimResult {
	t.Helper()
	setFableWeekHoldForTest(t, hold)
	rng := rand.New(rand.NewSource(seed))
	accts := make([]holdSimAccount, holdSimAccounts)
	candidates := make([]account.Account, holdSimAccounts)
	for i := range accts {
		accts[i].rollHour = (i*168/holdSimAccounts + 7) % 168
		candidates[i] = claudeOAuth("sim" + strconv.Itoa(i))
	}
	index := func(id string) int { n, _ := strconv.Atoi(id[3:]); return n }
	supply := float64(holdSimAccounts) / 168 // of each meter, per hour
	hours := demand.hours
	if hours == 0 {
		hours = 7
	}
	meanHours := float64(1+hours) / 2
	fableArrivals := demand.fable * supply / holdSimFableBurn / meanHours
	opusArrivals := demand.opus * supply / holdSimOpusBurn / meanHours

	var sessions []*holdSimSession
	var result holdSimResult
	hour := 0
	scheduler := func(model string) Scheduler {
		now := time.Now()
		scores := make([]Score, holdSimAccounts)
		for i, a := range accts {
			left := ((a.rollHour-hour%168)%168 + 168) % 168
			if left == 0 {
				left = 168
			}
			roll := int64(left) * 3600
			scores[i] = fableScore(now, candidates[i].ID, fableMeterWindows(math.Min(a.week, 1)*100, math.Min(a.fable, 1)*100, roll, roll))
		}
		live := map[string]int{}
		for _, s := range sessions {
			if s.account >= 0 {
				live[ScoreKey(account.ProviderClaude, candidates[s.account].ID)]++
			}
		}
		return NewScheduler(scores).ForModel(model).WithLiveSessionCounts(live)
	}
	serves := func(i int, fable bool) bool {
		return accts[i].week < 1 && (!fable || accts[i].fable < 1)
	}
	place := func(s *holdSimSession) {
		model := "claude-opus"
		if s.fable {
			model = "claude-fable"
		}
		s.account = -1
		if picked, err := scheduler(model).Pick(candidates); err == nil && serves(index(picked.ID), s.fable) {
			s.account = index(picked.ID)
		}
	}
	poisson := func(mean float64) int {
		l, k, p := math.Exp(-mean), 0, 1.0
		for {
			if p *= rng.Float64(); p < l {
				return k
			}
			k++
		}
	}
	var weekBurn, weekRoom, fableBurn, fableRoom, strandedSum float64
	for ; hour < holdSimHours; hour++ {
		measuring := hour >= holdSimMeasureFrom
		for i := range accts {
			if hour%168 == accts[i].rollHour {
				if measuring {
					result.fableLost += math.Max(0, 1-accts[i].fable)
					result.weekLost += math.Max(0, 1-accts[i].week)
				}
				accts[i].week, accts[i].fable = 0, 0
			}
		}
		for n := poisson(fableArrivals); n > 0; n-- {
			s := &holdSimSession{fable: true, left: 1 + rng.Intn(hours)}
			sessions = append(sessions, s)
			place(s)
		}
		for n := poisson(opusArrivals); n > 0; n-- {
			s := &holdSimSession{left: 1 + rng.Intn(hours)}
			sessions = append(sessions, s)
			place(s)
		}
		if hold {
			opus := scheduler("claude-opus")
			for _, s := range sessions {
				if s.fable || s.account < 0 || !opus.FableHeld(account.ProviderClaude, candidates[s.account].ID) {
					continue
				}
				picked, err := opus.Pick(candidates)
				if err == nil && index(picked.ID) != s.account && serves(index(picked.ID), false) &&
					!opus.FableHeld(account.ProviderClaude, picked.ID) {
					s.account = index(picked.ID)
					if measuring {
						result.moves++
					}
					opus = scheduler("claude-opus")
				}
			}
		}
		before := append([]holdSimAccount(nil), accts...)
		live := sessions[:0]
		for _, s := range sessions {
			if s.account < 0 || !serves(s.account, s.fable) {
				place(s)
			}
			if s.account >= 0 {
				a := &accts[s.account]
				if s.fable {
					spend := math.Min(holdSimFableBurn, math.Min(1-a.fable, (1-a.week)/kTrue))
					a.fable += spend
					a.week += kTrue * spend
					if measuring {
						result.fableServed += spend
					}
				} else {
					spend := math.Min(holdSimOpusBurn, 1-a.week)
					a.week += spend
					if measuring {
						result.opusWeek += spend
					}
				}
			}
			if s.left--; s.left > 0 {
				live = append(live, s)
			}
		}
		sessions = live
		if measuring {
			for i, b := range before {
				if b.week < 0.995 {
					weekRoom++
					weekBurn += accts[i].week - b.week
				}
				if b.week < 0.995 && b.fable < 0.995 {
					fableRoom++
					fableBurn += accts[i].fable - b.fable
				}
				if accts[i].week >= 0.995 && accts[i].fable <= 0.8 {
					strandedSum++
				}
			}
		}
	}
	weeks := float64(holdSimHours-holdSimMeasureFrom) / 168
	result.fableLost /= weeks
	result.weekLost /= weeks
	result.fableServed /= weeks
	result.opusWeek /= weeks
	result.moves /= weeks
	result.weekPressure = weekBurn / weekRoom * 168
	result.fablePressure = fableBurn / fableRoom * 168
	result.stranded = strandedSum / float64(holdSimHours-holdSimMeasureFrom)
	return result
}

// The hold must cut the Fable lost at the rolls by a fifth or more and leave
// no more week unspent at them than the pool loses without it. Measured: by
// 39% at kTrue 0.52 (4.06 accounts' worth a week to 2.49), with 23 Opus
// sessions moved a week.
func TestTheFableWeekHoldSavesFableInAShortPool(t *testing.T) {
	for _, kTrue := range []float64{0.50, 0.55} {
		var off, on holdSimResult
		const seeds = 3
		for seed := int64(1); seed <= seeds; seed++ {
			off.add(runHoldSim(t, false, kTrue, holdSimCalibrated, seed), seeds)
			on.add(runHoldSim(t, true, kTrue, holdSimCalibrated, seed), seeds)
		}
		t.Logf("kTrue %.2f, per week, in accounts' worth of a meter (24 accounts):\n  off: %s\n  on:  %s", kTrue, off, on)
		if on.fableLost > off.fableLost*0.8 {
			t.Fatalf("kTrue %.2f: the hold left %.2f accounts' worth of Fable unspent at the rolls against %.2f without it; want a fifth less or better", kTrue, on.fableLost, off.fableLost)
		}
		if on.weekLost > off.weekLost+0.05 {
			t.Fatalf("kTrue %.2f: the hold left %.2f of a week unspent at the rolls against %.2f without it", kTrue, on.weekLost, off.weekLost)
		}
	}
}

func (r *holdSimResult) add(o holdSimResult, n int) {
	w := 1 / float64(n)
	r.fableLost += o.fableLost * w
	r.weekLost += o.weekLost * w
	r.fableServed += o.fableServed * w
	r.opusWeek += o.opusWeek * w
	r.moves += o.moves * w
	r.weekPressure += o.weekPressure * w
	r.fablePressure += o.fablePressure * w
	r.stranded += o.stranded * w
}

func (r holdSimResult) String() string {
	return fmt.Sprintf("Fable lost at the rolls %.2f, week lost %.2f, Fable served %.2f, Opus served %.2f week, Opus sessions moved %.1f; pressure week %.2f Fable %.2f; accounts stranded (week spent, 20%%+ Fable left) %.1f",
		r.fableLost, r.weekLost, r.fableServed, r.opusWeek, r.moves, r.weekPressure, r.fablePressure, r.stranded)
}

package selectacct

import (
	"math"
	"math/rand"
	"strconv"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

func burnRef(now time.Time) (*SchedulerRef, *time.Time) {
	clock := now
	ref := NewSchedulerRef(NewScheduler(nil))
	ref.burn.now = func() time.Time { return clock }
	return ref, &clock
}

func reading(id string, measuredAt, resetAt time.Time, remaining float64) Score {
	return Score{
		AccountID: id, Provider: account.ProviderClaude, Fresh: true, MeasuredAt: measuredAt,
		Headroom: remaining, ShortHeadroom: 0.9, ShortWindowSeconds: 5 * 3600, ShortResetAfterSeconds: 3600,
		WeeklyHeadroom: remaining, WeeklyRemaining: remaining, WeeklyResetAt: resetAt,
	}
}

// Twelve sessions spend 0.005 of a week each an hour. A claim gives the week back and keeps the roll, so what was read before it
// is another series. So is what was read before a start, whose sessions nobody has counted: seen live on 2026-12-22 at 06:37Z, when
// the saved reading came first and a session read twice its burn. After it a usage page reads a percent more than a reply. And when
// the sessions begin to spend more, what they spent hours ago is forgotten.
func TestTheBurnIsWhatTheSessionsSpendNow(t *testing.T) {
	start := time.Date(2026, 12, 22, 6, 37, 0, 0, time.UTC)
	key := ScoreKey(account.ProviderClaude, "a")
	for name, left := range map[string][]float64{
		"a claim":  {0.05, 0.03, 0.01, 1, 0.98, 0.96, 0.94, 0.92},
		"a start":  {0.46, 0.39, 0.36, 0.35, 0.33, 0.31},
		"a change": {0.92, 0.915, 0.91, 0.905, 0.90, 0.88, 0.86, 0.84, 0.82, 0.80, 0.78, 0.76, 0.74},
	} {
		ref, clock := burnRef(start)
		for i, remaining := range left {
			*clock = start.Add(time.Duration(i) * 20 * time.Minute)
			if name != "a start" || i > 0 {
				ref.ObserveLiveSessions(map[string]int{key: 12}, *clock)
			}
			ref.Set(NewScheduler([]Score{reading("a", *clock, start.Add(14*time.Hour), remaining)}))
		}
		if got := ref.Burned()[key]; got.Hours == 0 || math.Abs(got.Spent/got.Hours-0.005) > 1e-9 {
			t.Errorf("after %s each of 12 sessions spent 0.005 an hour, and it reads %+v", name, got)
		}
	}
}

// A meter gives whole percents, some minutes late. The usage endpoint rounds them
// and a reply's headers cut them off, so two readings of one meter can be one
// apart. After a reload the sessions are counted again only as their next
// requests come. The pool's figure is near the true one all the same.
func TestTheBurnAfterAStartIsNearTheTrueOne(t *testing.T) {
	const burn, lag, saved, recount = 0.0077, 5 * time.Minute, 6 * time.Minute, 5 * time.Minute
	sessions := []int{18, 16, 9, 6, 4, 3, 2, 1, 1, 0, 0}
	start := time.Date(2026, 12, 22, 7, 16, 0, 0, time.UTC)
	reset := start.Add(90 * time.Hour)
	for draw := range uint64(30) {
		r := rand.New(rand.NewSource(int64(draw)))
		ref, clock := burnRef(start)
		phase, live := make([]float64, len(sessions)), map[string]int{}
		read := func(i int, at time.Duration) Score {
			percent := 100 * (phase[i] + float64(sessions[i])*burn*(at-lag).Hours())
			if r.Intn(4) == 0 {
				percent += 0.5 // the endpoint, once in two minutes
			}
			return reading(strconv.Itoa(i), start.Add(at), reset, 1-math.Floor(percent)/100)
		}
		for i := range sessions {
			phase[i] = 0.2 + r.Float64()/100
			ref.Set(ref.RefreshSeed().WithScore(read(i, -saved)))
		}
		for at := time.Duration(0); at <= 2*time.Hour; at += 30 * time.Second {
			*clock = start.Add(at)
			for i, n := range sessions {
				live[ScoreKey(account.ProviderClaude, strconv.Itoa(i))] = int(math.Round(float64(n) * (1 - math.Exp(-float64(at)/float64(recount)))))
			}
			ref.ObserveLiveSessions(live, *clock)
			for i := range sessions {
				if r.Intn(3) == 0 {
					ref.Set(ref.RefreshSeed().WithScore(read(i, at)))
				}
			}
			var pool budget.Burned
			for _, b := range ref.Burned() {
				pool.Spent, pool.Hours = pool.Spent+b.Spent, pool.Hours+b.Hours
			}
			got := pool.PerSession(budget.ClaudeBurn)
			if pool.Enough() {
				got = pool.Spent / pool.Hours
			}
			if got > 0.010 || at >= time.Hour && math.Abs(got-burn) > 0.15*burn {
				t.Fatalf("draw %d: %s after the start a session reads %.4f, and spends %.4f (%+v)", draw, at, got, burn, pool)
			}
		}
	}
}

// The daemon's scheduled refresh publishes on a way of its own.
func TestTheBurnIsReadOffARefreshThatSucceeded(t *testing.T) {
	t0 := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	ref, clock := burnRef(t0)
	key := ScoreKey(account.ProviderClaude, "a")
	read := func(i int, remaining float64, worked bool) budget.Burned {
		*clock = t0.Add(time.Duration(i) * 15 * time.Minute)
		ref.ObserveLiveSessions(map[string]int{key: 2}, *clock)
		publishRefresh(t, ref, NewScheduler([]Score{reading("a", *clock, t0.Add(9*time.Hour), remaining)}), worked)
		return ref.Burned()[key]
	}
	var got budget.Burned
	for i, remaining := range []float64{0.63, 0.62, 0.61, 0.60, 0.59} {
		got = read(i, remaining, true)
	}
	if math.Abs(got.Spent/got.Hours-0.02) > 1e-9 {
		t.Fatalf("two sessions spent 0.04 of a week an hour, and it reads %+v", got)
	}
	if after := read(5, 0.20, false); after != got {
		t.Errorf("a refresh that failed moved it from %+v to %+v", got, after)
	}
}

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

// A claim gives the week back and keeps the roll. The readings after it are a
// new series, and not hours in which the sessions spent nothing.
func TestTheBurnStartsAgainAtAClaim(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	reset := t0.Add(14 * time.Hour)
	ref, clock := burnRef(t0)
	key := ScoreKey(account.ProviderClaude, "a")
	for i, remaining := range []float64{0.05, 0.03, 0.01, 1, 0.98, 0.96, 0.94, 0.92} {
		*clock = t0.Add(time.Duration(i) * 20 * time.Minute)
		ref.ObserveLiveSessions(map[string]int{key: 12}, *clock)
		ref.Set(NewScheduler([]Score{reading("a", *clock, reset, remaining)}))
	}
	if got := ref.Burned()[key]; got.Hours == 0 || math.Abs(got.Spent/got.Hours-0.005) > 1e-9 {
		t.Errorf("since the claim each of 12 sessions spent 0.005 an hour, and it reads %+v", got)
	}
}

// Seen live on 2026-12-22 at 06:37Z: the first reading after a start was the
// saved one from before it, so what had been spent since then counted as spent by
// sessions that had run for no time, and a session read twice its burn.
func TestAReadingFromBeforeTheStartIsNoBurn(t *testing.T) {
	start := time.Date(2026, 12, 22, 6, 37, 0, 0, time.UTC)
	reset := start.Add(9 * time.Hour)
	ref, clock := burnRef(start)
	key := ScoreKey(account.ProviderClaude, "a")
	see := func(at time.Duration, remaining float64) {
		ref.Set(NewScheduler([]Score{reading("a", start.Add(at), reset, remaining)}))
	}
	see(-4*time.Minute, 0.46)
	ref.ObserveLiveSessions(map[string]int{key: 12}, start)
	for at, remaining := time.Duration(0), 0.43; at <= time.Hour; at, remaining = at+10*time.Minute, remaining-0.01 {
		*clock = start.Add(at)
		ref.ObserveLiveSessions(map[string]int{key: 12}, *clock)
		see(at, remaining)
	}
	if got := ref.Burned()[key]; got.Hours == 0 || math.Abs(got.Spent/got.Hours-0.005) > 1e-9 {
		t.Errorf("since the start each of 12 sessions spent 0.005 an hour, and it reads %+v", got)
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

// Fast mode, or a few heavy sessions, raise what a session spends. The measure
// follows by half in an hour and wholly in two.
func TestTheBurnFollowsAChangeWithinTwoHours(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	ref, clock := burnRef(t0)
	key, used := ScoreKey(account.ProviderClaude, "a"), 0.0
	after := map[time.Duration]float64{}
	const step = 10 * time.Minute
	for at := time.Duration(0); at <= 4*time.Hour; at += step {
		*clock = t0.Add(at)
		ref.ObserveLiveSessions(map[string]int{key: 15}, *clock)
		ref.Set(NewScheduler([]Score{reading("a", *clock, t0.Add(100*time.Hour), 1-used)}))
		if got := ref.Burned()[key]; got.Hours > 0 {
			after[at-2*time.Hour] = got.Spent / got.Hours
		}
		burn := 0.004
		if at >= 2*time.Hour {
			burn = 0.01
		}
		used += burn * 15 * step.Hours()
	}
	for hours, want := range map[time.Duration]float64{0: 0.004, time.Hour: 0.007, 2 * time.Hour: 0.01} {
		if got := after[hours]; math.Abs(got-want) > 0.0007 {
			t.Errorf("%s after the change it reads %.4f, want %.4f", hours, got, want)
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

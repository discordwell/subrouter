package poolsim

import (
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

func ordinary(t *testing.T, name string) OrdinaryPool {
	t.Helper()
	for _, o := range OrdinaryPools {
		if o.Name == name {
			return o
		}
	}
	t.Fatalf("no ordinary pool named %q", name)
	return OrdinaryPool{}
}

func TestOrdinaryWeeksKeepTheirBooks(t *testing.T) {
	surprises := slices.Sorted(maps.Keys(Surprises))
	for i, o := range OrdinaryPools {
		surprise := surprises[i%len(surprises)]
		sc := o.Draw(Uses["heavy"], true, surprise, 1, 0)
		tally, best := play(t, sc, NewBudget())[o.Provider], Best(sc)[o.Provider]
		if tally.Served == 0 || tally.Served > best.Served+1e-6 {
			t.Errorf("%s, %q: served %.3f weeks of a possible %.3f", o.Name, surprise, tally.Served, best.Served)
		}
	}
}

// Every policy must play the same weeks, and a surprise must be the only thing
// that differs from the weeks without it.
func TestADrawIsTheSameForEveryPolicyAndSurprise(t *testing.T) {
	o := ordinary(t, "3 Max 5x")
	asked := func(sc Scenario) (out float64) {
		for _, s := range sc.sessions() {
			out += s.Rate * s.Length.Hours() * float64(s.Start.Sub(sc.Start)/time.Hour+1)
		}
		return out
	}
	plain := o.Draw(1, false, "", 4, 2)
	for surprise := range Surprises {
		sc := o.Draw(1, false, surprise, 4, 2)
		if asked(sc) != asked(plain) || sc.Accounts[1].Meters[0] != plain.Accounts[1].Meters[0] {
			t.Errorf("%q changes the weeks it happens in", surprise)
		}
	}
	if asked(o.Draw(1, false, "", 4, 3)) == asked(plain) {
		t.Error("two draws are the same weeks")
	}
}

func TestPaceMakesFewerAndFasterSessionsOfTheSameDemand(t *testing.T) {
	sc := small(1, 1, 100)
	sc.Demand = Curve{Opus: repeat(0.1, 168)}
	total := func(sc Scenario) (rate, sum float64, n int) {
		sessions := sc.sessions()
		for _, s := range sessions {
			rate += s.Rate / float64(len(sessions))
			sum += s.Rate * s.Length.Hours()
		}
		return rate, sum, len(sessions)
	}
	rate, sum, n := total(sc)
	sc.Pace = 5
	fast, fastSum, fewer := total(sc)
	if math.Abs(fast/rate-5) > 1 || math.Abs(fastSum/sum-1) > 0.1 || float64(fewer) > float64(n)/3 {
		t.Errorf("at five times the pace, %d sessions at %.4f for %.1f weeks became %d at %.4f for %.1f", n, rate, sum, fewer, fast, fastSum)
	}
}

// With nothing set the daemon only logs the claims it would make.
func TestANewInstallClaimsNothing(t *testing.T) {
	sc := ordinary(t, "2 Max 5x").Draw(Uses["heavy"], true, "", 1, 0)
	if installed := play(t, sc, NewInstalled())[claude]; installed.Claims != 0 || installed.Expired != 2 {
		t.Errorf("a new install claimed %d resets and let %d lapse", installed.Claims, installed.Expired)
	}
	if today := play(t, sc, NewToday())[claude]; today.Claims != 2 {
		t.Errorf("with claims on the router made %d of 2", today.Claims)
	}
}

func TestADeadLoginIsLeftAtOnce(t *testing.T) {
	sc := small(2, 1, 160)
	sc.Demand = Curve{Opus: repeat(0.03, 48)}
	sc.Events = []Event{{10 * time.Hour, loginDies(0, 24*time.Hour)}}
	r := newRun(sc, NewInstalled())
	spent := 0.0
	for tick := range sc.ticks() {
		if err := r.tick(tick); err != nil {
			t.Fatal(err)
		}
		switch at := time.Duration(tick) * step; at {
		case 10*time.Hour - step:
			spent = r.accounts[0].Week().Used
		case 33 * time.Hour:
			if used := r.accounts[0].Week().Used; used != spent {
				t.Errorf("a refused login went on spending, from %.3f to %.3f of its week", spent, used)
			}
		}
	}
	tallies, err := r.close()
	if err != nil {
		t.Fatal(err)
	}
	if tally := tallies[accounts.ProviderClaude]; tally.Refused > 1e-9 {
		t.Errorf("%.3f weeks were refused while the other account had room", tally.Refused)
	}
}

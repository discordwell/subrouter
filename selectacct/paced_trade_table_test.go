package selectacct

import (
	"math"
	"testing"
)

type pacedSimVariant struct {
	name  string
	on    bool
	round func(float64) float64
	// measuredFrom is when the emulated tracker replaces the default burn with
	// the cell's true one, in sim seconds; 0 holds the default all drain.
	measuredFrom float64
}

var pacedSimVariants = []pacedSimVariant{
	{"A off", false, math.Ceil, 0},
	{"B dflt ceil", true, math.Ceil, 0},
	{"C dflt near", true, math.Round, 0},
	{"D dflt floor", true, math.Floor, 0},
	{"E meas ceil", true, math.Ceil, 1800},
	{"F meas near", true, math.Round, 1800},
}

type pacedSimRow struct {
	forced, forfeit, burnPerLive float64 // per drain; forfeit as a fraction of the week
	weekly, short, raised        float64 // forced off a weekly / 5h wall per drain; share of D1 samples raised
	forcedLo, forcedHi           float64 // per-seed range of forced per drain
	// Per seed, per drain: the same seed is the same workload in every
	// variant, so the table pairs variants seed by seed.
	seedForced, seedForfeit []float64
}

// The table-only rows, scenario -1 and -2, reconstruct the 11/20 roll behind
// PATCHES §72, an account rolling with 17% of its week unspent while the
// taper held it at 3. Its start is a guess. s6a, 35% left 3 h out with its
// 5h window 20% used and resetting in 2 h, forfeits about 17 points under the
// taper, but at the central rates no allowance can spend it: a 5h window is
// a sixth of the week. s6b, 17% left 2 h out on a fresh 5h window, is the
// case the time-left raise is for.
var pacedSimTimeLeftNames = []string{"s6a 17% at roll, 5h-bound", "s6b 17% 2h out, fresh 5h"}

func pacedSimTimeLeftCase(sc int, seed int64) []*endgameSimAcct {
	d1 := endgameSimAccount("d1", 0.35, 0, 3, 0.2, 2, 0, true)
	if sc == -2 {
		d1 = endgameSimAccount("d1", 0.17, 0, 2, 0, 3, 0, true)
	}
	return append([]*endgameSimAcct{d1}, endgameSimAccounts(0, seed)[1:]...)
}

func pacedSimRowName(sc int) string {
	if sc < 0 {
		return pacedSimTimeLeftNames[-sc-1]
	}
	return endgameSimScenarios[sc]
}

func pacedSimRun(t *testing.T, v pacedSimVariant, sc int, cell endgameSimCell, measuredInputs, release bool, seeds int) pacedSimRow {
	t.Helper()
	setPacedAllowanceForTest(t, v.on)
	prevRound := roundNeededSessions
	roundNeededSessions = v.round
	defer func() { roundNeededSessions = prevRound }()
	var rs []endgameSimRun
	row := pacedSimRow{forcedLo: math.Inf(1), forcedHi: math.Inf(-1)}
	var live, burned, drains, weekly, short, raised, samples float64
	for seed := int64(1); seed <= int64(seeds); seed++ {
		var accts []*endgameSimAcct
		if sc < 0 {
			accts = pacedSimTimeLeftCase(sc, seed)
		} else {
			accts = endgameSimAccounts(sc, seed)
		}
		if v.measuredFrom > 0 {
			for _, a := range accts {
				if a.draining {
					a.measuredBurn, a.measuredFrom = cell.rW, v.measuredFrom
				}
			}
		}
		r := endgameSimulate(measuredInputs, release, cell, accts, endgameSimWorkload(seed, accts[0].roll+endgameSimPostRoll))
		rs = append(rs, r)
		perDrain := r.forced / float64(r.drains)
		row.seedForced, row.seedForfeit = append(row.seedForced, perDrain), append(row.seedForfeit, r.forfeit/float64(r.drains))
		row.forcedLo, row.forcedHi = math.Min(row.forcedLo, perDrain), math.Max(row.forcedHi, perDrain)
		live, burned = live+r.d1LiveHours, burned+r.d1Burned
		drains, weekly, short = drains+float64(r.drains), weekly+float64(r.forcedWeekly), short+float64(r.forced5h)
		raised, samples = raised+float64(r.pacedSamples), samples+float64(r.samples)
	}
	row.forced = endgameSimMean(rs, true, func(r endgameSimRun) float64 { return r.forced })
	row.forfeit = endgameSimMean(rs, true, func(r endgameSimRun) float64 { return r.forfeit })
	row.burnPerLive = burned / live
	row.weekly, row.short, row.raised = weekly/drains, short/drains, raised/math.Max(samples, 1)
	return row
}

// PATCHES §72 exists to spend what the taper carries to the roll. On the sim's
// rows where the taper forfeits with a 5h window that can take more sessions,
// the shipped allowance (ceil) forfeits at least a third less, whether the
// default burn holds all drain or the tracker measures the true one after 30
// minutes. When written it forfeited 47% less on s6b, where the 5h brake takes
// over once the raise has burned the 5h window down, and 94-100% less on the
// others. s5 has no 5h meter, so only a measured burn raises it. Forced moves
// are logged, not bounded: that trade is the owner's call.
func TestThePacedAllowanceSpendsWhatTheTaperForfeits(t *testing.T) {
	const s1b, s5, timeLeft = 1, 3, -2
	central := endgameSimCell{0.12, 0.02}
	legacy, unmeasured, measured := pacedSimVariants[0], pacedSimVariants[1], pacedSimVariants[4]
	for _, sc := range []int{s1b, s5, timeLeft} {
		name := pacedSimRowName(sc)
		off := pacedSimRun(t, legacy, sc, central, true, true, endgameSimSeeds)
		if off.forfeit < 0.005 {
			t.Fatalf("calibration: %s forfeits %.2f points under the taper; the row tests nothing", name, off.forfeit*100)
		}
		for _, v := range []pacedSimVariant{unmeasured, measured} {
			on := pacedSimRun(t, v, sc, central, true, true, endgameSimSeeds)
			t.Logf("%-26s %s: forfeit %.2f -> %.2f points, forced %.2f -> %.2f per drain", name, v.name, off.forfeit*100, on.forfeit*100, off.forced, on.forced)
			if sc == s5 && v.measuredFrom == 0 {
				if on.forfeit != off.forfeit || on.forced != off.forced {
					t.Errorf("%s, never measured: forfeit %.4f forced %.2f, want the taper's %.4f and %.2f, since a guessed burn does not raise an account with no 5h meter",
						name, on.forfeit, on.forced, off.forfeit, off.forced)
				}
				continue
			}
			if on.forfeit > off.forfeit*2/3 {
				t.Errorf("%s, %s: forfeit at the roll %.2f points, want at most two thirds of the taper's %.2f", name, v.name, on.forfeit*100, off.forfeit*100)
			}
		}
	}
}

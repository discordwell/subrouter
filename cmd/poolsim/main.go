// Command poolsim plays the routing policies of internal/poolsim through its
// scenarios and prints what became of the demand.
//
//	go run ./cmd/poolsim
//	go run ./cmd/poolsim -scenario 'live|ramp' -policy today -seeds 6
//	go run ./cmd/poolsim -games 200
package main

import (
	"cmp"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"text/tabwriter"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/poolsim"
)

var providers = []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex}

func main() {
	// A run keeps little and allocates a lot: collect less often.
	debug.SetGCPercent(400)
	scenarios := flag.String("scenario", "", "play the scenarios whose name matches this expression (default all)")
	policies := flag.String("policy", "", "play the policies whose name matches this expression (default all)")
	seed := flag.Uint64("seed", 0, "draw other sessions for the same demand, or other games")
	seeds := flag.Int("seeds", 1, "average over this many draws, from -seed on")
	games := flag.Int("games", 0, "play this many made-up weeks instead of the scenarios")
	each := flag.Bool("each", false, "with -games, print every game too")
	flag.Parse()
	names, err := matching(*policies)
	if err == nil && *games > 0 {
		err = playGames(os.Stdout, poolsim.Games(*games, *seed), names, *each)
	} else if err == nil {
		err = run(os.Stdout, *scenarios, names, *seed, *seeds)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "poolsim:", err)
		os.Exit(1)
	}
}

// matching is the policies whose name matches, today's router first.
func matching(expression string) ([]string, error) {
	want, err := regexp.Compile(expression)
	if err != nil {
		return nil, err
	}
	var names []string
	for name := range poolsim.Policies {
		if want.MatchString(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no policy matches")
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(first(b == "today")-first(a == "today"), cmp.Compare(a, b))
	})
	return names, nil
}

func first(yes bool) int {
	if yes {
		return 1
	}
	return 0
}

// row is one policy in one scenario, by draw.
type row struct {
	scenario poolsim.Scenario
	policy   string
	draws    []draw
}

type draw struct {
	tallies map[accounts.Provider]*poolsim.Tally
	best    map[accounts.Provider]poolsim.Bound
	err     error
}

// lost is the budget a policy ends short of the best possible, as work it
// refused or as weeks it no longer holds.
func (d draw) lost(p accounts.Provider) float64 {
	return d.best[p].Served + d.best[p].AtEnd - d.tallies[p].Served - d.tallies[p].AtEnd
}

func run(out io.Writer, scenarios string, names []string, seed uint64, seeds int) error {
	want, err := regexp.Compile(scenarios)
	if err != nil {
		return err
	}
	var rows []*row
	for _, sc := range poolsim.Scenarios() {
		if want.MatchString(sc.Name) {
			for _, name := range names {
				rows = append(rows, &row{scenario: sc, policy: name, draws: make([]draw, seeds)})
			}
		}
	}
	if len(rows) == 0 {
		return fmt.Errorf("no scenario matches")
	}
	if err := play(rows, seed); err != nil {
		return err
	}
	for _, provider := range providers {
		table(out, provider, rows)
	}
	fmt.Fprintln(out, "Scenarios:")
	for i, r := range rows {
		if r.scenario.About != "" && (i == 0 || rows[i-1].scenario.Name != r.scenario.Name) {
			fmt.Fprintf(out, "  %s: %s\n", r.scenario.Name, r.scenario.About)
		}
	}
	return nil
}

func play(rows []*row, seed uint64) error {
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.NumCPU())
	for _, r := range rows {
		for i := range r.draws {
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				sc := r.scenario
				sc.Seed += seed + uint64(i)
				r.draws[i] = playOne(sc, r.policy)
			})
		}
	}
	wg.Wait()
	for _, r := range rows {
		for _, d := range r.draws {
			if d.err != nil {
				return fmt.Errorf("%s, %s: %w", r.scenario.Name, r.policy, d.err)
			}
		}
	}
	return nil
}

func playOne(sc poolsim.Scenario, policy string) draw {
	d := draw{best: poolsim.Best(sc)}
	d.tallies, d.err = poolsim.Play(sc, poolsim.Policies[policy]())
	for provider, t := range d.tallies {
		if t.Served > d.best[provider].Served+1e-6 {
			d.err = fmt.Errorf("%s served %.6f weeks, above the upper bound of %.6f", provider, t.Served, d.best[provider].Served)
		}
	}
	return d
}

// column is a figure of the table: its mean over a row's draws is printed.
type column struct {
	name, format string
	value        func(t *poolsim.Tally, best poolsim.Bound) float64
}

var columns = []column{
	{"asked", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.Asked }},
	{"served", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.Served }},
	{"refused", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.Refused }},
	{"of best", "%.1f%%", func(t *poolsim.Tally, best poolsim.Bound) float64 { return 100 * t.Served / best.Served }},
	{"Fable asked", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.FableAsked }},
	{"served", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.Fable }},
	{"moves", "%.0f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return float64(t.Moves) }},
	{"rebuilt", "%.2f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.Rebuilt }},
	{"claimed", "%.0f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return float64(t.Claims) }},
	{"gave back", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.GivenBack }},
	{"expired", "%.0f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return float64(t.Expired) }},
	{"worth", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.ExpiredWorth }},
	{"lost at rolls", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.Lost }},
	{"rolls", "%.0f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return float64(t.Rolls) }},
	{"empty before, h", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.Dry / max(1, float64(t.Rolls)) }},
	{"after expiry", "%.0f%%", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return 100 * t.AfterExpiry }},
	{"at end", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.AtEnd }},
	{"of best", "%.1f", func(_ *poolsim.Tally, best poolsim.Bound) float64 { return best.AtEnd }},
	{"earned", "%.1f", func(t *poolsim.Tally, _ poolsim.Bound) float64 { return t.Earned }},
	{"lost in all", "%.1f", func(t *poolsim.Tally, best poolsim.Bound) float64 {
		return best.Served + best.AtEnd - t.Served - t.AtEnd
	}},
}

func table(out io.Writer, provider accounts.Provider, rows []*row) {
	unit := map[accounts.Provider]string{accounts.ProviderClaude: "Claude, in Max 20x weeks", accounts.ProviderCodex: "Codex, in Plus weeks"}
	fmt.Fprintln(out, unit[provider])
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprint(w, "scenario\tpolicy\t")
	for _, c := range columns {
		fmt.Fprint(w, c.name, "\t")
	}
	fmt.Fprintln(w)
	for _, r := range rows {
		if r.draws[0].tallies[provider] == nil {
			continue
		}
		fmt.Fprintf(w, "%s\t%s\t", r.scenario.Name, r.policy)
		for _, c := range columns {
			sum := 0.0
			for _, d := range r.draws {
				sum += c.value(d.tallies[provider], d.best[provider])
			}
			if math.IsNaN(sum) {
				fmt.Fprint(w, "-\t")
				continue
			}
			fmt.Fprintf(w, c.format+"\t", sum/float64(len(r.draws)))
		}
		fmt.Fprintln(w)
	}
	w.Flush()
	fmt.Fprintln(out)
}

// playGames prints how far each policy ends short of the best possible over
// many weeks, in percent of a week of the whole pool, so that pools of every
// size count alike.
func playGames(out io.Writer, games []poolsim.Scenario, names []string, each bool) error {
	byPolicy := make([][]*row, len(names))
	var all []*row
	for n, name := range names {
		for _, sc := range games {
			r := &row{scenario: sc, policy: name, draws: make([]draw, 1)}
			byPolicy[n], all = append(byPolicy[n], r), append(all, r)
		}
	}
	if err := play(all, 0); err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	for _, provider := range providers {
		fmt.Fprintf(w, "%s\tlost\trefused\tmoves\tlost, 9 of 10 under\tlost, worst\tbetter than %s\tworse\tworst against it\t\n", provider, names[0])
		for n, name := range names {
			s := standingOf(byPolicy[n], byPolicy[0], provider)
			fmt.Fprintf(w, "%s\t%.1f%%\t%.1f%%\t%.0f\t%.0f%%\t%.0f%%\t%d\t%d\t%+.0f\t\n",
				name, s.lost, s.refused, s.moves, s.mostlyUnder, s.worst, s.better, s.worse, s.worstAgainst)
		}
	}
	w.Flush()
	if each {
		eachGame(out, byPolicy)
	}
	return nil
}

// standing is how a policy did over many games. Lost and refused are in percent
// of a week of the game's whole pool.
type standing struct {
	lost, refused, moves float64
	// mostlyUnder is what nine games of ten lost less than.
	mostlyUnder, worst float64
	// better and worse count the games it ended a point or more, about one
	// session, away from the policy it is held against.
	better, worse int
	worstAgainst  float64
}

func standingOf(rows, against []*row, provider accounts.Provider) standing {
	s := standing{worstAgainst: math.Inf(-1)}
	var lost []float64
	count := float64(len(rows))
	for i, r := range rows {
		size := 0.0
		for _, a := range r.scenario.Accounts {
			if a.Provider == provider {
				size += a.Week().Size
			}
		}
		d := r.draws[0]
		share := 100 * d.lost(provider) / size
		by := share - 100*against[i].draws[0].lost(provider)/size
		switch {
		case by < -1:
			s.better++
		case by > 1:
			s.worse++
		}
		lost = append(lost, share)
		s.worstAgainst = max(s.worstAgainst, by)
		s.lost += share / count
		s.refused += 100 * (d.best[provider].Served - d.tallies[provider].Served) / size / count
		s.moves += float64(d.tallies[provider].Moves) / count
	}
	slices.Sort(lost)
	s.mostlyUnder, s.worst = lost[len(lost)*9/10], lost[len(lost)-1]
	return s
}

func eachGame(out io.Writer, byPolicy [][]*row) {
	for i, r := range byPolicy[0] {
		fmt.Fprintf(out, "%s: %s\n", r.scenario.Name, r.scenario.About)
		for _, rows := range byPolicy {
			d := rows[i].draws[0]
			fmt.Fprintf(out, "  %s:", rows[i].policy)
			for _, provider := range providers {
				t := d.tallies[provider]
				fmt.Fprintf(out, " %s lost %.2f weeks, refused %.2f, moved %d, claimed %d;", provider, d.lost(provider), t.Refused, t.Moves, t.Claims)
			}
			fmt.Fprintln(out)
		}
	}
}

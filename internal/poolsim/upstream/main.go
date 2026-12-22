// Command upstream plays upstream subrouter (manaflow-ai/subrouter) beside this
// fork, through the weeks of ordinary people's pools and through the scenarios of
// the fork owner's.
//
//	cd internal/poolsim/upstream
//	go run . -saved no -seeds 8                       # ordinary pools, 40 draws each
//	go run . -saved yes -seeds 4                      # the same with a saved reset each
//	go run . -saved no -surprise . -use 'steady|heavy' -seeds 6
//	go run . -owner 'live|ramp' -draws 3              # the owner's pool
//	go run . -owner 'live|ramp' -draws 3 -saved no    # without its saved resets
//
// The first takes about ten minutes of one core. Play it in pieces with -seed,
// -use and -pool, add each to one file with -save, and print them with -from.
//
// It is a module of its own, so the fork's builds never fetch upstream.
package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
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

// policies are the routers compared. The first is what the others are held
// against.
var policies = []struct {
	name string
	new  func() poolsim.Policy
}{
	{"upstream", func() poolsim.Policy { return NewUpstream() }},
	{"upstream, spends", func() poolsim.Policy { u := NewUpstream(); u.Spends = true; return u }},
	{"fork, installed", func() poolsim.Policy { return poolsim.NewInstalled() }},
	{"fork, claims", func() poolsim.Policy { return poolsim.NewToday() }},
	{"fork, budget", func() poolsim.Policy { return poolsim.NewBudget() }},
	{"fork, budget in the router", func() poolsim.Policy { return poolsim.NewRouter() }},
}

// Result is one policy in one draw. Budgets are shares of the pool's week.
type Result struct {
	// Kind is the pools the result is averaged with, "" when it stands alone.
	Kind, Group, Policy string
	Provider            accounts.Provider
	Draw                int
	Weeks               float64
	Asked, Served, Best, Lost, Rebuilt, Lapsed,
	// Short is what it ends behind the best possible, as work refused or as
	// budget it no longer holds.
	Short float64
	Moves, Claims, Expired int
	// NoRoom counts the steps in which it found no account for a model, and
	// Turned those of them in which an account had room by its reading.
	NoRoom, Turned int
}

// watched counts how a policy turns work away.
type watched struct {
	poolsim.Policy
	noRoom, turned int
}

func (w *watched) Place(p *poolsim.Pool, model string) string {
	id := w.Policy.Place(p, model)
	if id == "" {
		w.noRoom++
		if slices.ContainsFunc(p.Accounts, func(a *poolsim.Reading) bool {
			return a.Provider == poolsim.ProviderOf(model) && !a.Down && a.Room(model, p.Now) > 0
		}) {
			w.turned++
		}
	}
	return id
}

func (w *watched) Observe(p *poolsim.Pool) {
	if o, ok := w.Policy.(poolsim.Observer); ok {
		o.Observe(p)
	}
}

func (w *watched) Forget() {
	if f, ok := w.Policy.(poolsim.Forgetter); ok {
		f.Forget()
	}
}

type game struct {
	kind, group string
	draw        int
	scenario    poolsim.Scenario
}

func main() {
	debug.SetGCPercent(400)
	pools := flag.String("pool", "", "play the ordinary pools whose name matches this expression")
	uses := flag.String("use", "", "play the uses whose name matches (light, steady, heavy)")
	saved := flag.String("saved", "", "with saved resets: yes, no, or both by default; with -owner, no takes them away")
	surprise := flag.String("surprise", "^$", "play the surprises whose name matches; the default is none, and . is each")
	owner := flag.String("owner", "", "play the owner's scenarios whose name matches, instead of ordinary pools")
	only := flag.String("policy", "", "play the policies whose name matches, and upstream")
	draws := flag.Int("draws", 5, "draws for each row and seed")
	seed := flag.Uint64("seed", 0, "the first seed: another draws other weeks")
	seeds := flag.Int("seeds", 1, "how many seeds to draw from")
	save := flag.String("save", "", "add the results to this file, as JSON lines")
	from := flag.String("from", "", "print the results of this file and play nothing")
	flag.Parse()
	var results []Result
	var err error
	if *from != "" {
		results, err = load(*from)
	} else {
		var games []game
		for i := range *seeds {
			if *owner != "" {
				games = append(games, ownerGames(*owner, *saved != "no", *draws, *seed+uint64(i))...)
			} else {
				games = append(games, ordinaryGames(*pools, *uses, *saved, *surprise, *draws, *seed+uint64(i))...)
			}
		}
		results, err = play(games, regexp.MustCompile(*only))
	}
	if err == nil && *save != "" {
		err = write(*save, results)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "upstream:", err)
		os.Exit(1)
	}
	if kinds := slices.DeleteFunc(slices.Clone(results), func(r Result) bool { return r.Kind == "" }); len(kinds) > 0 {
		table(os.Stdout, kinds, func(r Result) string { return r.Kind })
		fmt.Println()
	}
	table(os.Stdout, results, func(r Result) string { return r.Group })
}

func ordinaryGames(pools, uses, saved, surprise string, draws int, seed uint64) []game {
	pool, use, sudden := regexp.MustCompile(pools), regexp.MustCompile(uses), regexp.MustCompile(surprise)
	var out []game
	for _, o := range poolsim.OrdinaryPools {
		for _, name := range []string{"light", "steady", "heavy"} {
			for _, held := range []bool{false, true} {
				for _, what := range slices.Sorted(maps.Keys(poolsim.Surprises)) {
					if !pool.MatchString(o.Name) || !use.MatchString(name) || !sudden.MatchString(what) || saved == "yes" && !held || saved == "no" && held {
						continue
					}
					kind := "one account"
					if len(o.Sizes) > 1 {
						kind = "2 to 5 accounts"
					}
					week := ", " + name
					if held {
						week += ", saved reset"
					}
					if what != "" {
						week += ", " + what
					}
					for i := range draws {
						out = append(out, game{kind + week, o.Name + week, int(seed)*draws + i, o.Draw(poolsim.Uses[name], held, what, seed, i)})
					}
				}
			}
		}
	}
	return out
}

// ownerGames are the owner's scenarios, without the resets their accounts hold
// when saved is false.
func ownerGames(want string, saved bool, draws int, seed uint64) []game {
	match := regexp.MustCompile(want)
	var out []game
	for _, sc := range poolsim.Scenarios() {
		if match.MatchString(sc.Name) {
			if !saved {
				sc.Name += ", no resets"
				sc.Accounts = slices.Clone(sc.Accounts)
				for i := range sc.Accounts {
					sc.Accounts[i].Resets = nil
				}
			}
			for i := range draws {
				own := sc
				own.Seed += seed + uint64(i)
				out = append(out, game{"", sc.Name, int(seed)*draws + i, own})
			}
		}
	}
	return out
}

func play(games []game, only *regexp.Regexp) ([]Result, error) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.NumCPU())
	results, errs := make([][]Result, len(games)), make([]error, len(games))
	for i, g := range games {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			best := poolsim.Best(g.scenario)
			for k, p := range policies {
				if k > 0 && !only.MatchString(p.name) || idle(g, p.name) {
					continue
				}
				policy := &watched{Policy: p.new()}
				tallies, err := poolsim.Play(g.scenario, policy)
				if err != nil {
					errs[i] = fmt.Errorf("%s, draw %d, %s: %w", g.group, g.draw, p.name, err)
					return
				}
				for provider, t := range tallies {
					if t.Served > best[provider].Served+1e-6 {
						errs[i] = fmt.Errorf("%s, draw %d, %s: served more than was possible", g.group, g.draw, p.name)
					}
					r := resultOf(g, p.name, provider, t, best[provider])
					r.NoRoom, r.Turned = policy.noRoom, policy.turned
					results[i] = append(results[i], r)
				}
			}
		})
	}
	wg.Wait()
	return slices.Concat(results...), cmp.Or(errs...)
}

// idle is whether a policy would play g as the one before it does: only a saved
// reset tells "fork, claims" from "fork, installed", and only a Codex one tells
// "upstream, spends" from "upstream".
func idle(g game, policy string) bool {
	holds := func(want accounts.Provider) bool {
		return slices.ContainsFunc(g.scenario.Accounts, func(a poolsim.Account) bool {
			return len(a.Resets) > 0 && (want == "" || a.Provider == want)
		})
	}
	switch policy {
	case "fork, claims":
		return !holds("")
	case "upstream, spends":
		return !holds(accounts.ProviderCodex)
	}
	return false
}

func resultOf(g game, policy string, provider accounts.Provider, t *poolsim.Tally, best poolsim.Bound) Result {
	size := 0.0
	for _, a := range g.scenario.Accounts {
		if a.Provider == provider {
			size += a.Week().Size
		}
	}
	return Result{Kind: g.kind, Group: g.group, Policy: policy, Provider: provider, Draw: g.draw, Weeks: g.scenario.Length.Hours() / 168,
		Asked: t.Asked / size, Served: t.Served / size, Best: best.Served / size, Lost: t.Lost / size, Rebuilt: t.Rebuilt / size, Lapsed: t.ExpiredWorth / size,
		Short: (best.Served + best.AtEnd - t.Served - t.AtEnd) / size, Moves: t.Moves, Claims: t.Claims, Expired: t.Expired}
}

func write(path string, results []Result) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, r := range results {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return f.Close()
}

func load(path string) ([]Result, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Result
	for dec := json.NewDecoder(f); ; {
		var r Result
		if err := dec.Decode(&r); err == io.EOF {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
}

// column is a figure of the table: its mean over a row's draws is printed.
type column struct {
	name, format string
	value        func(r Result) float64
}

var columns = []column{
	{"served", "%.1f%%", func(r Result) float64 { return 100 * r.Served / r.Asked }},
	{"of best", "%.1f%%", func(r Result) float64 { return 100 * r.Served / r.Best }},
	{"refused", "%.1f%%", refused},
	{"with room", "%.0f%%", func(r Result) float64 { return 100 * float64(r.Turned) / float64(max(1, r.NoRoom)) }},
	{"lost at rolls", "%.1f%%", lost},
	{"moves/wk", "%.1f", func(r Result) float64 { return float64(r.Moves) / r.Weeks }},
	{"rebuilt", "%.2f%%", func(r Result) float64 { return 100 * r.Rebuilt / r.Asked }},
	{"claims", "%.1f", func(r Result) float64 { return float64(r.Claims) }},
	{"lapsed worth", "%.1f%%", func(r Result) float64 { return 100 * r.Lapsed }},
	{"short", "%.1f%%", short},
}

func refused(r Result) float64 { return max(0, 100*(r.Asked-r.Served)/r.Asked) }
func lost(r Result) float64    { return 100 * r.Lost / r.Weeks }
func short(r Result) float64   { return 100 * r.Short / r.Weeks }

// table prints a row for each group of results and policy. Pools of one group
// are averaged draw by draw, since they share the draw's weeks. The last columns
// hold a policy against upstream in the same draws: the mean difference, its
// standard error, and a star when it is over two of them.
func table(out io.Writer, results []Result, group func(Result) string) {
	type key struct {
		group    string
		provider accounts.Provider
		policy   string
	}
	draws, order := map[key]map[int][]Result{}, []key{}
	for _, r := range results {
		k := key{group(r), r.Provider, r.Policy}
		if draws[k] == nil {
			draws[k] = map[int][]Result{}
			order = append(order, k)
		}
		draws[k][r.Draw] = append(draws[k][r.Draw], r)
	}
	// series is a figure by draw, less upstream's in the same draw when against.
	series := func(k key, value func(Result) float64, against bool) []float64 {
		base := draws[key{k.group, k.provider, policies[0].name}]
		var out []float64
		for _, draw := range slices.Sorted(maps.Keys(draws[k])) {
			x := mean(draws[k][draw], value)
			if against {
				x -= mean(base[draw], value)
			}
			out = append(out, x)
		}
		return out
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprint(w, "pool\tprovider\tpolicy\tdraws\t")
	for _, c := range columns {
		fmt.Fprint(w, c.name, "\t")
	}
	fmt.Fprintln(w, "refused, against upstream\tlost, against upstream\tshort, against upstream\t")
	for _, k := range order {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t", k.group, k.provider, k.policy, len(draws[k]))
		for _, c := range columns {
			fmt.Fprintf(w, c.format+"\t", mean(series(k, c.value, false), itself))
		}
		for _, value := range []func(Result) float64{refused, lost, short} {
			if k.policy == policies[0].name {
				fmt.Fprint(w, "-\t")
				continue
			}
			by := series(k, value, true)
			m, e := mean(by, itself), standardError(by)
			star := ""
			if math.Abs(m) > 2*e && math.Abs(m) >= 0.005 {
				star = " *"
			}
			fmt.Fprintf(w, "%+.2f (%.2f)%s\t", m, e, star)
		}
		fmt.Fprintln(w)
	}
	w.Flush()
}

func itself(x float64) float64 { return x }

func mean[T any](of []T, value func(T) float64) float64 {
	sum := 0.0
	for _, x := range of {
		sum += value(x)
	}
	return sum / float64(len(of))
}

func standardError(of []float64) float64 {
	m := mean(of, itself)
	square := mean(of, func(x float64) float64 { return (x - m) * (x - m) })
	return math.Sqrt(square / float64(max(1, len(of)-1)))
}

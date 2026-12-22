// Command upstream plays upstream subrouter (manaflow-ai/subrouter) beside this
// fork, through the weeks of ordinary people's pools and through the scenarios of
// the fork owner's.
//
//	cd internal/poolsim/upstream
//	go run . -draws 40                      # ordinary pools, nothing unusual
//	go run . -draws 40 -surprise .          # with each surprise
//	go run . -owner 'live|ramp' -draws 3    # the owner's pool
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
	"strings"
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
}

// Result is one policy in one draw. Budgets are shares of the pool's week.
type Result struct {
	Group, Policy string
	Provider      accounts.Provider
	Draw          int
	Weeks         float64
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
	group    string
	draw     int
	scenario poolsim.Scenario
}

func main() {
	debug.SetGCPercent(400)
	pools := flag.String("pool", "", "play the ordinary pools whose name matches this expression")
	uses := flag.String("use", "", "play the uses whose name matches (light, steady, heavy)")
	saved := flag.String("saved", "", "with saved resets: yes, no, or both by default; with -owner, no takes them away")
	surprise := flag.String("surprise", "^$", "play the surprises whose name matches; the default is none, and . is each")
	owner := flag.String("owner", "", "play the owner's scenarios whose name matches, instead of ordinary pools")
	only := flag.String("policy", "", "play the policies whose name matches, and upstream")
	draws := flag.Int("draws", 20, "made-up weeks for each row")
	seed := flag.Uint64("seed", 0, "draw other weeks")
	save := flag.String("save", "", "add the results to this file, as JSON lines")
	from := flag.String("from", "", "print the results of this file and play nothing")
	flag.Parse()
	var results []Result
	var err error
	if *from != "" {
		results, err = load(*from)
	} else {
		var games []game
		if *owner != "" {
			games = ownerGames(*owner, *saved != "no", *draws, *seed)
		} else {
			games = ordinaryGames(*pools, *uses, *saved, *surprise, *draws, *seed)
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
	table(os.Stdout, results)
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
					group := o.Name + ", " + name
					if held {
						group += ", saved reset"
					}
					if what != "" {
						group += ", " + what
					}
					for i := range draws {
						out = append(out, game{group, i, o.Draw(poolsim.Uses[name], held, what, seed, i)})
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
				out = append(out, game{sc.Name, i, own})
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
	return Result{Group: g.group, Policy: policy, Provider: provider, Draw: g.draw, Weeks: g.scenario.Length.Hours() / 168,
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
	{"lost at rolls", "%.1f%%", func(r Result) float64 { return 100 * r.Lost / r.Weeks }},
	{"moves/wk", "%.1f", func(r Result) float64 { return float64(r.Moves) / r.Weeks }},
	{"rebuilt", "%.2f%%", func(r Result) float64 { return 100 * r.Rebuilt / r.Asked }},
	{"claims", "%.1f", func(r Result) float64 { return float64(r.Claims) }},
	{"lapsed worth", "%.1f%%", func(r Result) float64 { return 100 * r.Lapsed }},
	{"short", "%.1f%%", func(r Result) float64 { return 100 * r.Short / r.Weeks }},
}

func refused(r Result) float64 { return 100 * (r.Asked - r.Served) / r.Asked }

// table prints a row for each group and policy. The last columns hold a policy
// against upstream in the same draws: percent of the work asked that it refused
// more, with the standard error of that mean, and whether it is over two of them.
func table(out io.Writer, results []Result) {
	type key struct {
		group    string
		provider accounts.Provider
		policy   string
	}
	rows, order := map[key][]Result{}, []key{}
	for _, r := range results {
		k := key{r.Group, r.Provider, r.Policy}
		if rows[k] == nil {
			order = append(order, k)
		}
		rows[k] = append(rows[k], r)
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprint(w, "pool\tprovider\tpolicy\tdraws\t")
	for _, c := range columns {
		fmt.Fprint(w, c.name, "\t")
	}
	fmt.Fprintln(w, "refused, against upstream\tshort, against upstream\t")
	for _, k := range order {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t", strings.TrimSpace(k.group), k.provider, k.policy, len(rows[k]))
		for _, c := range columns {
			sum := 0.0
			for _, r := range rows[k] {
				sum += c.value(r)
			}
			fmt.Fprintf(w, c.format+"\t", sum/float64(len(rows[k])))
		}
		base := rows[key{k.group, k.provider, policies[0].name}]
		fmt.Fprintf(w, "%s\t%s\t\n", against(rows[k], base, refused), against(rows[k], base, func(r Result) float64 { return 100 * r.Short / r.Weeks }))
	}
	w.Flush()
}

func against(rows, base []Result, value func(Result) float64) string {
	if len(rows) == 0 || rows[0].Policy == policies[0].name || len(rows) != len(base) {
		return "-"
	}
	mean, square, n := 0.0, 0.0, float64(len(rows))
	for i, r := range rows {
		by := value(r) - value(base[i])
		mean += by / n
		square += by * by / n
	}
	deviation := math.Sqrt(max(0, square-mean*mean) / max(1, n-1))
	mark := ""
	if math.Abs(mean) > 2*deviation && math.Abs(mean) > 0.05 {
		mark = " *"
	}
	return fmt.Sprintf("%+.2f (%.2f)%s", mean, deviation, mark)
}

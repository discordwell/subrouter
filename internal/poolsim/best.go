package poolsim

import (
	"math"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The upper bound. With every surprise known beforehand, no caches to rebuild
// and sessions that can be cut anywhere, serving demand is a flow: budget runs
// from each account's refills and resets, through the stretches of time it can
// be held for, to the hours of demand. The largest flow is the most any policy
// could serve. It leaves out what would only lower it: five-hour windows, an
// owner's reserve, and that a claim is made whole and at one moment.

// phase is a stretch in which nothing happens to an account by itself.
type phase struct {
	tick int
	// filled is a week refilled for free at the start of the phase, and early
	// one refilled before its own roll.
	filled, early bool
	up            bool
	meters        []Meter
	resets        []Reset
}

// idle walks the provider's side of the scenario with nobody using the pool. It
// returns each account's phases and the tick of each provider's last expiry.
func (sc Scenario) idle() ([][]phase, map[accounts.Provider]int) {
	w := newWorld(sc)
	phases := make([][]phase, len(w.accounts))
	lapsed, last := map[accounts.Provider]int{}, map[accounts.Provider]int{}
	for provider := range w.books {
		last[provider] = nowhere
	}
	for tick := range sc.ticks() {
		rolls := make([]time.Time, len(w.accounts))
		for i, a := range w.accounts {
			rolls[i] = a.Week().Rolls
		}
		w.advance(tick)
		for provider, book := range w.books {
			if book.Expired > lapsed[provider] {
				lapsed[provider], last[provider] = book.Expired, tick
			}
		}
		for i, a := range w.accounts {
			next := phase{tick: tick, up: !w.isDown(a), meters: slices.Clone(a.Meters), resets: slices.Clone(a.Resets)}
			if tick > 0 {
				was := phases[i][len(phases[i])-1]
				next.filled = a.Week().refills > was.meters[0].refills
				next.early = next.filled && rolls[i].After(w.now)
				same := slices.EqualFunc(next.resets, was.resets, func(x, y Reset) bool { return x.id == y.id })
				if !next.filled && next.up == was.up && len(next.meters) == len(was.meters) && same {
					continue
				}
			}
			phases[i] = append(phases[i], next)
		}
	}
	return phases, last
}

// Bound is what no policy can beat: the most demand a provider's accounts could
// have served, and the most budget they could still hold at the end after that.
type Bound struct{ Served, AtEnd float64 }

// Best is each provider's bound.
func Best(sc Scenario) map[accounts.Provider]Bound {
	phases, _ := sc.idle()
	out := map[accounts.Provider]Bound{}
	for _, provider := range []accounts.Provider{claude, codex} {
		a, b := sc.most(phases, provider, false), sc.most(phases, provider, true)
		served := min(a.Served, b.Served)
		out[provider] = Bound{Served: served, AtEnd: min(a.Served+a.AtEnd, b.Served+b.AtEnd) - served}
	}
	return out
}

// most is the bound by one of two networks, for a flow cannot say both things
// about a meter for one model. With a gate for the whole stretch between two
// refills the meter's size holds, but budget can wait in the gate past the end
// of a phase, and so outlive a reset that lapsed. With a gate for each phase it
// cannot, but each phase may spend the meter once. No policy beats either.
func (sc Scenario) most(phases [][]phase, provider accounts.Provider, gateEachPhase bool) Bound {
	g := newFlow()
	hours := g.demand(sc, provider)
	last := map[int]float64{}
	for i, a := range sc.Accounts {
		if a.Provider == provider {
			last[g.supply(sc, phases[i], hours, gateEachPhase)] = a.Week().Size
		}
	}
	served := g.max()
	for node, size := range last {
		g.edge(node, sink, size)
	}
	return Bound{Served: served, AtEnd: g.max()}
}

const ticksPerHour = int(time.Hour / step)

// demand adds a node for each model and hour, drained by what its sessions
// ask for.
func (g *flow) demand(sc Scenario, provider accounts.Provider) map[string][]int {
	asked := map[string][]float64{}
	for _, s := range sc.sessions() {
		if ProviderOf(s.Model) != provider {
			continue
		}
		if asked[s.Model] == nil {
			asked[s.Model] = make([]float64, (sc.ticks()+ticksPerHour-1)/ticksPerHour)
		}
		from := int(s.Start.Sub(sc.Start) / step)
		for tick := from; tick < min(from+int(s.Length/step), sc.ticks()); tick++ {
			asked[s.Model][tick/ticksPerHour] += s.Rate * step.Hours()
		}
	}
	nodes := map[string][]int{}
	for model, hours := range asked {
		for _, amount := range hours {
			n := g.node()
			g.edge(n, sink, amount)
			nodes[model] = append(nodes[model], n)
		}
	}
	return nodes
}

// supply adds one account. Each phase is a node its week waits in: budget flows
// on to the next phase, a full week of it at most, and not across a free
// refill. A saved reset flows into any phase it is held in, and a meter for one
// model caps what flows to that model between two refills.
//
// A claim that starts a new week moves every later refill, so an account with
// such resets gets each refill at the soonest any order of claims allows, and
// keeps it. supply returns the node of the last phase.
func (g *flow) supply(sc Scenario, phases []phase, hours map[string][]int, gateEachPhase bool) int {
	type gate struct{ in, out, cap int }
	type raise struct {
		reset int
		model string
	}
	refills, restarts := soonest(sc, phases)
	size := phases[0].meters[0].Size
	gates, raised := map[string]gate{}, map[raise]bool{}
	// claimed names the models whose meter a reset held in an earlier phase may
	// have filled, so that a later one can start with all of it.
	claimed := map[string]bool{}
	resets := map[int]int{}
	before := nowhere
	for k, p := range phases {
		end := sc.ticks()
		if k+1 < len(phases) {
			end = phases[k+1].tick
		}
		n := g.node()
		switch {
		case k == 0:
			g.edge(source, n, p.meters[0].Left())
		case restarts:
			g.edge(before, n, math.Inf(1))
		case p.filled:
			g.edge(source, n, size)
			clear(gates)
			clear(raised)
		default:
			g.edge(before, n, size)
		}
		before = n
		if gateEachPhase {
			clear(gates)
			clear(raised)
		}
		for ; len(refills) > 0 && refills[0] < end; refills = refills[1:] {
			g.edge(source, n, size)
		}
		for _, m := range p.meters {
			if _, ok := gates[m.Model]; ok || m.Model == "" {
				continue
			}
			left := m.Left()
			switch {
			case restarts:
				left = math.Inf(1)
			case claimed[m.Model]:
				left = m.Size
			}
			in, out := g.node(), g.node()
			gates[m.Model] = gate{in, out, g.edge(in, out, left)}
		}
		for _, gate := range gates {
			g.edge(n, gate.in, math.Inf(1))
		}
		for _, r := range p.resets {
			if r.restarts {
				continue
			}
			gives := size
			if r.Kind == accounts.ResetKindClaudeFable {
				gives = fableShare
			}
			if _, ok := resets[r.id]; !ok {
				resets[r.id] = g.node()
				g.edge(source, resets[r.id], gives)
			}
			g.edge(resets[r.id], n, math.Inf(1))
			for _, m := range p.meters {
				key := raise{r.id, m.Model}
				if m.Model == "" || raised[key] || r.Kind == accounts.ResetKindClaudeFable && m.Name != FableMeter {
					continue
				}
				raised[key], claimed[m.Model] = true, true
				g.widen(gates[m.Model].cap, m.Size)
			}
		}
		if !p.up {
			continue
		}
		for model, nodes := range hours {
			from := n
			if gate, ok := gates[model]; ok {
				from = gate.out
			}
			for h := p.tick / ticksPerHour; h <= (end-1)/ticksPerHour; h++ {
				g.edge(from, nodes[h], math.Inf(1))
			}
		}
	}
	return before
}

// soonest is the earliest tick at which an account can have been refilled the
// first time, the second and so on, over every order of claiming the resets
// that start a new week. It reports false when the account never holds one.
func soonest(sc Scenario, phases []phase) ([]int, bool) {
	type span struct{ from, to int }
	spans := map[int]span{}
	var early []int
	for _, p := range phases {
		if p.early {
			early = append(early, p.tick)
		}
		for _, r := range p.resets {
			if _, ok := spans[r.id]; !ok && r.restarts {
				spans[r.id] = span{p.tick, int(r.Expires.Sub(sc.Start) / step)}
			}
		}
	}
	if len(spans) == 0 {
		return nil, false
	}
	const window = int(week / step)
	var best []int
	var walk func(now, roll, count int)
	walk = func(now, roll, count int) {
		fill := roll
		for _, at := range early {
			if at > now {
				fill = min(fill, at)
			}
		}
		next := func(at int) {
			if at >= sc.ticks() {
				return
			}
			if count == len(best) {
				best = append(best, at)
			}
			best[count] = min(best[count], at)
			walk(at, at+window, count+1)
		}
		next(fill)
		for id, s := range spans {
			if at := max(now, s.from); at < s.to && at < fill {
				delete(spans, id)
				next(at)
				spans[id] = s
			}
		}
	}
	walk(0, int(phases[0].meters[0].Rolls.Sub(sc.Start)/step), 0)
	return best, true
}

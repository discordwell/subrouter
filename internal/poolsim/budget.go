package poolsim

import (
	"cmp"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

// Budget is the model of internal/budget. It only words a reading as a
// budget.Account; every decision is made there.
type Budget struct {
	// claimed is each account claimed since the last sweep, as it read then.
	claimed map[string]Account
	// restarts is what the claims so far showed of each kind of reset: whether
	// the provider starts a new week. Until one has, the table of kinds stands.
	restarts map[accounts.ResetKind]bool
	// now is the pool's time at the last sweep, and meter measures what the
	// sessions spend, as the daemon does.
	now   time.Time
	meter *selectacct.BurnMeter
	// poolBurn is what a session last spent on the pool.
	poolBurn float64
	// agents is how many sessions of each provider run, averaged as the daemon
	// does, over the sweeps so far or two hours of them.
	agents map[accounts.Provider]float64
	sweeps int
	// next is the accounts whose reset is used once their week is spent, as
	// chosen at the last sweep.
	next map[string]bool
	// history is every reading, as the daemon keeps it, and scarce how far each model
	// with meters of its own ran short at the last sweep.
	history *proxy.UsageHistory
	scarce  map[string]float64
	// burns is what the history said of each account when it was last asked, since burned.
	burns  map[string]proxy.UsageBurn
	burned time.Time
	// load is how many sessions an account takes, nil for as many as the budget has it.
	load *loads
}

// NewBudget returns the model with nothing learned.
func NewBudget() *Budget {
	b := &Budget{claimed: map[string]Account{}, restarts: map[accounts.ResetKind]bool{}, agents: map[accounts.Provider]float64{},
		history: proxy.NewUsageHistory("", nil)}
	b.Forget()
	return b
}

// Forget implements Forgetter: a restart keeps what sessions were measured to
// spend, and measures anew from there.
func (b *Budget) Forget() {
	before := b.meter
	b.meter = selectacct.NewBurnMeter(func() time.Time { return b.now })
	if before != nil {
		b.meter.RestoreBurned(before.Burned(), b.now)
	}
}

// Observe implements Observer. The first reading after a claim shows whether
// the week's refill moved to a full week from now. When it was due about then
// anyway, the reading shows nothing.
func (b *Budget) Observe(p *Pool) {
	b.now = p.Now
	if b.load == nil || b.load.Gate == 0 || p.Now.Sub(b.burned) >= 30*time.Minute { // the long tables have no time for more
		b.burned, b.burns = p.Now, map[string]proxy.UsageBurn{}
	}
	var scores []selectacct.Score
	for _, a := range p.Accounts {
		scores = append(scores, score(p, a))
		b.history.Record(a.Provider, a.ID, windows(a), a.At)
	}
	b.scarce = b.scarcity(p)
	b.meter.Observe(selectacct.NewScheduler(scores), live(p), p.Now)
	defer func() { b.choose(p); b.load.observe(b, p) }()
	for _, a := range p.Accounts {
		was, ok := b.claimed[a.ID]
		if !ok || !a.At.Equal(p.Now) {
			continue
		}
		delete(b.claimed, a.ID)
		if len(a.Resets) == len(was.Resets) {
			continue // the claim did not go through
		}
		before := was.Week().Rolls
		if whole := p.Now.Add(was.Week().Window).Sub(before); whole > time.Hour {
			b.restarts[was.Resets[0].Kind] = a.Week().Rolls.Sub(before) > whole/2
		}
	}
}

// scarcity is proxy.Scarcity on the pool's readings.
func (b *Budget) scarcity(p *Pool) map[string]float64 {
	var pool []proxy.MeteredAccount
	for _, a := range p.Accounts {
		if a.Down || a.Provider != claude { // Codex has no meter of one model here
			continue
		}
		holds := b.account(p, a)
		for i := range holds.Meters {
			holds.Meters[i].Model = selectacct.ModelKey(holds.Meters[i].Model)
		}
		for i := range holds.Resets {
			holds.Resets[i].Model = selectacct.ModelKey(holds.Resets[i].Model)
		}
		pool = append(pool, proxy.MeteredAccount{Holds: holds, Burn: b.spending(p, a)})
	}
	return proxy.Scarcity(pool, p.Now)
}

// spending is the account's burn by its history, which grows at a sweep only.
func (b *Budget) spending(p *Pool, a *Reading) proxy.UsageBurn {
	if !p.Now.Equal(b.now) {
		return b.history.Burn(a.Provider, a.ID, p.Now)
	}
	burn, known := b.burns[a.ID]
	if !known {
		burn = b.history.Burn(a.Provider, a.ID, p.Now)
		b.burns[a.ID] = burn
	}
	return burn
}

func (b *Budget) choose(p *Pool) {
	b.sweeps, b.next = min(b.sweeps+1, int(2*time.Hour/step)), map[string]bool{}
	for _, provider := range []accounts.Provider{claude, codex} {
		pool, running := b.pool(p, provider), 0
		for _, a := range pool {
			running += a.Sessions
		}
		b.agents[provider] += (float64(running) - b.agents[provider]) / float64(b.sweeps)
		if b.sweeps < 2 {
			continue
		}
		budget.Choose(pool, b.agents[provider], p.Now)
		for _, a := range pool {
			b.next[a.ID] = a.ResetNext
		}
	}
}

// Place implements Policy.
func (b *Budget) Place(p *Pool, model string) string {
	choice, ok := budget.Place(b.pool(p, ProviderOf(model)), model, p.Now)
	if !ok {
		return ""
	}
	return choice.ID
}

// Claim implements Policy.
func (b *Budget) Claim(p *Pool, a *Reading) bool {
	models := []string{Fable, Opus}
	if a.Provider == codex {
		models = []string{Codex}
	}
	_, due := budget.Claim(b.pool(p, a.Provider), b.account(p, a), models, p.Now)
	if due {
		was := a.Account
		was.Meters, was.Resets = slices.Clone(a.Meters), slices.Clone(a.Resets)
		b.claimed[a.ID] = was
	}
	return due
}

func (b *Budget) pool(p *Pool, provider accounts.Provider) []*budget.Account {
	var out []*budget.Account
	for _, a := range p.Accounts {
		if a.Provider == provider && !a.Down {
			out = append(out, b.account(p, a))
		}
	}
	return out
}

// burn is what a running session spends an hour on the account, as
// internal/proxy's sessionBurnOf has it.
func (b *Budget) burn(p *Pool, a *Reading) float64 {
	if a.Provider != claude {
		return 0
	}
	burned := b.meter.Burned()
	on := func(a *Reading) budget.Burned {
		out := burned[selectacct.ScoreKey(a.Provider, a.ID)]
		out.Spent *= a.Week().Size
		return out
	}
	var pool budget.Burned
	for _, other := range p.Accounts {
		if other.Provider == a.Provider {
			b := on(other)
			pool.Spent, pool.Hours = pool.Spent+b.Spent, pool.Hours+b.Hours
		}
	}
	if pool.Enough() {
		b.poolBurn = pool.Spent / pool.Hours
	}
	return on(a).PerSession(pool.PerSession(cmp.Or(b.poolBurn, budget.ClaudeBurn)))
}

// account words a reading.
func (b *Budget) account(p *Pool, a *Reading) *budget.Account {
	out := &budget.Account{ID: a.ID, Sessions: a.Live, Burn: b.burn(p, a)}
	if a.Provider == claude { // nobody measures Codex
		out.Hours = a.Hours
	}
	if a.keepsBack(p.Now) {
		out.Kept = a.Reserve * a.Week().Size
	}
	for _, m := range a.Meters {
		out.Meters = append(out.Meters, budget.Meter{Model: m.Model, Size: m.Size, Left: m.Left(), Window: m.Window, Refills: m.Rolls, Scarce: b.scarce[selectacct.ModelKey(m.Model)]})
	}
	if was, asked := b.claimed[a.ID]; asked && len(a.Resets) == len(was.Resets) {
		return out // the claim did not go through: not again before the next sweep
	}
	for _, held := range a.Resets {
		spec, known := accounts.ResetKindNamed(a.Provider, held.Kind)
		if !known {
			continue
		}
		restarts, seen := b.restarts[held.Kind]
		if !seen {
			restarts, _ = spec.RestartsClock.Restarts()
		}
		reset := budget.Reset{Expires: held.Expires, Restarts: restarts}
		if held.Kind == accounts.ResetKindClaudeFable {
			reset.Model = Fable
		}
		out.Resets = append(out.Resets, reset)
	}
	out.ResetNext = b.next[a.ID] && len(out.Resets) > 0
	if a.Provider == claude {
		b.load.put(out, p)
	}
	return out
}

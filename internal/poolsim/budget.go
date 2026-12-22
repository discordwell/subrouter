package poolsim

import (
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
)

// Budget is the model of internal/budget. It only words a reading as a
// budget.Account; every decision is made there.
type Budget struct {
	// claimed is each account claimed since the last sweep, as it read then.
	claimed map[string]Account
	// restarts is what the claims so far showed of each kind of reset: whether
	// the provider starts a new week. Until one has, the table of kinds stands.
	restarts map[accounts.ResetKind]bool
}

// NewBudget returns the model with nothing learned.
func NewBudget() *Budget {
	return &Budget{claimed: map[string]Account{}, restarts: map[accounts.ResetKind]bool{}}
}

// Observe implements Observer. The first reading after a claim shows whether
// the week's refill moved to a full week from now. When it was due about then
// anyway, the reading shows nothing.
func (b *Budget) Observe(p *Pool) {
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

// account words a reading.
func (b *Budget) account(p *Pool, a *Reading) *budget.Account {
	out := &budget.Account{ID: a.ID, Sessions: a.Live}
	if a.keepsBack(p.Now) {
		out.Kept = a.Reserve * a.Week().Size
	}
	for _, m := range a.Meters {
		out.Meters = append(out.Meters, budget.Meter{Model: m.Model, Size: m.Size, Left: m.Left(), Window: m.Window, Refills: m.Rolls})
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
	return out
}

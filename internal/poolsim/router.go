package poolsim

import (
	"time"

	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/selectacct"
)

// Router is the model of internal/budget as the router runs it: selectacct's
// scheduler ranks on it, behind the router's own gates. All accounts are one
// daemon's. Claims are the model's.
type Router struct{ *Budget }

// NewRouter returns the model in the router, with nothing learned.
func NewRouter() Router { return Router{NewBudget()} }

// Place implements Policy.
func (r Router) Place(p *Pool, model string) string {
	provider := ProviderOf(model)
	var scores []selectacct.Score
	reserves, budgets := map[string]float64{}, map[string]*budget.Account{}
	for _, a := range p.Accounts {
		if a.Provider != provider || a.Down {
			continue
		}
		key := selectacct.ScoreKey(provider, a.ID)
		scores, reserves[key] = append(scores, score(p, a)), a.Reserve
		if holds := r.read(p, a); holds != nil {
			budgets[key] = holds
		}
	}
	ranking := selectacct.NewScheduler(scores).WithClock(func() time.Time { return p.Now }).WithReserves(reserves).
		WithLiveSessionCounts(live(p)).WithBudgets(budgets).RankOnBudget(true).ForModel(model)
	picked, err := ranking.Pick(candidatesOf(p, provider, ""))
	if err != nil || ranking.Evicted(provider, picked.ID) {
		return ""
	}
	return picked.ID
}

// read is what internal/proxy's budgetAccount makes of a reading: nothing of one
// that is stale or describes a week that has rolled, and no Claude five-hour
// window, which is left to its gates.
func (b *Budget) read(p *Pool, a *Reading) *budget.Account {
	if p.Now.Sub(a.At) > lastGood || !a.Week().Rolls.After(p.Now) {
		return nil
	}
	out := b.account(p, a)
	kept := out.Meters[:0]
	for _, m := range out.Meters {
		if a.Provider == claude && m.Window < week {
			continue
		}
		m.Model = selectacct.ModelKey(m.Model)
		kept = append(kept, m)
	}
	out.Meters = kept
	for i := range out.Resets {
		out.Resets[i].Model = selectacct.ModelKey(out.Resets[i].Model)
	}
	return out
}

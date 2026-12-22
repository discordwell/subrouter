package main

import (
	"math/rand/v2"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/poolsim"
	"github.com/manaflow-ai/subrouter/router"
)

// Upstream is manaflow-ai/subrouter as a poolsim.Policy: where a session goes is
// upstream's own answer (router.Place). It has no peers, so it is given every
// account as its own, wherever the scenario keeps its login. It has no owner's
// reserve either, and is told an account is spent when the reserve is reached.
type Upstream struct {
	// Spends is --reset-credit-autospend=spend. Upstream is installed with warn,
	// which only advises, and never claims a Claude reset.
	Spends bool

	draw *rand.Rand
	// live is how many sessions each account had when last looked at, and ended
	// those that finished on it since, by time.
	live  map[string]int
	ended map[string][]time.Time
	// asked is when a Codex session last ran or was turned away.
	asked time.Time
	// spend is the accounts whose credit goes at this sweep.
	spend map[string]bool
}

// NewUpstream returns upstream as it is installed.
func NewUpstream() *Upstream {
	return &Upstream{draw: rand.New(rand.NewPCG(1, 1)), live: map[string]int{}, ended: map[string][]time.Time{}}
}

// activeFor is how long a session counts on its account after its last request
// (upstream's placementActiveWindow).
const activeFor = 30 * time.Minute

// count brings the sessions of each account up to date. One that left an account
// with nothing left has moved, and upstream counts it where it is now.
func (u *Upstream) count(p *poolsim.Pool) {
	for _, a := range p.Accounts {
		for ; u.live[a.ID] > a.Live; u.live[a.ID]-- {
			if a.Room(poolsim.Opus, p.Now) > 0 && !a.Down {
				u.ended[a.ID] = append(u.ended[a.ID], p.Now)
			}
		}
		u.live[a.ID] = a.Live
		for len(u.ended[a.ID]) > 0 && p.Now.Sub(u.ended[a.ID][0]) > activeFor {
			u.ended[a.ID] = u.ended[a.ID][1:]
		}
	}
}

// Place implements poolsim.Policy.
func (u *Upstream) Place(p *poolsim.Pool, model string) string {
	u.count(p)
	provider := poolsim.ProviderOf(model)
	if provider == accounts.ProviderCodex {
		u.asked = p.Now
	}
	var pool []router.Account
	for _, a := range p.Accounts {
		keptBack := a.Room(model, p.Now) == 0 && a.Reserve > 0
		if a.Provider == provider && !a.Down && !keptBack {
			pool = append(pool, router.Account{ID: a.ID, Windows: windows(a), Fresh: a.At.Equal(p.Now), Sessions: a.Live + len(u.ended[a.ID]), Open: a.Live})
		}
	}
	if len(pool) == 0 {
		return ""
	}
	id := router.Place(provider == accounts.ProviderClaude, model, pool, u.draw.Float64)
	if id != "" {
		u.live[id]++
	}
	return id
}

func windows(a *poolsim.Reading) []router.Window {
	var out []router.Window
	for i, w := range poolsim.Windows(a) {
		left := time.Duration(w.ResetAfterSeconds) * time.Second
		if a.Provider == accounts.ProviderClaude && a.Meters[i].Rolls.IsZero() {
			left = 0 // Claude gives no reset time for a window nobody opened.
		}
		out = append(out, router.Window{Name: w.Name, Feature: w.Feature, UsedPercent: w.UsedPercent, Length: time.Duration(w.LimitWindowSeconds) * time.Second, Left: left})
	}
	return out
}

// Observe implements poolsim.Observer: with Spends it looks for credits worth
// spending every hour, and every five minutes while hardly an account can serve.
func (u *Upstream) Observe(p *poolsim.Pool) {
	u.count(p)
	u.spend = nil
	if !u.Spends {
		return
	}
	var credits []router.Credit
	total, serving := 0, 0
	for _, a := range p.Accounts {
		if a.Provider != accounts.ProviderCodex {
			continue
		}
		if a.Live > 0 {
			u.asked = p.Now
		}
		total++
		if a.Down || a.Room(poolsim.Codex, p.Now) > 0 {
			serving++ // An account that cannot be read counts as serving.
			continue
		}
		if a.Week().Left() == 0 && len(a.Resets) > 0 {
			credits = append(credits, router.Credit{ID: a.ID, Wait: a.Week().Rolls.Sub(p.Now), Expires: a.Resets[0].Expires.Sub(p.Now)})
		}
	}
	demand := p.Now.Sub(u.asked) <= 15*time.Minute
	if !p.Now.Truncate(time.Hour).Equal(p.Now) && !router.Blocked(total, serving, demand) {
		return
	}
	u.spend = map[string]bool{}
	for _, id := range router.Spend(credits, total, serving, demand) {
		u.spend[id] = true
	}
}

// Claim implements poolsim.Policy.
func (u *Upstream) Claim(_ *poolsim.Pool, a *poolsim.Reading) bool {
	due := u.spend[a.ID]
	delete(u.spend, a.ID)
	return due
}

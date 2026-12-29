package poolsim

import (
	"math"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

// home is the daemon every session reaches first. It ranks its own accounts
// against the ones its peers publish. The peers know of each other, not of home.
const home = "laptop"

// elsewhere is where agents on other machines are. They come in at a box, so they
// reach the boxes' accounts and none of home's, and none counts double for them.
const elsewhere = "elsewhere"

// Today is the router as it runs. The ranking is selectacct's comparator on
// internal/budget, and when a reset is claimed is internal/proxy's rule
// (proxy.ResetDesk), each daemon deciding for its own accounts. Only the glue
// between them is written here: the usage windows a reading stands for, and the
// score a peer publishes of an account it holds.
type Today struct {
	now     time.Time
	order   []string // the daemons, by name
	daemons map[string]*daemon
	scored  map[string]scored
	// observed is when the daemons last noted what the pool needs, zero when a
	// claim has made that old.
	observed time.Time
	// budget says what an account holds, and on which side of a refill a reset is
	// used.
	budget *Budget
	// rule is how home counts its own accounts, nil as the router does.
	rule *Rule
}

type daemon struct {
	desk proxy.ResetDesk
	// measured is its accounts as scored at the last sweep.
	measured selectacct.Scheduler
}

// scored is what a reading held when it was last scored: a limit met or a
// reset claimed since changes it.
type scored struct {
	used   float64
	resets int
}

func scoredOf(a *Reading) scored {
	s := scored{resets: len(a.Resets)}
	for _, m := range a.Meters {
		s.used += m.Used
	}
	return s
}

// NewToday returns the router as it runs, with no history.
func NewToday() *Today {
	return &Today{daemons: map[string]*daemon{}, scored: map[string]scored{}, budget: NewBudget()}
}

// Forget implements Forgetter: a restart clears the measured burn of live
// sessions. The usage history is kept on disk.
func (t *Today) Forget() { t.budget.Forget() }

func (t *Today) clock() time.Time { return t.now }

// Observe is a sweep: every daemon records its readings.
func (t *Today) Observe(p *Pool) {
	t.now = p.Now
	for _, a := range p.Accounts {
		if t.daemons[a.Daemon] == nil {
			t.daemons[a.Daemon] = &daemon{}
			t.order = append(t.order, a.Daemon)
			slices.Sort(t.order)
		}
	}
	for name, d := range t.daemons {
		d.measured = t.scores(p, name)
	}
	t.budget.Observe(p)
	t.observe(p)
}

// observeEvery is how often the daemons note what the pool needs, besides after
// every claim. The real ones look every ten seconds, but the figures they go by
// hardly move in ten minutes.
const observeEvery = 10 * time.Minute

func (t *Today) observe(p *Pool) {
	if p.Now.Sub(t.observed) < observeEvery {
		return
	}
	t.observed = p.Now
	desk := t.deskAccounts(p)
	for name, d := range t.daemons {
		d.desk.Observe(knownTo(name, p, desk), p.Now)
	}
}

// Claim implements Policy: real mode's decision, at a limit and in the last
// hour before the reset expires.
func (t *Today) Claim(p *Pool, a *Reading) bool {
	atLimit := a.Week().Left() == 0 || a.Meter(FableMeter) != nil && a.Meter(FableMeter).Left() == 0
	if !atLimit && a.Resets[0].Expires.Sub(p.Now) > time.Hour {
		return false
	}
	desk := t.deskAccounts(p)
	i := slices.Index(p.Accounts, a)
	decision := t.daemons[a.Daemon].desk.Decide(knownTo(a.Daemon, p, desk), desk[i], a.Live > 0, p.Now)
	if decision.Verdict != proxy.AutoResetWouldClaim {
		return false
	}
	t.observed = time.Time{}
	return true
}

// knownTo is the accounts a daemon counts.
func knownTo(daemon string, p *Pool, all []proxy.DeskAccount) []proxy.DeskAccount {
	var out []proxy.DeskAccount
	for i, a := range all {
		if daemon == home || p.Accounts[i].Daemon != home {
			out = append(out, a)
		}
	}
	return out
}

// Place implements Policy: every daemon offers its accounts, as internal/proxy has them do, and
// home takes the best, with its own counting double. For work from elsewhere the boxes
// alone are asked, and nothing counts double.
func (t *Today) Place(p *Pool, model string) string {
	t.observe(p)
	provider, best := ProviderOf(model), budget.Offer{Standing: budget.Spent}
	for _, name := range t.order {
		if p.From == elsewhere && name == home {
			continue
		}
		own := t.scheduler(p, name).ForModel(model)
		for _, a := range candidatesOf(p, provider, name) {
			offer := own.Offer(a, p.Now)
			if p.From != elsewhere {
				offer = t.rule.seen(offer, name == home, provider, p)
			}
			if verdict := own.NewSessionVerdict(provider, a.ID, p.Now); !verdict.Eligible && verdict.Reason != selectacct.VerdictAtCap {
				continue
			}
			if budget.Compare(offer, best, p.Now) < 0 {
				best = offer
			}
		}
	}
	return best.ID
}

// scheduler is a daemon's own accounts as it ranks them now.
func (t *Today) scheduler(p *Pool, name string) selectacct.Scheduler {
	d := t.daemons[name]
	reserves := map[string]float64{}
	ranking := d.measured
	for _, a := range p.Accounts {
		if a.Daemon != name {
			continue
		}
		reserves[selectacct.ScoreKey(a.Provider, a.ID)] = a.Reserve
		if t.scored[a.ID] != scoredOf(a) {
			ranking = ranking.WithScore(score(p, a))
		}
	}
	budgets := map[string]*budget.Account{}
	for _, a := range p.Accounts {
		if a.Daemon != name {
			continue
		}
		if holds := t.budget.read(p, a); holds != nil {
			budgets[selectacct.ScoreKey(a.Provider, a.ID)] = holds
		}
	}
	return ranking.WithClock(t.clock).WithReserves(reserves).WithLiveSessionCounts(live(p)).WithBudgets(budgets)
}

func (t *Today) scores(p *Pool, daemon string) selectacct.Scheduler {
	var scores []selectacct.Score
	for _, a := range p.Accounts {
		if a.Daemon == daemon {
			t.scored[a.ID] = scoredOf(a)
			scores = append(scores, score(p, a))
		}
	}
	return selectacct.NewScheduler(scores).WithClock(t.clock)
}

// lastGood is how long the daemon serves a reading it cannot renew as current.
const lastGood = 15 * time.Minute

func score(p *Pool, a *Reading) selectacct.Score {
	score := proxy.ScoreFromUsageWindowsAt(a.Provider, a.ID, windows(a), p.Now)
	score.Fresh, score.MeasuredAt = p.Now.Sub(a.At) <= lastGood, a.At
	return score
}

// candidatesOf is a provider's accounts whose daemon answers, one daemon's or
// all for "".
func candidatesOf(p *Pool, provider accounts.Provider, daemon string) []accounts.Account {
	var out []accounts.Account
	for _, a := range p.Accounts {
		if (daemon == "" || a.Daemon == daemon) && a.Provider == provider && !a.Down {
			out = append(out, accounts.Account{ID: a.ID, Provider: provider, AuthMode: accounts.AuthModeOAuth})
		}
	}
	return out
}

func live(p *Pool) map[string]int {
	out := make(map[string]int, len(p.Accounts))
	for _, a := range p.Accounts {
		out[selectacct.ScoreKey(a.Provider, a.ID)] = a.Live
	}
	return out
}

func (t *Today) deskAccounts(p *Pool) []proxy.DeskAccount {
	out := make([]proxy.DeskAccount, len(p.Accounts))
	for i, a := range p.Accounts {
		out[i] = proxy.DeskAccount{Provider: a.Provider, ID: a.ID, Windows: windows(a), ReadAt: a.At, Reserve: a.Reserve,
			Burn: t.budget.history.Burn(a.Provider, a.ID, p.Now), ResetNext: t.budget.next[a.ID]}
		for _, r := range a.Resets {
			spec, known := accounts.ResetKindNamed(a.Provider, r.Kind)
			held := accounts.HeldReset{Kind: r.Kind, Count: 1, ExpiresAt: r.Expires.UTC().Format(time.RFC3339Nano), RestartsClock: spec.RestartsClock}
			if !known {
				held.RestartsClock, held.ManualOnly = accounts.ClockRestartUnknown, true
			}
			out[i].Resets = append(out[i].Resets, held)
		}
	}
	return out
}

// windows is the reading as the provider's usage endpoint words it.
func windows(a *Reading) []accounts.UsageWindow {
	out := make([]accounts.UsageWindow, 0, len(a.Meters))
	for _, m := range a.Meters {
		w := accounts.UsageWindow{Name: m.Name, Feature: m.Model, UsedPercent: math.Round(1e4*m.Used/m.Size) / 100,
			LimitWindowSeconds: int64(m.Window / time.Second), ResetAt: m.Rolls}
		if m.Rolls.IsZero() {
			w.ResetAt = a.At.Add(m.Window)
		}
		w.ResetAfterSeconds = int64(w.ResetAt.Sub(a.At) / time.Second)
		if a.Provider == claude {
			switch m.Name {
			case WeekMeter:
				w.Name = "7d"
			case FiveHourMeter:
				w.Name = "5h"
			case FableMeter:
				w.Name = agentclaude.FableWindowName
			}
		}
		out = append(out, w)
	}
	return out
}

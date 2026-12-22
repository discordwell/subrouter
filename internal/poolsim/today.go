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

// Today is the router as it runs. The ranking is selectacct's comparator, and
// which accounts are loaded and when a reset is claimed are internal/proxy's
// rules (proxy.ResetDesk), each daemon deciding for its own accounts. Only the
// glue between them is written here: the usage windows a reading stands for,
// and the score a peer publishes of an account it holds.
type Today struct {
	now     time.Time
	history *proxy.UsageHistory
	order   []string // the daemons, by name
	daemons map[string]*daemon
	scored  map[string]scored
	// chosen is when the daemons last chose, zero when a claim has made the
	// choice old.
	chosen time.Time
	// installed is the router with nothing set (NewInstalled).
	installed bool
	// budget is set when some daemons rank new sessions on budget, as with
	// SUBROUTER_BUDGET_ROUTING=1, and onBudget says which. Claims keep the
	// rules.
	budget   *Budget
	onBudget map[string]bool
}

type daemon struct {
	desk    proxy.ResetDesk
	pace    *selectacct.PaceMeter
	choices map[string]selectacct.ResetChoice
	// measured is its accounts as scored at the last sweep, with the burn
	// measured so far.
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
	return &Today{history: proxy.NewUsageHistory("", nil), daemons: map[string]*daemon{}, scored: map[string]scored{}}
}

// NewInstalled returns the router as a new install runs it, with nothing set:
// SUBROUTER_AUTO_RESET is then "shadow", so it claims no reset and ranks on no
// choice of accounts to load for one.
func NewInstalled() *Today {
	t := NewToday()
	t.installed = true
	return t
}

// NewOnBudget returns the router with some daemons ranking on budget.
func NewOnBudget(daemons ...string) *Today {
	t := NewToday()
	t.budget, t.onBudget = NewBudget(), map[string]bool{}
	for _, name := range daemons {
		t.onBudget[name] = true
	}
	return t
}

// Forget implements Forgetter: a restart clears the measured burn of live
// sessions. The usage history is kept on disk.
func (t *Today) Forget() {
	for _, d := range t.daemons {
		d.pace = selectacct.NewPaceMeter(t.clock)
	}
}

func (t *Today) clock() time.Time { return t.now }

// Observe is a sweep: every daemon records its readings and measures its burn.
func (t *Today) Observe(p *Pool) {
	t.now = p.Now
	for _, a := range p.Accounts {
		if t.daemons[a.Daemon] == nil {
			t.daemons[a.Daemon] = &daemon{pace: selectacct.NewPaceMeter(t.clock)}
			t.order = append(t.order, a.Daemon)
			slices.Sort(t.order)
		}
		t.history.Record(a.Provider, a.ID, Windows(a), a.At)
	}
	for name, d := range t.daemons {
		d.measured = d.pace.Observe(t.scores(p, name), live(p), p.Now)
	}
	t.choose(p)
}

// chooseEvery is how often the daemons choose the accounts they load, besides
// after every claim. The real ones look every ten seconds, but the figures they
// go by hardly move in ten minutes, and most of a run's time goes here.
const chooseEvery = 10 * time.Minute

func (t *Today) choose(p *Pool) {
	if t.installed || p.Now.Sub(t.chosen) < chooseEvery {
		return
	}
	t.chosen = p.Now
	desk := t.deskAccounts(p)
	for name, d := range t.daemons {
		d.choices = d.desk.Choose(knownTo(name, p, desk), p.Now)
	}
}

// Claim implements Policy: real mode's decision, at a limit and in the last
// hour before the reset expires.
func (t *Today) Claim(p *Pool, a *Reading) bool {
	if t.installed {
		return false
	}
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
	t.chosen = time.Time{}
	return true
}

// knownTo is the accounts a daemon counts, its own marked.
func knownTo(daemon string, p *Pool, all []proxy.DeskAccount) []proxy.DeskAccount {
	var out []proxy.DeskAccount
	for i, a := range all {
		if a.Own = p.Accounts[i].Daemon == daemon; a.Own || daemon == home || p.Accounts[i].Daemon != home {
			out = append(out, a)
		}
	}
	return out
}

// Place implements Policy: the merged ranking over home's accounts and every
// eligible one its peers publish, then, with nothing eligible, whatever the
// first peer that can serve would pick for itself.
func (t *Today) Place(p *Pool, model string) string {
	t.choose(p)
	provider := ProviderOf(model)
	ranking := t.scheduler(p, home).ForModel(model)
	candidates := candidatesOf(p, provider, home)
	for _, peer := range t.order {
		if peer == home {
			continue
		}
		own := t.scheduler(p, peer).ForModel(model)
		for _, a := range candidatesOf(p, provider, peer) {
			verdict := own.NewSessionVerdict(provider, a.ID, p.Now)
			score := own.ScoreFor(provider, a.ID)
			if !verdict.Eligible || !score.Fresh {
				continue
			}
			choice := t.daemons[peer].choices[selectacct.ScoreKey(provider, a.ID)]
			remote := published(score, verdict, choice)
			if t.onBudget[home] {
				remote.Budget = t.budget.read(p, readingOf(p, a.ID))
			}
			ranking = ranking.WithScore(remote)
			candidates = append(candidates, a)
		}
	}
	if picked, err := ranking.Pick(candidates); err == nil && !ranking.Evicted(provider, picked.ID) {
		return picked.ID
	}
	for _, peer := range t.order {
		own := t.scheduler(p, peer).ForModel(model)
		if picked, err := own.Pick(candidatesOf(p, provider, peer)); err == nil && !own.Evicted(provider, picked.ID) {
			return picked.ID
		}
	}
	return ""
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
	ranking = ranking.WithClock(t.clock).WithReserves(reserves).WithLiveSessionCounts(live(p)).WithResetChoices(d.choices)
	if !t.onBudget[name] {
		return ranking
	}
	budgets := map[string]*budget.Account{}
	for _, a := range p.Accounts {
		if holds := t.budget.read(p, a); a.Daemon == name && holds != nil {
			budgets[selectacct.ScoreKey(a.Provider, a.ID)] = holds
		}
	}
	return ranking.WithBudgets(budgets).RankOnBudget(true)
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
	score := proxy.ScoreFromUsageWindowsAt(a.Provider, a.ID, Windows(a), p.Now)
	score.Fresh, score.MeasuredAt = p.Now.Sub(a.At) <= lastGood, a.At
	for _, r := range a.Resets {
		if r.Kind == accounts.ResetKindClaudeWeek {
			score.ResetHeldUntil = r.Expires
			break
		}
	}
	return score
}

// published is a peer's account as home reads it off the peer's usage-status:
// remotePoolNormalized.score in internal/proxy, without the wire.
func published(score selectacct.Score, verdict selectacct.NewSessionVerdict, choice selectacct.ResetChoice) selectacct.Score {
	return selectacct.Score{
		AccountID: score.AccountID, Provider: score.Provider, Remote: true, Fresh: true,
		Headroom: score.Headroom, ShortHeadroom: score.ShortHeadroom,
		ShortResetAfterSeconds: score.ShortResetAfterSeconds, ShortWindowSeconds: score.ShortWindowSeconds,
		WeeklyHeadroom: score.WeeklyHeadroom, WeeklyResetAt: score.WeeklyResetAt, WeeklyUnstarted: score.WeeklyUnstarted,
		ResetHeldUntil: score.ResetHeldUntil, FableSpent: score.FableSpent, FableWeekHold: score.FableWeekHold,
		PeerVerdict: &verdict, LiveSessions: verdict.LiveSessions, ResetChoice: choice,
	}
}

func readingOf(p *Pool, id string) *Reading {
	return p.Accounts[slices.IndexFunc(p.Accounts, func(a *Reading) bool { return a.ID == id })]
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
		out[i] = proxy.DeskAccount{Provider: a.Provider, ID: a.ID, Windows: Windows(a), ReadAt: a.At, Reserve: a.Reserve,
			Burn: t.history.Burn(a.Provider, a.ID, p.Now)}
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

// Windows is the reading as the provider's usage endpoint words it.
func Windows(a *Reading) []accounts.UsageWindow {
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

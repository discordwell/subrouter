// Package router lets the pool simulator ask upstream subrouter
// (manaflow-ai/subrouter) where it would place a session and which Codex
// credits it would spend.
//
// The answers come from upstream's own functions, unmodified: go.mod pins the
// commit and go.sum its hash, so no line of upstream is copied into the fork.
// Go lets only packages under github.com/manaflow-ai/subrouter import upstream's
// internal packages, so this package is a module of its own with a name there.
// The functions are not exported, so go:linkname reaches them, which needs the
// empty link.s beside this file.
//
// What is written here is the glue upstream's accountForSessionProviderWithOptions
// holds between those functions, without its HTTP request, its session file and
// its paid fallbacks. TestPlaceIsTheRealServersChoice runs that method itself
// and holds this package to its answers.
package router

import (
	"sync"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/manaflow-ai/subrouter/account"
	"github.com/manaflow-ai/subrouter/internal/accounts"
	_ "github.com/manaflow-ai/subrouter/internal/proxy" // holds the linked functions
	"github.com/manaflow-ai/subrouter/selectacct"
)

// Account is one subscription as upstream last read it.
type Account struct {
	ID      string
	Windows []Window
	// Fresh is whether the reading is current. Upstream keeps the score of an
	// older one and prefers accounts it has just read.
	Fresh bool
	// Sessions is how many used it in the last half hour, and Open how many of
	// its requests are being answered now.
	Sessions, Open int
}

// Window is one limit of an account.
type Window struct {
	Name, Feature string
	UsedPercent   float64
	Length        time.Duration
	// Left is the time from the reading to its reset, zero when the provider
	// gave none.
	Left time.Duration
}

//go:linkname scoreFromUsageWindows github.com/manaflow-ai/subrouter/internal/proxy.scoreFromUsageWindows
func scoreFromUsageWindows(provider accounts.Provider, accountID string, windows []accounts.UsageWindow) selectacct.Score

//go:linkname claudePoolModel github.com/manaflow-ai/subrouter/internal/proxy.claudePoolModel
func claudePoolModel(model string) string

//go:linkname claudeNewSessionCandidatesFromScores github.com/manaflow-ai/subrouter/internal/proxy.claudeNewSessionCandidatesFromScores
func claudeNewSessionCandidatesFromScores(base, model selectacct.Scheduler, candidates []accounts.Account, poolModel string) []accounts.Account

//go:linkname pickRoutingAccount github.com/manaflow-ai/subrouter/internal/proxy.pickRoutingAccount
func pickRoutingAccount(scheduler selectacct.Scheduler, candidates []accounts.Account) (accounts.Account, error)

// spreadRandFloat is upstream's source of chance: it draws an account by weight.
//
//go:linkname spreadRandFloat github.com/manaflow-ai/subrouter/selectacct.spreadRandFloat
var spreadRandFloat func() float64

// chance guards spreadRandFloat, which one Place sets at a time.
var chance sync.Mutex

// Place is the account upstream gives a new session of model, or one whose
// account ran out, "" when it answers that the pool is exhausted. draw is a
// number in [0, 1), so that the same draws give the same places.
func Place(claude bool, model string, pool []Account, draw func() float64) string {
	provider := account.ProviderCodex
	if claude {
		provider = account.ProviderClaude
		model = claudePoolModel(model)
	}
	scores := make([]selectacct.Score, 0, len(pool))
	candidates := make([]accounts.Account, 0, len(pool))
	sessions, open := map[string]int{}, map[string]int{}
	for _, a := range pool {
		scores = append(scores, score(provider, a))
		candidates = append(candidates, accounts.Account{ID: a.ID, Provider: provider, AuthMode: account.AuthModeOAuth})
		key := selectacct.ScoreKey(provider, a.ID)
		sessions[key], open[key] = a.Sessions, a.Open
	}
	base := selectacct.NewScheduler(scores).WithInflightCounts(open)
	scheduler := base.ForModel(model).WithSessionCounts(sessions)
	if claude {
		candidates = claudeNewSessionCandidatesFromScores(base, scheduler, candidates, model)
	}
	picked, err := pick(scheduler, candidates, draw)
	if err != nil || claude && scheduler.Exhausted(provider, picked.ID) {
		return ""
	}
	return picked.ID
}

func pick(scheduler selectacct.Scheduler, candidates []accounts.Account, draw func() float64) (accounts.Account, error) {
	chance.Lock()
	defer chance.Unlock()
	was := spreadRandFloat
	defer func() { spreadRandFloat = was }()
	spreadRandFloat = draw
	return pickRoutingAccount(scheduler, candidates)
}

// score is upstream's score of a reading. Upstream reads the wall clock, so the
// resets are told as times from now.
func score(provider account.Provider, a Account) selectacct.Score {
	now := time.Now()
	windows := make([]accounts.UsageWindow, 0, len(a.Windows))
	for _, w := range a.Windows {
		out := accounts.UsageWindow{Name: w.Name, Feature: w.Feature, UsedPercent: w.UsedPercent, LimitWindowSeconds: int64(w.Length / time.Second)}
		if w.Left > 0 {
			out.ResetAfterSeconds, out.ResetAt = int64(w.Left/time.Second), now.Add(w.Left)
		}
		windows = append(windows, out)
	}
	s := scoreFromUsageWindows(provider, a.ID, windows)
	s.Fresh = a.Fresh
	return s
}

// Credit is a Codex account whose week is spent and that holds a saved reset.
type Credit struct {
	ID string
	// Wait is the time to its free refill, and Expires the time to the end of
	// its soonest reset.
	Wait, Expires time.Duration
}

// The next three have the fields of upstream's types of the same names.

type rateLimitResetCandidate struct {
	account       accounts.Account
	before        []accounts.UsageWindow
	wait          int64
	creditExpires time.Time
}

type resetPoolState struct {
	total, serving int
	demand         bool
}

type resetCreditDecision struct {
	candidate rateLimitResetCandidate
	reason    string
}

//go:linkname planResetCreditSpends github.com/manaflow-ai/subrouter/internal/proxy.planResetCreditSpends
func planResetCreditSpends(candidates []rateLimitResetCandidate, pool resetPoolState, now time.Time) []resetCreditDecision

//go:linkname resetPoolStateBlocked github.com/manaflow-ai/subrouter/internal/proxy.resetPoolState.blocked
func resetPoolStateBlocked(pool resetPoolState) bool

// Blocked is whether upstream looks for credits to spend between its hourly
// sweeps: requests are coming in and hardly an account can serve.
func Blocked(total, serving int, demand bool) bool {
	return demand && resetPoolStateBlocked(resetPoolState{total, serving, demand})
}

// Spend is the accounts whose credit upstream spends now when it runs with
// --reset-credit-autospend=spend. As installed it only advises.
func Spend(credits []Credit, total, serving int, demand bool) []string {
	now := time.Now()
	candidates := make([]rateLimitResetCandidate, 0, len(credits))
	for _, c := range credits {
		if c.Wait < 2*time.Hour {
			continue // spendResetCredits scans for no shorter wait
		}
		candidates = append(candidates, rateLimitResetCandidate{account: accounts.Account{ID: c.ID}, wait: int64(c.Wait / time.Second), creditExpires: now.Add(c.Expires)})
	}
	var out []string
	for _, d := range planResetCreditSpends(candidates, resetPoolState{total, serving, demand}, now) {
		out = append(out, d.candidate.account.ID)
	}
	return out
}

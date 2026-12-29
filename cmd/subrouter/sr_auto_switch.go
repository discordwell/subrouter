package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

const defaultSRSwitchInterval = 10 * time.Minute

// srAutoSwitchConfig is what the repeated reading of the accounts needs from the
// daemon. It writes nothing of the person's own Codex login: a pool login that
// stood in ~/.codex too would be refused from then on.
type srAutoSwitchConfig struct {
	// Accounts is the pool of this moment and its generation.
	Accounts     func() ([]accounts.Account, uint64)
	SchedulerRef *selectacct.SchedulerRef
	FetchScores  func(context.Context, []accounts.Account) ([]selectacct.Score, int)
	// Ranking is the scheduler that places a new session now.
	Ranking func() selectacct.Scheduler
	// SwitchActiveClaude makes this account the profile that `sr claude` starts on.
	SwitchActiveClaude func(accountID string) error
	// PinOnly reports an account that takes pinned sessions only. It is read like
	// any other and never the active profile, which a bare `sr claude` would spend.
	PinOnly func(accountID string) bool
}

// runSRAutoSwitch reads the accounts at first and then at each interval, and makes the
// Claude account that a new session would go to the active profile. ctx ends when a new
// worker takes over, so one worker reads and not each that still has an answer
// under way.
func runSRAutoSwitch(ctx context.Context, cfg srAutoSwitchConfig, first <-chan time.Time, interval time.Duration) {
	if interval <= 0 {
		return
	}
	for next := first; ; next = time.After(interval) {
		select {
		case <-ctx.Done():
			return
		case <-next:
		}
		switch picked, err := srAutoSwitchOnce(ctx, cfg); {
		case ctx.Err() != nil:
			return
		case err != nil:
			slog.Warn("sr auto-switch failed", "error", err)
		case picked == "":
			slog.Info("sr auto-switch published scores; nothing to rotate")
		default:
			slog.Info("sr auto-switch selected account", "account", picked)
		}
	}
}

func srAutoSwitchOnce(ctx context.Context, cfg srAutoSwitchConfig) (picked string, err error) {
	candidates, err := readAccounts(ctx, cfg)
	if err != nil {
		return "", err
	}
	candidates = slices.DeleteFunc(candidates, func(account accounts.Account) bool {
		return account.Provider != accounts.ProviderClaude || cfg.PinOnly(account.ID)
	})
	if len(candidates) == 0 {
		return "", nil
	}
	scheduler := cfg.Ranking()
	account, err := scheduler.Pick(candidates)
	if err != nil {
		return "", err
	}
	if !scheduler.UsableForNewSession(account.Provider, account.ID) {
		if scheduler.Exhausted(account.Provider, account.ID) {
			return "", nil // its week or its window brings it back
		}
		slog.Warn("sr auto-switch selected an account the router would not start a new session on", "account", account.ID)
	}
	return account.ID, cfg.SwitchActiveClaude(account.ID)
}

// readAccounts asks how much each account has left and gives it to the
// scheduler, which every provider shares: the scores of others stay. A renewed
// login is a new generation of the pool and the same account, so its reading
// counts; when the accounts themselves have changed meanwhile, they are read
// again.
func readAccounts(ctx context.Context, cfg srAutoSwitchConfig) (candidates []accounts.Account, err error) {
	var scores []selectacct.Score
	var read []string
	for range 6 {
		all, generation := cfg.Accounts()
		candidates = autoSwitchOAuthAccounts(all)
		if len(candidates) == 0 {
			return nil, nil
		}
		if names := accountNames(candidates); !slices.Equal(names, read) {
			successful := 0
			if scores, successful = cfg.FetchScores(ctx, candidates); successful == 0 {
				return nil, errors.New("no fresh OAuth usage scores available")
			}
			read = names
			continue // the pool of now
		}
		if _, published := cfg.SchedulerRef.MergeScoresForAccountGeneration(scores, generation); published {
			// The operator's one steady view of what the scheduler believes.
			for _, score := range scores {
				slog.Info("account score", "account", score.AccountID, "provider", score.Provider, "headroom", score.Headroom, "fresh", score.Fresh)
			}
			return candidates, nil
		}
	}
	return nil, errors.New("the accounts changed each time they were read")
}

func accountNames(all []accounts.Account) (names []string) {
	for _, account := range all {
		names = append(names, string(account.Provider)+"\x00"+account.ID)
	}
	slices.Sort(names)
	return names
}

// autoSwitchOAuthAccounts are the accounts whose usage page the daemon reads by
// itself: Codex, older records without a provider included, and Claude. The
// proxy's own refresh reads those of the other providers.
func autoSwitchOAuthAccounts(all []accounts.Account) (candidates []accounts.Account) {
	for _, account := range all {
		if account.AuthMode == accounts.AuthModeOAuth && slices.Contains([]accounts.Provider{"", accounts.ProviderCodex, accounts.ProviderClaude}, account.Provider) {
			candidates = append(candidates, account)
		}
	}
	return candidates
}

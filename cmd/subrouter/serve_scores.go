package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/selectacct"
)

// firstReadingLimit is how long a new worker can say that it is not ready. The
// reading has five seconds of its own, and renewing a login can go on after
// that. An update waits for no provider: until a reading comes, the worker goes
// by the page that the last one saved.
const firstReadingLimit = 10 * time.Second

// firstReading keeps /_subrouter/ready at 503 {"startup_ready": false} until the
// worker has read its accounts once, whatever that brought, so that its first
// chats go where there is room (upstream 9cec8bc). deploy-box.sh reads that
// answer as a worker that is up.
type firstReading struct {
	ended atomic.Bool
	until time.Time
}

func (r *firstReading) check() error {
	if r.ended.Load() || time.Now().After(r.until) {
		return nil
	}
	return errors.New("the first reading of the accounts has not ended")
}

// prepareScores decides whether readiness waits for a first reading.
func (w *worker) prepareScores() {
	w.firstReading.until = time.Now().Add(firstReadingLimit)
	w.firstReading.ended.Store(!*w.fetchUsage || w.credentialBroker != nil)
}

// startScores reads the accounts once, for a scheduler that until then goes by
// what the last worker saved, and then again at each interval. The first reading
// leaves out whom the last worker asked within the interval (SparedAtStart): five
// restarts in a row are not five questions about each account.
func (w *worker) startScores(ctx context.Context) {
	if w.credentialBroker != nil {
		return
	}
	if !*w.fetchUsage {
		if w.srSwitchInterval > 0 {
			slog.Info("sr auto-switch disabled because usage fetching is disabled", "interval", w.srSwitchInterval.String())
		}
		return
	}
	cfg := srAutoSwitchConfig{
		Accounts:     w.accountRef.Snapshot,
		SchedulerRef: w.schedulerRef,
		Ranking:      w.server.NewSessionScheduler,
		// The one reading that knows each provider's own page. A reading that asked
		// OpenAI's for every account left all of Claude's at no room for ever.
		FetchScores: func(ctx context.Context, candidates []accounts.Account) ([]selectacct.Score, int) {
			scores, successful := w.server.ScoreOAuthAccounts(ctx, candidates)
			if codex, _ := schedulerAccountsByProvider(candidates); len(codex) > 0 && successful > 0 {
				w.accountRef.NoteReading()
			}
			// The next worker goes by the saved page until it has read the accounts itself.
			w.accountRef.RefreshUsageStatusSnapshotFromWindows(scores...)
			return scores, successful
		},
		SwitchActiveClaude: func(accountID string) error {
			// Not DefaultStore, which would move an old store's files from inside the daemon.
			store := claude.DefaultStoreForReadOnlyInspection()
			if store.ActiveProfile() == accountID || store.ProfileListError() != nil {
				return nil
			}
			return store.SetActiveProfile(accountID)
		},
		PinOnly: w.accountRef.PinOnlyAccount,
	}
	lately := w.accountRef.ReadWithin(w.srSwitchInterval)
	if w.srSwitchInterval > 0 && len(w.codexAccounts) > 0 && !lately && !olderBuildReadWithin(w.srSwitchInterval) {
		// What is known is old. Until somebody uses this worker, the accounts that wait
		// for a limit have their pages read, and Claude's get no question of one token.
		w.schedulerRef.Outdate()
	}
	first, spared := cfg, w.server.SparedAtStart(w.srSwitchInterval, lately)
	first.Accounts = func() ([]accounts.Account, uint64) {
		all, generation := w.accountRef.Snapshot()
		return slices.DeleteFunc(all, spared), generation
	}
	next := time.After(w.srSwitchInterval)
	go func() {
		// Whoever starts the worker waits for this one.
		firstCtx, cancel := context.WithTimeout(ctx, proxy.ScoreSweepTimeout)
		defer cancel()
		if _, err := readAccounts(firstCtx, first); err != nil && ctx.Err() == nil {
			slog.Warn("the first reading of the accounts brought nothing; serving on what the last worker knew", "error", err)
		}
		w.firstReading.ended.Store(true)
		runSRAutoSwitch(ctx, cfg, next, w.srSwitchInterval)
	}()
}

// olderBuildReadWithin is ReadWithin for the first start after an update from a build
// until 2026-12-29, which left the time of its last reading as the age of this file.
func olderBuildReadWithin(d time.Duration) bool {
	left, err := os.Stat(filepath.Join(storepath.StateDir(), "codex-usage-scores.json"))
	return err == nil && time.Since(left.ModTime()) < d
}

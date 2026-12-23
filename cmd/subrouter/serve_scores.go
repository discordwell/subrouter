package main

import (
	"context"
	"log/slog"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/selectacct"
)

// serveScores is the first sweep over the accounts' limits, and the one that repeats it.
type serveScores struct {
	autoSwitchScoresEnabled bool
	startupScores           *startupScoreReadiness
	sharedScoreStore        *srUsageScoreStore
}

// prepareScores decides whether readiness waits for the first sweep.
func (w *worker) prepareScores() {
	w.autoSwitchScoresEnabled = w.srSwitchInterval > 0 && *w.fetchUsage && w.credentialBroker == nil
	// /_subrouter/ready answers 503 until the first fresh Codex score sweep
	// lands (upstream 9cec8bc), and forever while every Codex account fails
	// the serving isolation gate. The box's deploy script probes /ready about
	// 5 s after a restart; it has to tolerate a 503 {"startup_ready":false}
	// while the sweep runs.
	w.startupScores = &startupScoreReadiness{
		required: w.autoSwitchScoresEnabled && requiresStartupScoreReadiness(w.initialAccounts),
	}
	if w.autoSwitchScoresEnabled {
		w.sharedScoreStore = newSRUsageScoreStore(storepath.StateDir())
	}
}

// startScores starts the first sweep and the repeated one.
func (w *worker) startScores(activeGenerationCtx context.Context) {
	// The initial background score fetches start after the proxy server is
	// constructed, because scoring goes through
	// Server.ScoreOAuthAccounts — the provider-aware path. The retired
	// codex-shaped sweep looked every account up in the Codex store and
	// fetched every account's usage from the Codex endpoint, so each Claude
	// account 401'd on every sweep, scored headroom=0 forever, and the
	// scheduler ran blind: it piled sessions onto one account until the
	// provider 429'd it, then the next, until the whole pool read as exhausted
	// at once.
	if *w.fetchUsage && w.credentialBroker == nil {
		// Every sweep in serve goes through the provider-aware scorer:
		// per-provider credential refresh and the cached usage-window fetch,
		// exactly what the serving path uses. The retired codex-shaped sweep
		// (upstream's fetchCodexScores*) fetched every account's usage from the
		// Codex endpoint and 401'd every Claude account; it is not restored,
		// not even for the Codex-only startup coordinator.
		scoreOAuthAccounts := w.server.ScoreOAuthAccounts
		fetchScores := func(ctx context.Context, candidates []accounts.Account) ([]selectacct.Score, int) {
			scores, successful := scoreOAuthAccounts(ctx, candidates)
			// A refresh inside the sweep may rotate a credential; re-key the
			// scheduler's credential-scoped marks to what is loaded now.
			loaded, generation, revision := w.accountRef.CredentialSnapshot()
			w.schedulerRef.SyncAccountCredentials(generation, revision, proxy.SchedulerAccounts(loaded))
			return scores, successful
		}
		// With auto-switch on, the startup coordinator owns the immediate Codex
		// sweep (shared across overlapping workers through its lock and
		// snapshot) and the periodic sweep waits one interval. The coordinator
		// is Codex-only, so Claude gets its own immediate startup fetch here;
		// with auto-switch off this one fetch covers both providers.
		startupAccounts := append([]accounts.Account(nil), w.claudeAccounts...)
		if shouldStartStandaloneUsageFetch(*w.fetchUsage, w.credentialBroker != nil, w.srSwitchInterval) {
			startupAccounts = append(append([]accounts.Account(nil), w.codexAccounts...), w.claudeAccounts...)
		}
		if len(startupAccounts) > 0 {
			go func() {
				fetchedScores, successful := fetchScores(activeGenerationCtx, startupAccounts)
				if successful == 0 {
					if activeGenerationCtx.Err() == nil {
						slog.Warn("initial usage score fetch skipped", "reason", "no fresh OAuth usage scores")
					}
					return
				}
				if !publishStartupScores(w.schedulerRef, fetchedScores, w.accountGeneration) {
					slog.Debug("initial usage score fetch discarded after account reload")
				}
			}()
		}
		if w.autoSwitchScoresEnabled {
			go func() {
				if err := ensureStartupScores(activeGenerationCtx, startupScoreConfig{
					Interval:         w.srSwitchInterval,
					AccountsSnapshot: w.accountRef.Snapshot,
					RefreshAccounts: func() error {
						loaded, generation, err := w.accountRef.ReloadSnapshot()
						if err != nil {
							return err
						}
						_, _, revision := w.accountRef.CredentialSnapshot()
						w.schedulerRef.AdvanceAccountGenerationWithAccounts(
							generation, revision, proxy.SchedulerAccounts(loaded),
						)
						return nil
					},
					SchedulerRef:     w.schedulerRef,
					FetchScores:      fetchScores,
					Store:            w.sharedScoreStore,
					RetryFailedSweep: true,
				}); err != nil && activeGenerationCtx.Err() == nil {
					slog.Error("startup Codex usage scores unavailable", "error", err)
					return
				}
				if activeGenerationCtx.Err() == nil {
					w.startupScores.ready.Store(true)
				}
			}()
			go runSRAutoSwitch(activeGenerationCtx, srAutoSwitchConfig{
				Interval:             w.srSwitchInterval,
				AccountsSnapshotFunc: w.accountRef.Snapshot,
				Sessions:             w.store,
				SchedulerRef:         w.schedulerRef,
				Logger:               slog.Default(),
				FetchScores:          fetchScores,
				Lease:                newSRAutoSwitchLease(storepath.StateDir()),
				// SwitchActive stays nil: the daemon never writes
				// ~/.codex/auth.json. The serving Codex store runs with
				// DisableActiveAuthSync and RequireIsolatedOAuth, and a pooled
				// chain exported there is the shared chain that gate refuses.
				// The Claude half still rotates the active profile.
				DelayFirstSweep:    true,
				ScoreSnapshots:     w.sharedScoreStore,
				ClaudeIdentityOnly: w.server.IdentityOnlyAccountID,
				PinOnly:            w.accountRef.PinOnlyAccount,
			})
		}
	} else if w.srSwitchInterval > 0 && w.credentialBroker == nil {
		slog.Info("sr auto-switch disabled because usage fetching is disabled", "interval", w.srSwitchInterval.String())
	}
}

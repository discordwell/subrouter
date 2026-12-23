package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

// serveAccounts is the accounts of this daemon and the scheduler that ranks them.
type serveAccounts struct {
	reservedAccounts  map[string]float64
	identityPin       string
	identityOnly      bool
	accountRef        *proxy.AccountRef
	accountGeneration uint64
	initialAccounts   []accounts.Account
	codexAccounts     []accounts.Account
	claudeAccounts    []accounts.Account
	schedulerRef      *selectacct.SchedulerRef
	sessionBurnFile   string
}

// openAccounts opens the logins and seeds the scheduler. It sends nothing to a provider.
func (w *worker) openAccounts() (err error) {
	// Start anyway, and complain. A malformed holdout must never be the reason
	// the daemon is not listening: that turns a typo into the same outage the
	// holdout exists to keep you out of, and takes the tooling to diagnose it
	// down at the same time.
	var reserveProblems []string
	w.reservedAccounts, reserveProblems = accountReserves(os.Getenv("SUBROUTER_RESERVED_ACCOUNTS"))
	for _, problem := range reserveProblems {
		slog.Default().Error("SUBROUTER_RESERVED_ACCOUNTS is malformed; starting without that holdout", "problem", problem)
	}

	// Serving must not perform the account manager's one-time legacy-store
	// migration. Account-manager commands own that import, while a daemon
	// startup may only inspect the effective source and enforce isolation.
	codexStore := accounts.DefaultCodexStoreForReadOnlyInspection()
	// Serving traffic is credential-read-only with respect to the daemon user's
	// interactive Codex login. Stored credentials may refresh for proxy routing,
	// but only explicit account-manager commands may replace auth.json.
	codexStore.DisableActiveAuthSync = true
	// A serving process cannot safely rotate a legacy refresh-token chain whose
	// independence from interactive auth is unknown. Account-manager commands
	// provide the explicit isolated re-enrollment path for both local and shared
	// stores, so serve fails closed until each legacy account is re-added.
	codexStore.RequireIsolatedOAuth = true
	claudeStore := agentclaude.DefaultStoreForReadOnlyInspection()
	oauthSources := []proxy.OAuthAccountSource{agentkimi.ServingStore(), agentgrok.DefaultStore()}
	// The Claude control plane's identity (internal/proxy/control_plane.go).
	// Identity-only is opt-in: the owner may keep the identity account
	// spendable.
	w.identityPin = strings.TrimSpace(os.Getenv("SUBROUTER_IDENTITY_ACCOUNT"))
	w.identityOnly = envTrue("SUBROUTER_IDENTITY_ONLY")
	var credentialRevision uint64
	if w.credentialBroker == nil {
		// Host claims are opt-in through SUBROUTER_HOST_ID. Stamping every
		// account up front makes a state copy taken from this host refuse to
		// refresh on another one instead of burning the chain (#129).
		if claimed, err := codexStore.ClaimUnclaimedOAuth(); err != nil {
			slog.Warn("codex host claim stamping failed", "host", accounts.LocalHostID(), "error", err)
		} else if claimed > 0 {
			slog.Info("codex host claims stamped", "host", accounts.LocalHostID(), "accounts", claimed)
		}
		w.accountRef, err = proxy.OpenAccountRefWithSources(context.Background(), codexStore, claudeStore, &http.Client{
			Timeout:   15 * time.Second,
			Transport: w.outboundTransport,
		}, oauthSources)
		if err != nil {
			return err
		}
		// PATCHES §46: if the sweep's usage read ever comes back without the
		// saved-reset block, read it with Claude Code's own query, at most
		// hourly per account; nothing extra is sent while the sweep's read
		// carries it.
		w.accountRef.EnableClaudeResetFallback(time.Hour)
		if w.identityOnly {
			// Before any sweep can start: none may send the identity-only
			// account a paid Messages probe.
			w.accountRef.SetClaudeIdentityOnly(w.identityPin)
		}
		// PATCHES §98, before any sweep or pass can start.
		if pinOnly := pinOnlyAccounts(os.Getenv("SUBROUTER_PIN_ONLY_ACCOUNTS")); len(pinOnly) > 0 {
			w.accountRef.SetPinOnlyAccounts(pinOnly)
			slog.Default().Warn("SUBROUTER_PIN_ONLY_ACCOUNTS: these accounts take pinned sessions only; the pool places no new session, failover or refugee on them and claims none of their resets",
				"accounts", strings.Join(pinOnly, ","))
		}
		var generation, revision uint64
		w.initialAccounts, generation, revision = w.accountRef.CredentialSnapshot()
		w.accountGeneration = generation
		credentialRevision = revision
		w.codexAccounts, w.claudeAccounts = schedulerAccountsByProvider(w.initialAccounts)
	}
	// Start with optimistic fallback scores so the proxy begins accepting
	// connections immediately. Blocking startup on a synchronous usage fetch
	// (an OAuth refresh per account) stalls socket-activated connections during
	// a deploy restart, so the real scores are fetched in the background and
	// swapped in once ready. Per-request 401/429 failover covers the brief
	// window before fresh scores land.
	//
	// Both scheduler pools are seeded, Codex and Claude (PATCHES.md §9); the
	// keyed and credential-only providers stay out (see fallbackScores).
	w.schedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(fallbackScores(append(append([]accounts.Account(nil), w.codexAccounts...), w.claudeAccounts...))))
	w.schedulerRef.AdvanceAccountGenerationWithAccounts(w.accountGeneration, credentialRevision, initialSchedulerCredentialAccounts(w.initialAccounts))
	// Route Claude on the previous worker's saved windows until the first live
	// sweep; without them every Claude account reads as fully healthy at
	// start. This runs before the Codex startup score tasks begin, so it can
	// neither overwrite their fresh scores nor invalidate their publication.
	if seeded := (proxy.Server{AccountRef: w.accountRef, SchedulerRef: w.schedulerRef, Logger: slog.Default()}).SeedScoresFromRestoredUsage(time.Now()); seeded > 0 {
		slog.Info("seeded Claude usage scores from the saved snapshot", "accounts", seeded)
	}
	// Beside the other state, in the folder of --sessions (PATCHES §156.2).
	w.sessionBurnFile = filepath.Join(filepath.Dir(*w.sessionPath), "session-burn.json")
	proxy.Server{SchedulerRef: w.schedulerRef, SessionBurnFile: w.sessionBurnFile, Logger: slog.Default()}.RestoreSessionBurn(time.Now())
	return nil
}

// publishStartupScores overlays one startup sweep's scores onto the shared
// scheduler. It merges rather than replaces because the Codex startup
// coordinator publishes concurrently, and it retries a score-revision conflict
// at the current revision: a concurrent publication for other accounts does
// not invalidate these measurements. A changed account generation does, and
// discards them.
func publishStartupScores(ref *selectacct.SchedulerRef, scores []selectacct.Score, generation uint64) bool {
	for attempt := 0; attempt < srAutoSwitchPublishAttempts; attempt++ {
		if _, published := ref.MergeScoresForAccountGenerationAtScoreRevision(scores, generation, ref.ScoreRevision()); published {
			return true
		}
	}
	return false
}

func schedulerAccountsByProvider(all []accounts.Account) (codex, claude []accounts.Account) {
	for _, account := range all {
		switch account.Provider {
		case accounts.ProviderCodex:
			codex = append(codex, account)
		case accounts.ProviderClaude:
			claude = append(claude, account)
		}
	}
	return codex, claude
}

func initialSchedulerCredentialAccounts(all []accounts.Account) []accounts.Account {
	return proxy.SchedulerAccounts(all)
}

// requiresStartupScoreReadiness keeps non-Codex-only servers available. The
// startup scorer intentionally ignores API-key and non-Codex accounts, so an
// empty Codex OAuth set has no score sweep that can make the server ready.
func requiresStartupScoreReadiness(all []accounts.Account) bool {
	return len(codexOAuthAccounts(all)) > 0
}

func usageScoreTTLForServe(fetchUsage bool, ttl time.Duration) time.Duration {
	if !fetchUsage {
		return 0
	}
	return ttl
}

// shouldStartStandaloneUsageFetch reports whether serve's one-shot startup
// fetch must cover Codex too. With auto-switch on, the startup coordinator
// owns the Codex sweep and the one-shot fetch covers only Claude.
func shouldStartStandaloneUsageFetch(fetchUsage, credentialBrokerConfigured bool, switchInterval time.Duration) bool {
	return fetchUsage && !credentialBrokerConfigured && switchInterval <= 0
}

// fallbackScores seeds the two scheduler pools, Codex and Claude, with
// optimistic scores until the first sweep lands. Keyed and credential-only
// providers (Kimi, Grok, Qwen, ...) are left out: they are not
// routed by these pools.
func fallbackScores(poolAccounts []accounts.Account) []selectacct.Score {
	scores := make([]selectacct.Score, 0, len(poolAccounts))
	for _, account := range poolAccounts {
		if account.Provider != accounts.ProviderCodex && account.Provider != accounts.ProviderClaude {
			continue
		}
		headroom := 1.0
		if account.AuthMode == accounts.AuthModeAPIKey {
			headroom = 0.01
		}
		scores = append(scores, selectacct.Score{AccountID: account.ID, Provider: account.Provider, Headroom: headroom, ShortHeadroom: headroom})
	}
	return scores
}

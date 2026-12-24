package main

import (
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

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

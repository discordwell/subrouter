package proxy

import (
	"cmp"
	"context"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// The budget model ranks on an account's usage windows, and these give a server, or
// the page of a box that a test plays, the ones behind hand-written scores.

// windowsOf is the week of score, and its five-hour window where it has one, or
// nothing for a score without a week.
func windowsOf(score selectacct.Score, now time.Time) []accounts.UsageWindow {
	switch {
	case score.WeeklyUnstarted:
		return []accounts.UsageWindow{{Name: "7d", LimitWindowSeconds: 7 * 24 * 3600, ResetAfterSeconds: 7 * 24 * 3600}}
	case score.WeeklyResetAt.IsZero():
		return nil
	}
	left := cmp.Or(score.WeeklyRemaining, score.WeeklyHeadroom)
	windows := []accounts.UsageWindow{{Name: "7d", UsedPercent: 100 * (1 - left), LimitWindowSeconds: 7 * 24 * 3600,
		ResetAfterSeconds: int64(score.WeeklyResetAt.Sub(now) / time.Second), ResetAt: score.WeeklyResetAt}}
	if score.ShortWindowSeconds > 0 {
		windows = append(windows, accounts.UsageWindow{Name: "5h", UsedPercent: 100 * (1 - score.ShortHeadroom), LimitWindowSeconds: score.ShortWindowSeconds,
			ResetAfterSeconds: score.ShortResetAfterSeconds, ResetAt: now.Add(time.Duration(score.ShortResetAfterSeconds) * time.Second)})
	}
	if fable, ok := score.ModelScores[selectacct.ModelKey(models.Fable)]; ok && score.Provider == accounts.ProviderClaude {
		windows = append(windows, accounts.UsageWindow{Name: fableWindow, Feature: models.Fable, UsedPercent: 100 * (1 - fable.Headroom),
			LimitWindowSeconds: 7 * 24 * 3600, ResetAfterSeconds: int64(score.WeeklyResetAt.Sub(now) / time.Second), ResetAt: score.WeeklyResetAt})
	}
	return windows
}

// rowOf is the account's row of usage-status with those windows.
func rowOf(score selectacct.Score, provider accounts.Provider, now time.Time) AccountUsageStatus {
	row := AccountUsageStatus{Windows: windowsOf(score, now), UsageFetchedAt: now}
	row.ID, row.Provider, row.AuthMode, row.AuthChecked, row.AuthValid = score.AccountID, provider, accounts.AuthModeOAuth, true, true
	return row
}

// budgetsOf is what each of scores holds, for a scheduler that a test makes itself.
func budgetsOf(scores []selectacct.Score, now time.Time) map[string]*budget.Account {
	out := map[string]*budget.Account{}
	for _, score := range scores {
		if holds := budgetAccount(rowOf(score, score.Provider, now), "", now); holds != nil {
			out[selectacct.ScoreKey(score.Provider, score.AccountID)] = holds
		}
	}
	return out
}

// readingsOf is what a daemon has read last when scores are what its accounts have.
func readingsOf(scores []selectacct.Score) map[string]usageStatusSnapshot {
	now, out := time.Now(), map[string]usageStatusSnapshot{}
	for _, score := range scores {
		row := rowOf(score, score.Provider, now)
		out[row.ID+"\x00"+string(row.Provider)] = usageStatusSnapshot{status: row, at: now}
	}
	return out
}

// readAs has server hold its accounts as a daemon does, and have read of each what
// its score says.
func readAs(t *testing.T, server *Server, scores []selectacct.Score) {
	t.Helper()
	ref := &AccountRef{accounts: server.Accounts, store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: agentclaude.Store{Dir: t.TempDir()},
		lastGoodUsage: readingsOf(scores)}
	server.AccountRef, server.Accounts = ref, nil
	if server.RefreshAccountFn == nil {
		server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil }
	}
}

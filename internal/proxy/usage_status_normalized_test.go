package proxy

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// Raw windows carry the provider's own names, and a reader that looked for "7d"
// on a Codex row reported five untouched Pro accounts as spent. So usage-status
// publishes the scheduler's own view, with the Fable week apart from the
// account's, which the laptop and scripts read, and nothing at all for an
// account that nobody measured.
func TestNormalizedUsageIsProviderIndependent(t *testing.T) {
	claude := selectacct.ScoreFromLimitWindowsAt("claude-acct", 0, claudeWindows(10, 100, 0), time.Now())
	claude.Provider = accounts.ProviderClaude
	server := Server{Scheduler: selectacct.NewScheduler([]selectacct.Score{
		claude, {AccountID: "codex-acct", Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1, Fresh: true},
	})}
	got := map[string]*NormalizedUsage{}
	for _, status := range server.withNormalizedUsage([]AccountUsageStatus{
		{AccountStatus: AccountStatus{ID: "claude-acct", Provider: accounts.ProviderClaude}},
		{AccountStatus: AccountStatus{ID: "codex-acct", Provider: accounts.ProviderCodex}},
		{AccountStatus: AccountStatus{ID: "never-scored", Provider: accounts.ProviderCodex}},
	}) {
		got[status.ID] = status.Normalized
	}
	if codex := got["codex-acct"]; codex == nil || codex.Headroom != 1 || !codex.Usable {
		t.Errorf("an untouched Codex account reads as %+v", codex)
	}
	if got["never-scored"] != nil {
		t.Errorf("an account that nobody measured reads as %+v", got["never-scored"])
	}
	if usage := got["claude-acct"]; usage == nil || !usage.Usable || usage.Pools["claudefable"] == nil || usage.Pools["claudefable"].Usable {
		t.Errorf("an account with 90%% of its week left and its Fable week spent reads as %+v", usage)
	}
}

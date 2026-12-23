package proxy

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// The request-time exhaustion overlay decorates a copy of the rows it is
// given. Those rows share their Windows arrays with the usage-status cache
// (and its last-good snapshots), so replacing the measured Fable window in
// place wrote the synthetic 100% into the cache itself: the next cached read
// republished it as a Fresh score, and it was persisted.
func TestRequestTimeExhaustionOverlayLeavesTheCachedWindowsAlone(t *testing.T) {
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	ref.MarkExhaustedUntil(accounts.ProviderClaude, "claude@example.com", "", time.Now().Add(2*time.Hour))
	measured := []accounts.UsageWindow{
		{Name: "5h", UsedPercent: 10, LimitWindowSeconds: 5 * 60 * 60},
		{Name: agentclaude.FableWindowName, Feature: agentclaude.FableFeature, UsedPercent: 20, LimitWindowSeconds: 7 * 24 * 60 * 60},
	}
	cached := []AccountUsageStatus{{
		AccountStatus: AccountStatus{ID: "claude@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		Windows:       measured,
	}}

	out := Server{SchedulerRef: ref}.withRequestTimeExhaustionWindows(cached)

	var overlaid accounts.UsageWindow
	for _, window := range out[0].Windows {
		if window.Name == agentclaude.FableWindowName {
			overlaid = window
		}
	}
	if overlaid.UsedPercent != 100 || overlaid.Feature != agentclaude.FableModel {
		t.Fatalf("overlay window = %+v, want the saturated request-time window", overlaid)
	}
	if got := cached[0].Windows[1]; got.UsedPercent != 20 || got.Feature != agentclaude.FableFeature {
		t.Fatalf("cached Fable window = %+v; the overlay wrote into the caller's array", got)
	}
	if got := measured[1]; got.UsedPercent != 20 {
		t.Fatalf("measured window = %+v; the overlay wrote into the shared array", got)
	}
}

// A mark that keeps an account out stands among the meters as a spent one. The
// row carries the meters as they were read beside it, and says when the mark
// is a login that no longer works: `sr status` showed such an account as out
// of Fable, and a Codex account whose five hours were spent as out of its week.
func TestARowSaysWhatItsMarkCovers(t *testing.T) {
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	week := []accounts.UsageWindow{{Name: "7d", UsedPercent: 30, LimitWindowSeconds: 7 * 24 * 60 * 60}}
	var rows []AccountUsageStatus
	var loaded []accounts.Account
	for _, id := range []string{"spent", "refused", "well"} {
		rows = append(rows, AccountUsageStatus{Windows: week,
			AccountStatus: AccountStatus{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}})
		loaded = append(loaded, accounts.Account{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth})
	}
	if !ref.MarkCredentialExhaustedForSnapshot(accounts.ProviderCodex, "refused", loaded[1].CredentialIdentity(), time.Now().Add(time.Hour), nil, 1, 1, loaded) {
		t.Fatal("the refused login was not marked")
	}
	ref.MarkExhaustedUntil(accounts.ProviderCodex, "spent", "", time.Now().Add(time.Hour))

	out := Server{SchedulerRef: ref}.withRequestTimeExhaustionWindows(rows)

	for i, want := range []struct {
		windows, measured int
		unusable          bool
	}{{2, 1, false}, {2, 1, true}, {1, 0, false}} {
		row := out[i]
		if len(row.Windows) != want.windows || len(row.MeasuredWindows) != want.measured || (row.LoginUnusable != "") != want.unusable {
			t.Errorf("%s: windows %v, measured %v, login %q", row.ID, row.Windows, row.MeasuredWindows, row.LoginUnusable)
		}
	}
	// An account that was never read has a mark and no meter, and says so.
	rows[0].Windows = nil
	if row := (Server{SchedulerRef: ref}).withRequestTimeExhaustionWindows(rows)[0]; row.MeasuredWindows == nil || len(row.MeasuredWindows) != 0 {
		t.Errorf("measured = %#v, want an empty list", row.MeasuredWindows)
	}
}

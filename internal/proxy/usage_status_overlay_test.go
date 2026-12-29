package proxy

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// A mark that keeps an account out stands among its meters as a spent one, on this page alone: it was once written over the
// figures that were read, and then passed for a reading. The row has those beside it, and says when the mark is a login that no
// longer works: `sr status` showed such an account as out of Fable, and one whose five hours were spent as out of its week.
func TestARowSaysWhatItsMarkCovers(t *testing.T) {
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	read := []accounts.UsageWindow{{Name: "7d", UsedPercent: 30, LimitWindowSeconds: 7 * 24 * 60 * 60}, {Name: fableWindow, Feature: models.Fable, UsedPercent: 20, LimitWindowSeconds: 7 * 24 * 60 * 60}}
	var rows []AccountUsageStatus
	var loaded []accounts.Account
	for id, provider := range map[string]accounts.Provider{"spent": accounts.ProviderCodex, "refused": accounts.ProviderCodex, "well": accounts.ProviderCodex, "no Fable": accounts.ProviderClaude, "unread": accounts.ProviderCodex} {
		row := AccountUsageStatus{AccountStatus: AccountStatus{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth}, Windows: read[:1]}
		switch id {
		case "no Fable":
			row.Windows = read
		case "unread":
			row.Windows = nil
		}
		rows, loaded = append(rows, row), append(loaded, accounts.Account{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth})
		if id == "spent" || id == "no Fable" || id == "unread" {
			ref.MarkExhaustedUntil(provider, id, "", time.Now().Add(time.Hour))
		}
	}
	server := Server{SchedulerRef: ref, AccountRef: &AccountRef{accounts: loaded}}.normalized()
	for _, account := range loaded {
		if account.ID == "refused" {
			server.markAccountExhaustedCredentialForAccount(account)
		}
	}
	for _, row := range server.withRequestTimeExhaustionWindows(server.withLogins(rows)) {
		want := map[string]struct {
			windows, measured int
			unusable          bool
		}{"spent": {2, 1, false}, "refused": {2, 1, true}, "well": {1, 0, false}, "no Fable": {2, 2, false}, "unread": {1, 0, false}}[row.ID]
		marked := 0
		for _, window := range row.Windows {
			if window.UsedPercent == 100 {
				marked++
			}
		}
		if len(row.Windows) != want.windows || len(row.MeasuredWindows) != want.measured || (row.MeasuredWindows == nil) != (row.ID == "well") || (row.LoginUnusable != "") != want.unusable || (marked == 1) != (row.ID != "well") {
			t.Errorf("%s: windows %v, measured %#v, login %q", row.ID, row.Windows, row.MeasuredWindows, row.LoginUnusable)
		}
	}
	if read[0].UsedPercent != 30 || read[1].UsedPercent != 20 {
		t.Errorf("the mark was written over what was read: %v", read)
	}
}

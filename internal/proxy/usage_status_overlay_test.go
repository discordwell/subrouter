package proxy

import (
	"reflect"
	"slices"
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
	week := accounts.UsageWindow{Name: "7d", UsedPercent: 30, LimitWindowSeconds: 7 * 24 * 60 * 60}
	fable := accounts.UsageWindow{Name: fableWindow, Feature: models.Fable, UsedPercent: 20, LimitWindowSeconds: 7 * 24 * 60 * 60}
	for name, c := range map[string]struct {
		provider        accounts.Provider
		read            []accounts.UsageWindow
		spent, refused  bool     // what a turn heard since
		shown, measured []string // the meters of the row, "!" for one that is spent, and those that it says were read
	}{
		"nothing happened":         {provider: accounts.ProviderCodex, read: []accounts.UsageWindow{week}, shown: []string{"7d"}},
		"it is spent":              {provider: accounts.ProviderCodex, read: []accounts.UsageWindow{week}, spent: true, shown: []string{"7d", "request-limit!"}, measured: []string{"7d"}},
		"it is spent, and unread":  {provider: accounts.ProviderCodex, spent: true, shown: []string{"request-limit!"}, measured: []string{}},
		"its login is refused":     {provider: accounts.ProviderCodex, read: []accounts.UsageWindow{week}, refused: true, shown: []string{"7d", "request-limit!"}, measured: []string{"7d"}},
		"it is out of Fable, read": {provider: accounts.ProviderClaude, read: []accounts.UsageWindow{week, fable}, spent: true, shown: []string{"7d", fableWindow + "!"}, measured: []string{"7d", fableWindow}},
	} {
		account := accounts.Account{ID: "a", Provider: c.provider, AuthMode: accounts.AuthModeOAuth}
		server := Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), AccountRef: &AccountRef{accounts: []accounts.Account{account}}}.normalized()
		if c.spent {
			server.SchedulerRef.MarkExhaustedUntil(c.provider, "a", "", time.Now().Add(time.Hour))
		}
		if c.refused {
			server.markAccountExhaustedCredentialForAccount(account)
		}
		before := slices.Clone(c.read)
		row := server.withRequestTimeExhaustionWindows(server.withLogins([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: "a", Provider: c.provider, AuthMode: accounts.AuthModeOAuth}, Windows: c.read}}))[0]
		names := func(windows []accounts.UsageWindow) (names []string) {
			for _, window := range windows {
				names = append(names, window.Name+map[bool]string{true: "!"}[window.UsedPercent == 100])
			}
			return names
		}
		if shown, measured := names(row.Windows), names(row.MeasuredWindows); !slices.Equal(shown, c.shown) || !slices.Equal(measured, c.measured) || (row.MeasuredWindows == nil) != (c.measured == nil) {
			t.Errorf("%s: the row shows %q and read were %q, want %q and %q", name, shown, measured, c.shown, c.measured)
		}
		if (row.LoginUnusable != "") != c.refused {
			t.Errorf("%s: of the login it says %q", name, row.LoginUnusable)
		}
		if !reflect.DeepEqual(c.read, before) {
			t.Errorf("%s: the mark was written over what was read: %v", name, c.read)
		}
	}
}

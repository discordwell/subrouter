package proxy

import (
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agy"
)

// ProviderGoogle is Google's own program (internal/agy) on a page of accounts. Its login serves in that program alone, so none of its
// accounts is in the pool, and no turn goes there from here.
const ProviderGoogle accounts.Provider = "google"

// withGoogle adds the login that Google's program has on this machine to the rows of the page, from its last answer on the disk. It comes
// last, when everything that chooses by the rows has read them, and a tenant does not see it.
func (s Server) withGoogle(rows []AccountUsageStatus) []AccountUsageStatus {
	usage := agy.Last().Known()
	if usage == nil || s.tenantControlAuthorized {
		return rows
	}
	row := AccountUsageStatus{AccountStatus: AccountStatus{ID: string(ProviderGoogle) + ":" + agy.Program, Provider: ProviderGoogle, AuthMode: accounts.AuthModeOAuth, Label: agy.Program, Source: agy.Program},
		UsageFetchedAt: usage.ReadAt, Windows: googleWindows(*usage, time.Now())}
	row.AuthChecked, row.AuthValid = len(row.Windows) > 0, len(row.Windows) > 0 // agy has figures only for a login that works
	return append(rows, row)
}

// googleWindows leaves out a limit to which agy puts no figure: in a window it would be a full one. Those of the models of others that
// agy offers have a feature, as the limit of a model has, so that they don't count for the account.
func googleWindows(usage agy.Usage, now time.Time) (windows []accounts.UsageWindow) {
	for _, limit := range usage.Limits {
		if limit.LeftPct == nil {
			continue
		}
		length := 5 * time.Hour
		if strings.HasSuffix(limit.ID, "-weekly") {
			length = 7 * 24 * time.Hour
		}
		window := accounts.UsageWindow{Name: limit.ID, UsedPercent: 100 - *limit.LeftPct, LimitWindowSeconds: int64(length / time.Second), ResetAt: limit.BackAt}
		if group, _, _ := strings.Cut(limit.ID, "-"); group != "gemini" {
			window.Feature = group
		}
		if !limit.BackAt.IsZero() {
			window.ResetAfterSeconds = int64(limit.BackAt.Sub(usage.ReadAt) / time.Second)
		}
		windows = append(windows, window)
	}
	return accounts.ResetsAsOf(windows, now)
}

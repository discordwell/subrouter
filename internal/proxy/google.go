package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agy"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/selectacct"
)

// ProviderGoogle is Google's own program (internal/agy) on a page of accounts. A login of it serves in that program alone, so none of its
// accounts is in the pool, and no turn goes there from here.
const ProviderGoogle accounts.Provider = "google"

// withGoogle adds the accounts of Google's program on this machine to the rows of the page, from what it said last. They come last, when
// everything that chooses by the rows has read them, and a tenant does not see them.
func (s Server) withGoogle(rows []AccountUsageStatus) []AccountUsageStatus {
	if s.tenantControlAuthorized {
		return rows
	}
	return append(rows, googleRows(time.Now())...)
}

func googleRows(now time.Time) (rows []AccountUsageStatus) {
	book, running := agy.Accounts(), agy.Running()
	for _, account := range book.Every() {
		usage := account.Last()
		row := googleRow(account, usage, now)
		row.ID = string(ProviderGoogle) + ":" + book.ID(account) // no other machine has it
		row.ActiveSessions = running[account]
		why, fix := book.Bars(account)
		switch {
		case book.Closed[account] != "":
			row.QuotaStatus = "closed by Google"
		case why != "":
			row.QuotaStatus = "stands still"
		case usage.Known() == nil && len(book.Further) == 0:
			continue // agy is missing here, or nobody is signed in to it
		case usage.SignedOut:
			row.QuotaStatus, why, fix = "signed out", "nobody is signed in", "sr google add "+account.String()
		}
		if row.AuthChecked = len(row.Windows) > 0; why == "" {
			row.AuthValid = row.AuthChecked // agy has figures only for a login that works
		} else {
			row.Error = why + ". What mends it: " + fix
		}
		rows = append(rows, row)
	}
	return rows
}

func googleRow(account agy.Account, usage agy.Usage, now time.Time) AccountUsageStatus {
	return AccountUsageStatus{AccountStatus: AccountStatus{ID: account.String(), Provider: ProviderGoogle, AuthMode: accounts.AuthModeOAuth, Label: account.String(), Source: agy.Program},
		UsageFetchedAt: usage.ReadAt, Windows: googleWindows(usage, now)}
}

// googleWindows leaves out a limit to which agy puts no figure: in a window it would be a full one. Those of the models of others that
// agy offers have a feature, as the limit of a model has, so that they don't count for the account.
func googleWindows(usage agy.Usage, now time.Time) (windows []accounts.UsageWindow) {
	for _, limit := range usage.Limits {
		if limit.LeftPct == nil {
			continue
		}
		length := 5 * time.Hour
		if limit.Weekly() {
			length = 7 * 24 * time.Hour
		}
		window := accounts.UsageWindow{Name: limit.ID, UsedPercent: 100 - *limit.LeftPct, LimitWindowSeconds: int64(length / time.Second), ResetAt: limit.BackAt}
		if limit.Group() != agy.Gemini {
			window.Feature = limit.Group()
		}
		if !limit.BackAt.IsZero() {
			window.ResetAfterSeconds = int64(limit.BackAt.Sub(usage.ReadAt) / time.Second)
		}
		windows = append(windows, window)
	}
	return accounts.ResetsAsOf(windows, now)
}

// PickGoogle is the account of Google's program on which a chat with this model begins, by the ranking of Claude's and Codex's accounts.
// usage is what each has left. One whose figures nobody knows is neither empty nor full there, and a spent one comes after every other.
func PickGoogle(usage map[agy.Account]agy.Usage, model string, now time.Time) (agy.Account, error) {
	var candidates []accounts.Account
	var scores []selectacct.Score
	budgets, live, running, by := map[string]*budget.Account{}, map[string]int{}, agy.Running(), map[string]agy.Account{}
	for account, u := range usage {
		u.Limits = u.Of(model)
		row := googleRow(account, u, now)
		for i := range row.Windows {
			row.Windows[i].Feature = "" // here they are the account's
		}
		key := selectacct.ScoreKey(ProviderGoogle, row.ID)
		candidates = append(candidates, accounts.Account{ID: row.ID, Provider: ProviderGoogle, AuthMode: row.AuthMode})
		by[row.ID], live[key] = account, running[account]
		if len(row.Windows) > 0 {
			scores = append(scores, ScoreFromUsageWindowsAt(ProviderGoogle, row.ID, row.Windows, now))
			budgets[key] = budgetAccount(row, "", now)
		}
	}
	chosen, err := selectacct.NewScheduler(scores).WithClock(func() time.Time { return now }).WithBudgets(budgets).WithLiveSessionCounts(live).Pick(candidates)
	return by[chosen.ID], err
}

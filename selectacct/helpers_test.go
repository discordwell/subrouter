package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// claudePoolWindows builds the window set a real Claude account produces after
// the proxy's base-window duplication: account-wide 5h/7d windows, the three
// feature weeklies (fable meter carries real usage; opus/sonnet report 0%),
// and a copy of each base window inside every feature pool.
func claudePoolWindows(generalUsedPct, fableUsedPct, shortUsedPct float64, weeklyResetSeconds, shortResetSeconds int64) []LimitWindow {
	const (
		fiveHour = int64(5 * 60 * 60)
		sevenDay = int64(7 * 24 * 60 * 60)
	)
	base := []LimitWindow{
		{Name: "5h", UsedPercent: shortUsedPct, LimitWindowSeconds: fiveHour, ResetAfterSeconds: shortResetSeconds},
		{Name: "7d", UsedPercent: generalUsedPct, LimitWindowSeconds: sevenDay, ResetAfterSeconds: weeklyResetSeconds},
	}
	features := []struct {
		name    string
		feature string
		used    float64
	}{
		{"oauth-apps-weekly", "claude-fable", fableUsedPct},
		{"opus-weekly", "claude-opus", 0},
		{"sonnet-weekly", "claude-sonnet", 0},
	}
	windows := append([]LimitWindow(nil), base...)
	for _, f := range features {
		windows = append(windows, LimitWindow{Name: f.name, UsedPercent: f.used, LimitWindowSeconds: sevenDay, ResetAfterSeconds: weeklyResetSeconds, Feature: f.feature})
		for _, b := range base {
			dup := b
			dup.Feature = f.feature
			windows = append(windows, dup)
		}
	}
	return windows
}

func claudeScore(id string, windows []LimitWindow) Score {
	score := ScoreFromLimitWindowsAt(id, 0, windows, time.Now())
	score.Provider = account.ProviderClaude
	return score
}

func claudeAccount(id string) account.Account {
	return account.Account{ID: id, Provider: account.ProviderClaude, AuthMode: account.AuthModeOAuth, Token: "x"}
}

func pickID(t *testing.T, scheduler Scheduler, ids ...string) string {
	t.Helper()
	accts := make([]account.Account, 0, len(ids))
	for _, id := range ids {
		accts = append(accts, claudeAccount(id))
	}
	picked, err := scheduler.Pick(accts)
	if err != nil {
		t.Fatal(err)
	}
	return picked.ID
}

const (
	fourDays = int64(4 * 24 * 60 * 60)
	twoHours = int64(2 * 60 * 60)
)

// onBudget is a scheduler over scores with the week of each as its budget.
func onBudget(scores ...Score) Scheduler {
	budgets := map[string]*budget.Account{}
	for _, score := range scores {
		if !score.WeeklyResetAt.IsZero() {
			budgets[ScoreKey(score.Provider, score.AccountID)] = &budget.Account{ID: score.AccountID, Meters: []budget.Meter{{
				Size: 1, Left: score.WeeklyHeadroom, Window: budgetWeek, Refills: score.WeeklyResetAt}}}
		}
	}
	return NewScheduler(scores).WithBudgets(budgets)
}

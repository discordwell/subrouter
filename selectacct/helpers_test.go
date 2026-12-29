package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

const (
	budgetWeek  = 7 * 24 * time.Hour
	weekSeconds = int64(budgetWeek / time.Second)
	fiveHours   = int64(5 * 60 * 60)
)

// limit is what a usage page says of one: how much of it is used, in percent, and when it rolls.
type limit struct {
	used float64
	in   time.Duration
}

func (l limit) window(name, model string, length int64) LimitWindow {
	return LimitWindow{Name: name, Feature: model, UsedPercent: l.used, LimitWindowSeconds: length, ResetAfterSeconds: int64(l.in / time.Second)}
}

// claudeSeat is a Claude account as the proxy reads its page: Fable has a week of its own, Opus one that says nothing of its roll,
// and each of the account's own limits counts for both. A five that is empty is not on the page.
func claudeSeat(id string, five, week, fable limit, now time.Time) Score {
	windows := []LimitWindow{week.window("7d", "", weekSeconds)}
	if five != (limit{}) {
		windows = append(windows, five.window("5h", "", fiveHours))
	}
	for _, w := range windows[:len(windows):len(windows)] {
		for _, w.Feature = range []string{"claude-fable", "claude-opus"} {
			windows = append(windows, w)
		}
	}
	windows = append(windows, fable.window("oauth-apps-weekly", "claude-fable", weekSeconds), limit{}.window("opus-weekly", "claude-opus", weekSeconds))
	score := ScoreFromLimitWindowsAt(id, 0, windows, now)
	score.Provider, score.Fresh = account.ProviderClaude, true
	return score
}

// codexWindows is the page of a Codex plan since 2026-07-12: one week, and one for Spark.
func codexWindows(usedPercent float64, resetAfterSeconds int64) []LimitWindow {
	return []LimitWindow{
		{Name: "primary", UsedPercent: usedPercent, LimitWindowSeconds: weekSeconds, ResetAfterSeconds: resetAfterSeconds},
		{Name: "GPT-5.3-Codex-Spark/primary", Feature: "GPT-5.3-Codex-Spark", LimitWindowSeconds: weekSeconds, ResetAfterSeconds: weekSeconds},
	}
}

func oauth(provider account.Provider, id string) account.Account {
	return account.Account{ID: id, Provider: provider, AuthMode: account.AuthModeOAuth}
}

func pickID(t *testing.T, scheduler Scheduler, accounts ...account.Account) string {
	t.Helper()
	picked, err := scheduler.Pick(accounts)
	if err != nil {
		t.Fatal(err)
	}
	return picked.ID
}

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

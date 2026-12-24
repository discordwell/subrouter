package proxy

import (
	"log/slog"
	"math"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// warnFableMetersDisagree logs a usage answer whose limits[] Fable row and
// seven_day_oauth_apps differ by more than a point. The Fable window is built
// from the row; the log is how a deployed daemon tells us whether the two
// were ever the same bucket.
func warnFableMetersDisagree(accountID string, usage *agentclaude.UsageResponse) {
	row := usage.FableLimitRow()
	if row == nil { // or there is no answer: a setup token gets none
		return
	}
	apps := usage.SevenDayOAuthApps
	if apps == nil || apps.Utilization == nil || math.Abs(*row.Utilization-*apps.Utilization) <= 1 {
		return
	}
	slog.Warn("claude fable meter: the limits[] Fable row and seven_day_oauth_apps disagree; the Fable window uses the row",
		"account", accountID,
		"limits_row_percent", *row.Utilization, "limits_row_resets_at", row.ResetsAt,
		"seven_day_oauth_apps_percent", *apps.Utilization, "seven_day_oauth_apps_resets_at", apps.ResetsAt)
}

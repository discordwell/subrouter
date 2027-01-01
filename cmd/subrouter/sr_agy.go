package main

import (
	"time"

	"github.com/discordwell/subrouter/internal/agy"
	"github.com/discordwell/subrouter/internal/proxy"
)

// agyCommand is the hidden command that asks Google's program what is left on the accounts that it names.
const agyCommand = "__agy-usage"

// renewAgyUsage has a process of its own ask Google's program, for the next look: agy takes seconds to answer. Only a page that is
// printed at a terminal calls it, so nobody asks Google while no person looks.
func renewAgyUsage() {
	words := []string{agyCommand}
	for _, account := range agy.Accounts().Open() {
		if account.Claim(agy.Serves) {
			words = append(words, account.String())
		}
	}
	if len(words) > 1 {
		startItself(words...)
	}
}

// withOthersInAgy gives the other models that Google's program offers, Claude's and GPT's, a line of their own below the account: they
// have limits of their own there.
func withOthersInAgy(rows []srUsageRow) (lines []srUsageRow) {
	for _, row := range rows {
		lines = append(lines, row)
		if usageProvider(row) != proxy.ProviderGoogle {
			continue
		}
		others := row
		others.displayAccount, others.windows, others.running, others.readAt, others.err = displayUsageAccountName(row)+" · Claude and GPT", nil, 0, time.Time{}, nil
		for _, window := range row.windows {
			if window.Feature != "" {
				window.Feature = ""
				others.windows = append(others.windows, window)
			}
		}
		if others.windows != nil {
			lines = append(lines, others)
		}
	}
	return lines
}

// withAge says from when the figures of Google's program are, once they are older than a look at a terminal lets them get. A limit that
// is used up is so until it is back, however old the figure is.
func withAge(row srUsageRow, spent usageGridCell) usageGridCell {
	if spent.Text != "" || row.readAt.IsZero() || time.Since(row.readAt) < agy.Serves {
		return spent
	}
	return usageGridCell{Text: "as of " + clockWords(row.readAt, time.Now()), Style: ansiDim}
}

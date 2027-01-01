package main

import (
	"os"
	"os/exec"
	"time"

	"github.com/discordwell/subrouter/internal/agy"
	"github.com/discordwell/subrouter/internal/proxy"
)

const (
	// agyCommand is the hidden command that asks Google's program what is left.
	agyCommand = "__agy-usage"
	// agyEvery is how long an answer of agy serves, and how long nobody asks it again when none came. It is about as often as a person looks.
	agyEvery = 5 * time.Minute
)

// renewAgyUsage has a process of its own ask Google's program, for the next look: agy takes seconds to answer. Only a page that is
// printed at a terminal calls it, so nobody asks Google while no person looks.
func renewAgyUsage() {
	if !agy.Claim(agyEvery) {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	child := exec.Command(self, agyCommand)
	child.Dir = os.TempDir() // not in the folder of the person, who may want it gone
	agy.Apart(child)
	_ = child.Start()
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
		others.displayAccount, others.windows = displayUsageAccountName(row)+" · Claude and GPT", nil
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
	if spent.Text != "" || row.readAt.IsZero() || time.Since(row.readAt) < agyEvery {
		return spent
	}
	return usageGridCell{Text: "as of " + clockWords(row.readAt, time.Now()), Style: ansiDim}
}

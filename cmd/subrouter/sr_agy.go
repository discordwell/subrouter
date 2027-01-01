package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/agy"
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

// printAgyUsage prints nothing where agy is missing or nobody is signed in to it.
func printAgyUsage(out io.Writer, usage agy.Usage, now time.Time) {
	if len(usage.Limits) == 0 {
		return
	}
	fmt.Fprintf(out, "Google's own program (sr agy), as of %s:\n", clockWords(usage.ReadAt, now))
	for _, limit := range usage.Limits {
		left := "it does not say"
		if limit.LeftPct != nil {
			left = fmt.Sprintf("%.0f%% left", *limit.LeftPct)
		}
		if !limit.BackAt.IsZero() && (limit.LeftPct == nil || *limit.LeftPct < 100) {
			left += ", full again " + clockWords(limit.BackAt, now)
		}
		fmt.Fprintf(out, "  %-27s%s\n", agyLimitWords(limit.ID), left)
	}
	fmt.Fprintln(out)
}

func agyLimitWords(id string) string {
	return strings.NewReplacer("gemini-", "Gemini, ", "3p-", "Claude and GPT, ", "weekly", "the week", "5h", "5 hours").Replace(id)
}

package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/agy"
)

const (
	// agyWait is how long a page waits for agy, from the start of the command: the daemon is asked meanwhile.
	agyWait = 2 * time.Second
	// agyEvery is how long an answer of agy serves, and how long nobody asks it again when none came. It is about as often as a person looks.
	agyEvery = 5 * time.Minute
)

// startAgyRead asks Google's program what is left, while the command does the rest. What it returns waits for the answer.
func startAgyRead(ctx context.Context) (answer func() agy.Usage) {
	if last := agy.Last(); time.Since(last.AskedAt) < agyEvery {
		return func() agy.Usage { return last }
	}
	read := make(chan agy.Usage, 1)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, agyWait)
		defer cancel()
		usage, _ := agy.Ask(ctx) // the last answer, when none comes
		read <- usage
	}()
	return func() agy.Usage { return <-read }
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

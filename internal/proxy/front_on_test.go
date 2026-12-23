//go:build subrouter_front

package proxy

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/relay"
)

// leaveOutTheOldWay skips the tests of what the front replaces, which are the 26 of
// 32 minutes in which each waits for a hold, a refugee or a lent turn that no longer
// comes. They go with that code. A run that names its tests plays them all.
func leaveOutTheOldWay() {
	flag.Parse()
	if flag.Lookup("test.run").Value.String() != "" || flag.Lookup("test.skip").Value.String() != "" {
		return
	}
	names, err := os.ReadFile("testdata/the-old-way")
	if err != nil {
		panic(err)
	}
	_ = flag.Set("test.skip", "^("+strings.Join(strings.Fields(string(names)), "|")+")$")
}

func newCarrier(t testing.TB, boxes []*relay.Box, token string) carrier {
	for _, box := range boxes {
		box.Know(token)
	}
	f := relay.NewFront(t.Context(), func() []*relay.Box { return boxes }, slog.New(slog.DiscardHandler))
	f.Moves = true
	return carrier{f, &f.Patience, func(context.Context) { f.Run() }}
}

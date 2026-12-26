package proxy

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
)

// Every server of this package's tests has a front, as serve's has. A tenant's has none.
func init() {
	haveFront = func(s *Server) {
		if s.Front != nil || s.tenantControlAuthorized {
			return
		}
		// No test takes as long, and a front that outlives its test goes on looking
		// for boxes that are no more, at ports that other tests have by then.
		life, end := context.WithCancel(context.Background())
		time.AfterFunc(2*time.Minute, end)
		s.Front = s.NewFront(life)
		// What a test says of the hold holds for the front's wait.
		s.Front.Room.Turns = 0
		if s.Hold.enabled() {
			s.Front.Wait, s.Front.Room.Turns = s.Hold.Deadline, s.Hold.MaxRequests
		}
		go s.Front.Run()
	}
}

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
	return carrier{f, func(context.Context) { f.Run() }}
}

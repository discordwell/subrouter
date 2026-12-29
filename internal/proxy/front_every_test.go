package proxy

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
)

// Every server of this package's tests has a front, as serve's has. A tenant's has
// none. It waits for nothing unless the test has given the server a frontWait.
func init() {
	// The first look for a name makes what every later one waits on. A test on a fake clock must not be the first.
	_, _ = net.LookupHost("localhost")
	haveFront = func(s *Server) {
		if s.Front == nil && !s.tenantControlAuthorized {
			(&frontWait{}).on(s)
		}
	}
}

// frontWait is how long the front of a test's server waits, and for how many turns.
type frontWait struct {
	Deadline    time.Duration
	MaxRequests int
}

func waitsFor(deadline time.Duration) *frontWait { return &frontWait{deadline, 8} }

// on gives s a front that waits so. No test takes as long as its life, and a front that
// outlives its test goes on looking for boxes that are no more, at ports that other
// tests have by then.
func (w *frontWait) on(s *Server) {
	if w == nil {
		return
	}
	life, end := context.WithCancel(context.Background())
	time.AfterFunc(2*time.Minute, end)
	s.Front = s.NewFront(life)
	s.Front.Wait, s.Front.Room.Turns = w.Deadline, w.MaxRequests
	go s.Front.Run()
}

func newCarrier(t testing.TB, boxes []*relay.Box, token string) carrier {
	for _, box := range boxes {
		box.Know(token)
	}
	logs := &syncBuffer{}
	f := relay.NewFront(t.Context(), func() []*relay.Box { return boxes }, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	return carrier{f, func(context.Context) { f.Run() }, boxes, logs}
}

package proxy

import (
	"context"
	"log/slog"
	"net"
	"slices"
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

// on gives s a front that waits so. No test takes as long as its life. Nobody tells it
// that its test has ended, so it ends by itself once a box of its has been silent and no
// turn has waited for five seconds. Those that went on looked for their boxes at ports that other
// tests had by then: 903 dials in one run of the package, and one test's provider got
// sixteen requests that were not its own (2026-12-29).
func (w *frontWait) on(s *Server) {
	if w == nil {
		return
	}
	life, end := context.WithTimeout(context.Background(), 2*time.Minute)
	front, boxes := s.NewFront(life), s.frontBoxes
	front.Wait, front.Room.Turns = w.Deadline, w.MaxRequests
	// It takes the machine to be online and looks up no provider to know it. Two fronts that
	// look up one name at once, one of them in a synctest world, are a fatal error in net.
	front.Elsewhere = func(context.Context) error { return nil }
	s.Front = front
	go front.Run()
	go func() {
		defer end()
		for idle := 0; idle < 5; idle++ {
			select {
			case <-life.Done():
				return
			case <-time.After(time.Second):
			}
			if front.Room.Waiting() > 0 || !slices.ContainsFunc(boxes(nil), func(b *relay.Box) bool { return !b.Silence().Began.IsZero() }) {
				idle = -1
			}
		}
	}()
}

func newCarrier(t testing.TB, boxes []*relay.Box, token string) carrier {
	for _, box := range boxes {
		box.Know(token)
	}
	logs := &syncBuffer{}
	f := relay.NewFront(t.Context(), func() []*relay.Box { return boxes }, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	return carrier{f, func(context.Context) { f.Run() }, boxes, logs}
}

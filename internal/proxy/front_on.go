//go:build subrouter_front

package proxy

import (
	"context"
	"time"
)

// In a build with the tag subrouter_front every server has a front, so that this
// package's own tests can run with it.
func (s *Server) haveFront() {
	if s.Front == nil {
		// No test takes as long, and a front that outlives its test goes on looking
		// for boxes that are no more, at ports that other tests have by then.
		life, end := context.WithCancel(context.Background())
		time.AfterFunc(2*time.Minute, end)
		s.Front = s.NewFront(life)
		s.Front.Moves = true
		// What a test says of the hold holds for the front's wait.
		if s.Hold.enabled() {
			s.Front.Wait, s.Front.Room.Turns, s.Front.Patience = s.Hold.Deadline, s.Hold.MaxRequests, max(s.PeerDownGrace, 0)
		} else {
			s.Front.Room.Turns = 0
		}
		go s.Front.Run()
	}
}

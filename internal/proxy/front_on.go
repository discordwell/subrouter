//go:build subrouter_front

package proxy

import "context"

// In a build with the tag subrouter_front every server has a front, so that this
// package's own tests can run with it.
func (s *Server) haveFront() {
	if s.Front == nil {
		s.Front = s.NewFront()
		s.Front.Moves = true
		// What a test says of the hold holds for the front's wait.
		if s.Hold.enabled() {
			s.Front.Wait, s.Front.Room.Turns, s.Front.Patience = s.Hold.Deadline, s.Hold.MaxRequests, max(s.PeerDownGrace, 0)
		} else {
			s.Front.Room.Turns = 0
		}
		go s.Front.Run(context.Background())
	}
}

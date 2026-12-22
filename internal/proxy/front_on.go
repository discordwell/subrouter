//go:build subrouter_front

package proxy

import "context"

// In a build with the tag subrouter_front every server has a front, so that this
// package's own tests can run with it.
func (s *Server) haveFront() {
	if s.Front == nil {
		s.Front = s.NewFront()
		s.Front.Moves = true
		go s.Front.Run(context.Background())
	}
}

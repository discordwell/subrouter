package standby

import (
	"context"
	"net"
	"syscall"
	"time"
)

// NoRoute has the box refuse every connection, as a tailnet address does on a
// machine that is not on that tailnet.
func (b *Box) NoRoute() {
	b.transport.DialContext = func(_ context.Context, network, _ string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.EHOSTUNREACH}
	}
}

// Age moves every box's last result back by d, as if d had passed with nothing
// reaching the box.
func (s *Set) Age(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.members {
		if !m.at.IsZero() {
			m.at = m.at.Add(-d)
		}
	}
}

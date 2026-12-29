package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// newPipePeer is a box reached over in-memory pipes, so the REAL client -- its transport and its
// timeouts -- runs on a synctest bubble's fake clock. answer writes the raw response; the request
// has already been read. Every connection is hung up, and hungUp closed, before the bubble ends.
func newPipePeer(t *testing.T, answer func(conn net.Conn, hungUp <-chan struct{})) *RemotePool {
	t.Helper()
	pool := NewRemotePool("http://peer.pipe", "", "")
	var mu sync.Mutex
	var conns []net.Conn
	hungUp := make(chan struct{})
	pool.client.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		mu.Lock()
		conns = append(conns, client, server)
		mu.Unlock()
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, req.Body)
			answer(server, hungUp)
		}()
		return client, nil
	}
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		close(hungUp)
		for _, conn := range conns {
			_ = conn.Close()
		}
		pool.client.CloseIdleConnections()
	})
	return pool
}

// Seen live on 2026-12-22: a peer whose body took more than 3 s to arrive was
// never read, and a daemon that had just restarted ranked none of its accounts.
// A decision still waits no longer than its deadline, and a body that stalls is
// given up.
func TestASlowPeersUsageBodyArrivesAfterTheDecision(t *testing.T) {
	const row = `[{"id":"a","provider":"claude"}]`
	for _, c := range []struct {
		name  string
		takes time.Duration
		read  bool
	}{
		{"10 seconds", 10 * time.Second, true},
		{"for ever", time.Hour, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			pool := newPipePeer(t, func(conn net.Conn, stop <-chan struct{}) {
				_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n[", len(row))
				select {
				case <-time.After(c.takes):
					_, _ = io.WriteString(conn, row[1:])
				case <-stop:
				}
			})
			start := time.Now()
			if usage := pool.usageForDecision(start.Add(250 * time.Millisecond)); len(usage.Body) != 0 || time.Since(start) != 250*time.Millisecond {
				t.Errorf("%s: the decision had %d bytes after %v", c.name, len(usage.Body), time.Since(start))
			}
			time.Sleep(remotePoolBackgroundReadTimeout)
			synctest.Wait()
			if usage := pool.cachedUsage(); (string(usage.Body) == row) != c.read || (usage.Err == "") != c.read {
				t.Errorf("%s: read %q (%s), want it read: %v", c.name, usage.Body, usage.Err, c.read)
			}
		})
	}
}

package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// oneBox is a relay to one box, which answers with serve, and the relay's
// address.
func oneBox(t *testing.T, serve http.HandlerFunc) (*Relay, string) {
	t.Helper()
	return someBoxes(t, serve)
}

func someBoxes(t *testing.T, serve ...http.HandlerFunc) (*Relay, string) {
	t.Helper()
	var boxes []*Box
	for i, serve := range serve {
		server := httptest.NewUnstartedServer(serve)
		server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
		server.StartTLS()
		t.Cleanup(server.Close)
		box, err := ParseBox(server.URL+"#"+strings.Repeat(string("ab"[i]), 64), func(string) *tls.Config { return &tls.Config{InsecureSkipVerify: true} })
		if err != nil {
			t.Fatal(err)
		}
		boxes = append(boxes, box)
	}
	r, err := New(boxes, "token", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r.Patience = time.Second
	front := httptest.NewServer(r)
	t.Cleanup(front.Close)
	return r, front.URL
}

func sendTurn(t *testing.T, address string, body []byte) (status int, answer string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, address+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Claude-Code-Session-Id", "s1")
	response, err := (&http.Client{Timeout: 20 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	read, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(read)
}

// lostConn is a connection whose other end falls silent: the kernel gives it up
// with a timeout.
type lostConn struct {
	net.Conn
	lost *atomic.Bool
}

func (c lostConn) Read(p []byte) (int, error) {
	for {
		_ = c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		n, err := c.Conn.Read(p)
		if err == nil || !os.IsTimeout(err) {
			return n, err
		}
		if c.lost.Load() {
			return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)}
		}
	}
}

// A connection that the box closed under a turn is replaced and the turn sent
// again: the box had not taken it. One that fell silent is another matter. The
// box may be running the turn, so only the client sends it again.
func TestATurnIsSentAgainOnlyWhenItsConnectionWasClosed(t *testing.T) {
	for _, silent := range []bool{false, true} {
		var turns atomic.Int32
		var lost atomic.Bool
		r, address := oneBox(t, func(w http.ResponseWriter, in *http.Request) {
			_, _ = io.Copy(io.Discard, in.Body)
			switch turn := turns.Add(1); {
			case turn == 2 && silent:
				lost.Store(true)
				<-in.Context().Done()
				return
			case turn == 2:
				conn, _, _ := http.NewResponseController(w).Hijack()
				_ = conn.Close()
				return
			}
			_, _ = io.WriteString(w, "answered")
		})
		transport := r.boxes[0].transport
		dial := transport.DialTLSContext
		transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return lostConn{conn, &lost}, nil
		}
		if status, answer := sendTurn(t, address, []byte(`{}`)); status != http.StatusOK || answer != "answered" {
			t.Fatalf("the first turn: %d %q", status, answer)
		}
		status, answer := sendTurn(t, address, []byte(`{}`))
		wantStatus, wantTurns := http.StatusOK, int32(3)
		if silent {
			wantStatus, wantTurns = http.StatusBadGateway, 2
		}
		if status != wantStatus || turns.Load() != wantTurns {
			t.Errorf("silent %v: %d %q after %d turns at the box, want %d after %d", silent, status, answer, turns.Load(), wantStatus, wantTurns)
		}
	}
}

// A box that takes nothing more of a turn is given up after silentAfter, where
// the turn waited for as long as its client did.
func TestASilentBoxIsGivenUp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs TCP_USER_TIMEOUT")
	}
	defer func(before time.Duration) { silentAfter = before }(silentAfter)
	silentAfter = time.Second
	stop := make(chan struct{})
	defer close(stop)
	_, address := oneBox(t, func(_ http.ResponseWriter, in *http.Request) {
		_, _ = in.Body.Read(make([]byte, 1))
		<-stop
	})
	started := time.Now()
	status, answer := sendTurn(t, address, bytes.Repeat([]byte("x"), 32<<20))
	if status != http.StatusBadGateway {
		t.Fatalf("%d %q after %v, want 502", status, answer, time.Since(started))
	}
}

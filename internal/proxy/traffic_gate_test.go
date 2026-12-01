package proxy

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/front"
)

// PATCHES §120: /_subrouter/traffic answers a trusted loopback caller, an
// admin, and the supervisor's own read of its worker, and nobody else. A
// router box publishes its private listener through a relay that connects
// from 127.0.0.1 but keeps the public Host, so before this anyone on the
// internet read it through the box's URL.

func trafficGateServer(t *testing.T) Server {
	t.Helper()
	return Server{Sessions: newSessionStore(t), AdminToken: "admin-token"}
}

func trafficStatus(handler http.Handler, remoteAddr, host string, header http.Header) int {
	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/_subrouter/traffic", nil)
	req.RemoteAddr = remoteAddr
	req.Host = host
	for key, values := range header {
		req.Header[key] = values
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder.Code
}

func TestTrafficAnswersOnlyTrustedLoopbackAndAdmin(t *testing.T) {
	handler := trafficGateServer(t).Handler()
	admin := http.Header{"X-Subrouter-Admin-Token": {"admin-token"}}
	for _, tc := range []struct {
		name       string
		remoteAddr string
		host       string
		header     http.Header
		want       int
	}{
		// The box's keepalive: curl http://127.0.0.1:31415/_subrouter/traffic.
		{"loopback caller naming loopback", "127.0.0.1:50000", "127.0.0.1:31415", nil, http.StatusOK},
		{"loopback caller naming localhost", "[::1]:50000", "localhost:31415", nil, http.StatusOK},
		// The relay in front of a published box: loopback socket, public Host.
		{"relay with the public host", "127.0.0.1:50000", "box.example.com", nil, http.StatusForbidden},
		{"remote caller without a credential", "192.0.2.10:50000", "box.example.com", nil, http.StatusUnauthorized},
		{"remote caller with the wrong token", "192.0.2.10:50000", "box.example.com", http.Header{"X-Subrouter-Admin-Token": {"nope"}}, http.StatusUnauthorized},
		{"remote caller with the admin token", "192.0.2.10:50000", "box.example.com", admin, http.StatusOK},
		{"relay with the admin token", "127.0.0.1:50000", "box.example.com", admin, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := trafficStatus(handler, tc.remoteAddr, tc.host, tc.header); got != tc.want {
				t.Fatalf("GET /_subrouter/traffic from %s naming %s = %d, want %d", tc.remoteAddr, tc.host, got, tc.want)
			}
		})
	}
}

// The supervisor reads each generation's traffic for its canary gate over
// the worker's private Unix socket, as PROXY UNKNOWN with Host
// subrouter-worker (supervisorRolloutDriver, generationTraffic). It presents
// no credential, so the gate must know the socket, or a box with an admin
// token loses its canary windows.
func TestTrafficAnswersTheSupervisorOverTheWorkerSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "trg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "w.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: trafficGateServer(t).Handler(), ConnContext: LocalDataConnContext}
	go func() { _ = server.Serve(front.NewProxyProtocolListener(listener)) }()
	t.Cleanup(func() { _ = server.Close() })

	get := func(source net.Addr) int {
		t.Helper()
		client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
				if err != nil {
					return nil, err
				}
				local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 31415}
				if err := front.WriteProxyProtocolHeader(conn, source, local); err != nil {
					conn.Close()
					return nil, err
				}
				return conn, nil
			},
		}}
		resp, err := client.Get("http://subrouter-worker/_subrouter/traffic")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = bufio.NewReader(resp.Body).Discard(1 << 20)
		return resp.StatusCode
	}
	// The supervisor's own read: no client address to forward.
	if got := get(nil); got != http.StatusOK {
		t.Fatalf("the supervisor's read over the worker socket = %d, want 200", got)
	}
	// A client the router forwarded keeps its own address, so the socket is
	// no credential for it: a remote caller naming the worker is refused.
	if got := get(&net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 50000}); got != http.StatusUnauthorized {
		t.Fatalf("a forwarded remote client over the worker socket = %d, want 401", got)
	}
}

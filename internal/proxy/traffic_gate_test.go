package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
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

package proxy

import (
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// End to end through a real http.Server: the upstream breaks the catalog body
// mid-copy, so ReverseProxy panics inside the flight. The client must get a
// 502 rather than a dropped connection, and the next request for the same
// catalog must be served instead of hanging on the orphaned flight.
//
// Ported from upstream #371. The proxy runs on a plain http.Server rather than
// httptest.Server: httptest's Close waits for every running handler, and on a
// regression the follow-up's handler is parked on the orphaned flight forever,
// so the deferred Close turned this test's failure into a package-wide
// timeout. http.Server.Close drops the connections without waiting. The 3 s
// client timeout is the bound for "hung", not a race: on a healthy proxy both
// requests are loopback round trips.
func TestCatalogFlightSurvivesUpstreamBodyAbort(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"plugins":[`)
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = io.WriteString(w, `{"plugins":[]}`)
	}))
	defer upstream.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &http.Server{
		Handler:  pluginTestServer(t, upstream),
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = proxy.Serve(listener) }()
	defer proxy.Close()
	proxyURL := "http://" + listener.Addr().String()

	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	get := func() (int, error) {
		response, err := client.Get(proxyURL + "/backend-api/ps/plugins/installed?scope=USER")
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		_, _ = io.ReadAll(response.Body)
		return response.StatusCode, nil
	}

	status, err := get()
	if err != nil || status != http.StatusBadGateway {
		t.Errorf("broken upstream body: status=%d err=%v, want a 502 response", status, err)
	}
	status, err = get()
	if err != nil {
		t.Fatalf("follow-up request for the same catalog failed (orphaned flight?): %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("follow-up status=%d, want 200", status)
	}
}

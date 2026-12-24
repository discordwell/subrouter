package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// newProxyTestServer serves a subrouter handler for one test. Its cleanup
// closes the server, then waits up to 10 s more for hijacked handlers to
// return, before any cleanup registered earlier runs, t.TempDir()'s removal
// among them. httptest.Server.Close waits for requests, but a websocket is a
// hijacked connection, which it neither waits for nor closes, so a websocket's
// handler ran on after its test. What it
// wrote landed in a temp dir that cleanup was removing (every session-store
// call creates sessions.json.lock), and the test failed on "directory not
// empty" (CI, 2026-10-29, TestHandlerForcedCodexWebSocketServerErrorDoesNotDivertToAzure).
func newProxyTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	var running sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		running.Add(1)
		defer running.Done()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		server.Close()
		returned := make(chan struct{})
		go func() {
			running.Wait()
			close(returned)
		}()
		select {
		case <-returned:
		case <-time.After(10 * time.Second):
			t.Error("a handler was still running 10s after its test ended")
		}
	})
	return server
}

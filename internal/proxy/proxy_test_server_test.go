package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// newProxyTestServer is httptest.NewServer whose end waits for the handlers of WebSockets too, which httptest lets run on after their
// test. What one wrote then came into a folder that was being removed ("directory not empty", CI, 2026-10-29).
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

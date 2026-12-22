package main

import (
	"context"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// A generation that is told to leave, for a newer one or for good, may keep
// serving a stream in flight, but it no longer owns shared background mutations
// such as the active Codex account sweep, and its last holds are saved then.
func TestALeavingWorkerStopsActiveGenerationTasks(t *testing.T) {
	for _, sig := range []os.Signal{retireSignal, syscall.SIGTERM} {
		if sig == nil {
			continue
		}
		release := make(chan struct{})
		started := make(chan struct{})
		private, address, errCh := startDrainTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(started)
			<-release
		}))
		go func() {
			if response, err := http.Get("http://" + address); err == nil {
				response.Body.Close()
			}
		}()
		<-started
		ctx, stop := context.WithCancel(context.Background())
		sigCh := make(chan os.Signal, 2)
		served := make(chan error, 1)
		go func() {
			served <- serveUntilSignal(private, nil, proxy.NewLifecycle(), 10*time.Second, nil, errCh, nil, sigCh, stop)
		}()
		sigCh <- sig
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatalf("%v: the background tasks run on beside a request in flight", sig)
		}
		close(release)
		sigCh <- syscall.SIGTERM
		if err := <-served; err != nil {
			t.Fatal(err)
		}
	}
}

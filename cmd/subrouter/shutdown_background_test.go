package main

import (
	"net"
	"net/http"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// server.Shutdown waits for the handlers, not for work they handed off: the
// stale-score sweep (PATCHES section 44) refreshes OAuth tokens, and a process
// that exits between the provider's rotation and the save keeps a spent
// refresh token. shutdownOnSignal returns only once that work is done, or at
// the shutdown deadline.
func TestShutdownOnSignalWaitsForBackgroundWork(t *testing.T) {
	t.Run("on an address of the supervisor's", func(t *testing.T) {
		requireWaitForBackgroundWork(t, proxy.NewLifecycle(), &http.Server{})
	})
	// An address that the worker opened itself is closed as it is told to leave, and by the server's shutdown again. Between the two
	// Serve has not come back yet.
	t.Run("on an address of its own", func(t *testing.T) {
		w := &worker{server: proxy.Server{Lifecycle: proxy.NewLifecycle()}}
		server, own := &http.Server{}, &slowToClose{closed: make(chan struct{}, 2), accept: make(chan struct{})}
		w.serveUntilLeaving(server.Serve, own, "private")
		<-own.accept
		w.server.Lifecycle.Retire()
		<-own.closed
		requireWaitForBackgroundWork(t, w.server.Lifecycle, server)
	})
}

// slowToClose is a listener whose Accept comes back with the second close alone.
type slowToClose struct {
	closed, accept chan struct{}
	closes         atomic.Int32
}

func (l *slowToClose) Accept() (net.Conn, error) {
	close(l.accept)
	for l.closes.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	return nil, net.ErrClosed
}

func (l *slowToClose) Close() error {
	defer func() { l.closed <- struct{}{} }()
	if l.closes.Add(1) > 1 {
		return net.ErrClosed
	}
	return nil
}

func (l *slowToClose) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 31415} }

func requireWaitForBackgroundWork(t *testing.T, lifecycle *proxy.Lifecycle, server *http.Server) {
	t.Helper()
	release := make(chan struct{})
	finished := make(chan struct{})
	if !lifecycle.StartBackground(func() {
		<-release
		close(finished)
	}) {
		t.Fatal("background work refused before any drain")
	}
	errCh := make(chan error, 1)
	errCh <- nil
	returned := make(chan error, 1)
	go func() {
		returned <- shutdownOnSignal(server, nil, lifecycle, syscall.SIGTERM, time.Minute, nil, errCh)
	}()
	select {
	case err := <-returned:
		close(release)
		t.Fatalf("shutdown returned (%v) while background work was still running", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("shutdown never returned after the background work finished")
	}
	select {
	case <-finished:
	default:
		t.Fatal("shutdown returned before the background work finished")
	}
}

// The wait shares the shutdown deadline: work that never finishes cannot hold
// the process past --shutdown-timeout.
func TestShutdownOnSignalStopsWaitingForBackgroundWorkAtItsDeadline(t *testing.T) {
	lifecycle := proxy.NewLifecycle()
	release := make(chan struct{})
	defer close(release)
	lifecycle.StartBackground(func() { <-release })
	errCh := make(chan error, 1)
	errCh <- nil
	returned := make(chan error, 1)
	go func() {
		returned <- shutdownOnSignal(&http.Server{}, nil, lifecycle, syscall.SIGTERM, 50*time.Millisecond, nil, errCh)
	}()
	select {
	case <-returned:
	case <-time.After(30 * time.Second):
		t.Fatal("shutdown waited for background work past its deadline")
	}
}

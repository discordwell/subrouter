package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// workerIdleTimeout caps how long a client connection may sit idle on this
// worker. Google Cloud's global Application Load Balancer keeps backend HTTP
// connections idle for up to 600 seconds, so the worker must wait longer or a
// GFE can reuse a connection just as the worker closes it and surface a 502.
// Retired generations still drain once their load-balancer connections expire.
//
// Upstream's value, taken by owner decision 7 (2026-09-24) over this fork's
// earlier 90 s: it applies to the --public-addr listener too, and a supervised
// drain can wait up to this long for an idle keep-alive client.
const workerIdleTimeout = 620 * time.Second

// retiredIdle is how long a connection of a retired worker may go unused before
// the worker closes it. A variable for tests.
var retiredIdle = time.Minute

// leaverLimit ends even a worker whose last answer goes on and on: its ten
// minutes (--shutdown-timeout) begin then.
const leaverLimit = time.Hour

// serveUntilSignal is the serving loop, apart from signal.Notify so a test can
// deliver the signals itself.
func serveUntilSignal(server *http.Server, beside []*http.Server, lifecycle *proxy.Lifecycle, shutdownTimeout time.Duration, logger *slog.Logger, errCh chan error, sigCh <-chan os.Signal, stopActiveGenerationTasks ...func()) error {
	stopTasks := func() {
		for _, stop := range stopActiveGenerationTasks {
			if stop != nil {
				stop()
			}
		}
	}
	lastAnswer, retired := make(chan struct{}), false
	for {
		select {
		case err := <-errCh:
			return err
		case <-lastAnswer:
			return shutdownOnSignal(server, beside, lifecycle, retireSignal, shutdownTimeout, logger, errCh)
		case sig := <-sigCh:
			if retireSignal != nil && sig == retireSignal {
				// Retired by the supervisor: a newer generation now owns new
				// connections, but clients holding keep-alive connections would
				// otherwise stay pinned to this worker indefinitely, since the
				// drain has no timeout. From here every response carries
				// "Connection: close" (Lifecycle.TrackRequests), so each client
				// finishes its next request and reconnects onto the new
				// generation. In-flight requests and streams are unaffected.
				// A supervisor that hands over connections one by one sends none
				// after this, and its SIGTERM follows the last. Sockets that the
				// worker accepts on itself it lets go of at once (serveUntilLeaving),
				// and then it ends by itself.
				if retired {
					continue
				}
				retired = true
				stopTasks()
				lifecycle.Retire()
				go func() {
					began := time.Now()
					for !lifecycle.ShuttingDown() {
						time.Sleep(retiredIdle)
						lifecycle.CloseUnused(retiredIdle)
						if os.Getenv(handedSocketsEnv) == "" {
							continue
						}
						// Each client has been told to connect anew by now, and nobody can come.
						for lifecycle.Unanswered() > 0 && time.Since(began) < leaverLimit {
							time.Sleep(time.Second)
						}
						close(lastAnswer)
						return
					}
				}()
				if logger != nil {
					logger.Info("subrouter worker retired; asking clients to reconnect")
				}
				continue
			}
			stopTasks()
			return shutdownOnSignal(server, beside, lifecycle, sig, shutdownTimeout, logger, errCh)
		}
	}
}

var errOnlyStuckRequests = errors.New("only stuck requests are left")

// shutdownOnSignal drains everything this process serves under ONE deadline,
// shutdownTimeout, and returns once it is done or the deadline has passed:
//
//   - the listeners, concurrently, and control.sock among them. Shutdown closes
//     each listener, then waits for its in-flight requests. The public one used
//     to be Close()d by serve's defer the moment the private one finished -- on
//     09-28 the box exited 9 ms after SIGTERM, and every public stream in flight
//     (the laptop's peer forwards) was cut (PATCHES §38);
//   - then the websocket turns in flight, which Shutdown cannot see: a
//     websocket is a hijacked connection. While the listeners drain, an
//     established socket keeps starting turns, as it always has: the process
//     is up for its HTTP streams anyway, and a turn refused now would send its
//     client to reconnect to a listener that is already closed. Once all have
//     drained, Lifecycle.Stop refuses every turn not already started, so this
//     waits for the turns running at that moment and no longer. An idle
//     websocket is not waited for; it closes when the process exits, as it
//     always has.
func shutdownOnSignal(server *http.Server, beside []*http.Server, lifecycle *proxy.Lifecycle, sig os.Signal, shutdownTimeout time.Duration, logger *slog.Logger, errCh chan error) error {
	// Drain, and mark the process as leaving: the drain socket outlives the
	// listeners, and its resume must not undo this drain (PATCHES §38.1).
	lifecycle.BeginShutdown()
	if logger != nil {
		logger.Info("subrouter shutdown signal received", "signal", sig.String(), "timeout", shutdownTimeout.String())
	}
	if shutdownTimeout < 0 {
		shutdownTimeout = 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	// Requests that move no bytes are cut (Lifecycle.TrackRequests). A cut one
	// whose handler does not even return ends the wait for the listeners, and
	// not the waits after it.
	requestsCtx, stopWaiting := context.WithCancelCause(ctx)
	defer stopWaiting(nil)
	go func() {
		select {
		case <-lifecycle.OnlyStuckRequests():
			stopWaiting(errOnlyStuckRequests)
		case <-requestsCtx.Done():
		}
	}()
	onlyStuck := func() bool { return errors.Is(context.Cause(requestsCtx), errOnlyStuckRequests) }
	besideDone := make(chan error, len(beside))
	for _, one := range beside {
		go func() {
			err := one.Shutdown(requestsCtx)
			if err != nil {
				_ = one.Close()
			}
			besideDone <- err
		}()
	}
	if err := server.Shutdown(requestsCtx); err != nil && onlyStuck() {
		if logger != nil {
			logger.Warn("subrouter stopped waiting: every request left was cut, and its handler did not return")
		}
		_ = server.Close()
	} else if err != nil {
		if logger != nil {
			logger.Warn("subrouter graceful shutdown failed", "error", err)
		}
		_ = server.Close()
		return err
	}
	for range beside {
		if err := <-besideDone; err != nil && logger != nil && !onlyStuck() {
			logger.Warn("subrouter graceful shutdown failed beside the private listener", "error", err)
		}
	}
	lifecycle.Stop()
	if err := lifecycle.WaitForWebSocketTurns(ctx); err != nil && logger != nil {
		logger.Warn("subrouter shutdown deadline passed with websocket turns in flight",
			"turns", lifecycle.ActiveWebSocketTurns(), "timeout", shutdownTimeout.String())
	}
	// Shutdown waited for the handlers, not for what they handed off: a
	// stale-score sweep refreshing OAuth tokens must not be cut between the
	// provider's rotation and the save (PATCHES section 44). Same deadline.
	if !lifecycle.WaitBackground(ctx) && logger != nil {
		logger.Warn("subrouter shutdown timed out waiting for background work", "timeout", shutdownTimeout.String())
	}
	return <-errCh
}

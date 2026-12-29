package main

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
)

// Whoever keeps a connection to a worker for its next request closes it first, or that
// request meets a connection that has just been closed: GCP after 600 seconds with a 502,
// and another machine's front, after a night's sleep, with a turn that has to go again.
func TestAWorkerKeepsAConnectionLongerThanItsCallers(t *testing.T) {
	if workerIdleTimeout <= 600*time.Second || workerIdleTimeout <= relay.IdleTimeout {
		t.Fatalf("a worker closes an idle connection after %s, and a front after %s", workerIdleTimeout, relay.IdleTimeout)
	}
}

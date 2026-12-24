package main

import (
	"testing"
	"time"
)

// GCP keeps a connection to a backend for 600 seconds. A worker that closes it
// sooner gives the next request on it a 502.
func TestWorkerIdleTimeoutOutlivesGCPBackendKeepalive(t *testing.T) {
	if workerIdleTimeout <= 600*time.Second {
		t.Fatalf("worker idle timeout = %s", workerIdleTimeout)
	}
}

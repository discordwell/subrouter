package main

import (
	"testing"
	"time"
)

const gcpBackendKeepaliveTimeout = 600 * time.Second

func TestWorkerIdleTimeoutOutlivesGCPBackendKeepalive(t *testing.T) {
	if workerIdleTimeout <= gcpBackendKeepaliveTimeout {
		t.Fatalf(
			"worker idle timeout = %s, must exceed GCP backend keepalive timeout %s to prevent reused connections from receiving 502",
			workerIdleTimeout,
			gcpBackendKeepaliveTimeout,
		)
	}
}

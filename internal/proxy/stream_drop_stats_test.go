package proxy

import (
	"testing"
	"time"
)

func TestStreamDropStatsCountsByAttribution(t *testing.T) {
	stats := &StreamDropStats{}
	now := time.Unix(1770000000, 0)

	for range 940 {
		stats.Observe("client", now)
	}
	stats.Observe("proxy", now.Add(time.Minute))
	stats.Observe("upstream", now)
	stats.Observe("", now)

	got := stats.Snapshot()
	if got.Client != 940 || got.Proxy != 1 || got.Upstream != 1 || got.Unknown != 1 {
		t.Fatalf("unexpected counts: %+v", got)
	}
	if got.Total != 943 {
		t.Fatalf("Total = %d, want 943", got.Total)
	}
	if got.Since != now.UTC().Format(time.RFC3339) {
		t.Fatalf("Since = %q, want first observation time", got.Since)
	}
	if got.LastProxy != now.Add(time.Minute).UTC().Format(time.RFC3339) {
		t.Fatalf("LastProxy = %q, want the proxy drop time", got.LastProxy)
	}
}

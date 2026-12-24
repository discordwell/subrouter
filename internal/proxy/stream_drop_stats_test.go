package proxy

import (
	"testing"
	"time"
)

func TestStreamDropStatsCountsByAttribution(t *testing.T) {
	stats, now := &StreamDropStats{}, time.Unix(1770000000, 0)
	for _, side := range []string{"client", "client", "proxy", "upstream", ""} {
		stats.Observe(side, now)
	}
	at := now.UTC().Format(time.RFC3339)
	want := StreamDropSnapshot{Total: 5, Client: 2, Proxy: 1, Upstream: 1, Unknown: 1, Since: at, LastProxy: at}
	if got := stats.Snapshot(); got != want {
		t.Fatalf("counted %+v, want %+v", got, want)
	}
}

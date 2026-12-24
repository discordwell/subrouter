package main

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

func TestCompactWindowStatusMarksStaleExhaustion(t *testing.T) {
	window := accounts.UsageWindow{
		Name: "5h", UsedPercent: 100, LimitWindowSeconds: int64(5 * time.Hour / time.Second),
		ResetAt: time.Now().Add(-time.Minute),
	}
	if got := compactWindowStatus(window); got != "0%/stale" {
		t.Fatalf("stale window = %q, want 0%%/stale", got)
	}
}

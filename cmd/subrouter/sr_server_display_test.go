package main

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

func TestServerUsageRowsTreatHeaderlessThrottleAsUsableWithoutQuotaEvidence(t *testing.T) {
	rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{{
		ID: "claude@example.com", Provider: accounts.ProviderClaude,
		AuthMode: accounts.AuthModeOAuth, UsageThrottled: true,
	}})
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want one", len(rows))
	}
	state, cell := usageRowStatus(rows[0])
	if state != srStatusStateThrottled || cell.Text != "usage throttled" {
		t.Fatalf("status = %q %q, want throttled", state, cell.Text)
	}
	if !takesNewSession(rows[0]) {
		t.Fatalf("a throttled reading says nothing of the quota: %+v", rows[0])
	}
}

func TestCompactWindowStatusMarksStaleExhaustion(t *testing.T) {
	window := accounts.UsageWindow{
		Name: "5h", UsedPercent: 100, LimitWindowSeconds: int64(5 * time.Hour / time.Second),
		ResetAt: time.Now().Add(-time.Minute),
	}
	if got := compactWindowStatus(window); got != "0%/stale" {
		t.Fatalf("stale window = %q, want 0%%/stale", got)
	}
}

func TestServerUsageRowsShowLabelForOwnerKeyedCodexAccounts(t *testing.T) {
	rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{
		{ID: "codex-owner-9213a25e", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Label: "lawrence@example.com", Email: "lawrence@example.com", PlanType: "team"},
		{ID: "lawrence@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Label: "lawrence@example.com", Email: "lawrence@example.com"},
		{ID: "apikey:ops", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Label: "ops"},
	})
	if len(rows) != 3 {
		t.Fatalf("rows = %d", len(rows))
	}
	if got := displayUsageAccountName(rows[0]); got != "lawrence@example.com" {
		t.Fatalf("owner-keyed row = %q", got)
	}
	if got := usageGridPlan(rows[0]); got != "team" {
		t.Fatalf("owner-keyed plan column = %q, want team", got)
	}
	if got := displayUsageAccountName(rows[1]); got != "lawrence@example.com" {
		t.Fatalf("legacy row = %q", got)
	}
	rows[1].displayAccount = ""
	if got := displayUsageAccountName(rows[1]); got != "lawrence@example.com" {
		t.Fatalf("legacy row = %q", got)
	}
	if got := displayUsageAccountName(rows[2]); got != "ops (api key)" {
		t.Fatalf("api key row = %q", got)
	}
}

package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

func srStatusCodexRow(shortUsed, longUsed float64) srUsageRow {
	windows := []accounts.UsageWindow{
		{Name: "primary", UsedPercent: shortUsed, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600},
		{Name: "secondary", UsedPercent: longUsed, LimitWindowSeconds: 7 * 24 * 3600, ResetAfterSeconds: 5 * 86400},
	}
	row := srUsageRow{email: "acct", provider: accounts.ProviderCodex, authMode: accounts.AuthModeOAuth, windows: windows, headroom: leastLeft(windows)}
	row.cooked, row.cookedReason = cookedFromWindows(windows)
	row.tempCooked, row.tempCookedReason = tempCookedFromWindows(windows)
	return row
}

// Agents read the state word. The recorded pools have the others
// (TestStatusJSONOfTheTableFixtureIsUnchanged).
func TestSRStatusAccountStateMapping(t *testing.T) {
	refused := &selectacct.NewSessionVerdict{Reason: selectacct.VerdictHoldout}
	key := srUsageRow{email: "openrouter:k", provider: accounts.ProviderOpenRouter, authMode: accounts.AuthModeAPIKey, providerHealth: "auth ok"}
	for _, tc := range []struct {
		name string
		row  srUsageRow
		edit func(*srUsageRow)
		want string
	}{
		{"protected", srStatusCodexRow(10, 20), func(r *srUsageRow) { r.verdict = refused }, srStatusStateProtected},
		{"active and protected", srStatusCodexRow(10, 20), func(r *srUsageRow) { r.verdict, r.active = refused, true }, srStatusStateActive},
		// The router did not say, and the state does not guess: a 5h window at 3%.
		{"no verdict", srStatusCodexRow(97, 20), func(*srUsageRow) {}, srStatusStateReady},
		{"not serving", srStatusCodexRow(10, 20), func(r *srUsageRow) { r.active, r.servingRefusal = true, accounts.CodexRefusalLegacy }, srStatusStateError},
		{"active and cooked", srStatusCodexRow(0, 100), func(r *srUsageRow) { r.active = true }, srStatusStateCooked},
		{"cooked, and a read that failed", srStatusCodexRow(0, 100), func(r *srUsageRow) { r.err = errors.New("x") }, srStatusStateError},
		{"throttled", srStatusCodexRow(10, 20), func(r *srUsageRow) { r.usageThrottled, r.windows = true, nil }, srStatusStateThrottled},
		{"spent, and a read that was throttled", srStatusCodexRow(0, 100), func(r *srUsageRow) { r.usageThrottled = true }, srStatusStateCooked},
		{"only a model's 5h is out", srStatusCodexRow(0, 20), func(r *srUsageRow) {
			r.windows = append(r.windows, accounts.UsageWindow{Name: "GPT-6/primary", Feature: "GPT-6", UsedPercent: 100, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600})
			r.tempCooked, _ = tempCookedFromWindows(r.windows)
		}, srStatusStateReady},
		{"a bad key", key, func(r *srUsageRow) { r.providerHealth = "bad key" }, srStatusStateError},
		{"a spent key", key, func(r *srUsageRow) { r.quotaStatus = "exhausted" }, srStatusStateCooked},
	} {
		if tc.edit(&tc.row); srStatusAccountState(tc.row) != tc.want {
			t.Errorf("%s: state %q, want %q", tc.name, srStatusAccountState(tc.row), tc.want)
		}
	}
}

func decodeSRStatusJSON(t *testing.T, text string) (srStatusJSON, map[string]any) {
	t.Helper()
	var typed srStatusJSON
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&typed); err != nil {
		t.Fatalf("decode typed: %v\n%s", err, text)
	}
	if decoder.More() {
		t.Fatalf("stdout holds more than one JSON document:\n%s", text)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		t.Fatal(err)
	}
	return typed, raw
}

// `sr --json` is `sr status --json`: one document, and nothing beside it.
func TestSRBareJSONMatchesStatusJSON(t *testing.T) {
	text, err := runSRStatusAgainstFixture(t, []string{"--json"})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := decodeSRStatusJSON(t, text); status.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d in\n%s", status.SchemaVersion, text)
	}
}

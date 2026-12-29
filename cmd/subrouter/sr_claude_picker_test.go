package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

func pickerFixture() ([]proxy.AccountStatus, []proxy.AccountUsageStatus) {
	oauth := func(id string) proxy.AccountStatus {
		return proxy.AccountStatus{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Label: id}
	}
	eligible := []proxy.AccountStatus{oauth("default"), oauth("healthy-low"), oauth("healthy-high"), oauth("protected"), oauth("on-hold")}
	window := func(used float64) []accounts.UsageWindow {
		return []accounts.UsageWindow{
			{Name: "five_hour", UsedPercent: used, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600},
			{Name: "seven_day", UsedPercent: used, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: 86400},
		}
	}
	status := func(id string, used float64, errText string) proxy.AccountUsageStatus {
		return proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Label: id, Error: errText, AuthChecked: true, AuthValid: errText == ""}, Windows: window(used)}
	}
	statuses := []proxy.AccountUsageStatus{
		status("default", 0, `Claude OAuth refresh failed: 400 Bad Request: {"error": "invalid_grant"}`),
		status("healthy-low", 50, ""),
		status("healthy-high", 10, ""),
		status("protected", 80, ""),
		status("on-hold", 0, `Claude OAuth refresh failed: 403: {"error":{"type":"account_on_hold"}}`),
	}
	statuses[3].Normalized = &proxy.NormalizedUsage{Fresh: true, Headroom: 0.2,
		NewSession: &selectacct.NewSessionVerdict{Reason: selectacct.VerdictBurnProjection}}
	return eligible, statuses
}

func TestClaudeAccountPickerOrdersByHealthAndDefaultsToHealthiest(t *testing.T) {
	eligible, statuses := pickerFixture()
	picker := newAccountPicker(accounts.ProviderClaude, eligible, statuses)
	var order []string
	for _, entry := range picker.entries {
		order = append(order, entry.account.ID)
	}
	want := []string{"healthy-high", "healthy-low", "protected", "default", "on-hold"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", order, want)
	}
	if picker.defaultIndex != 0 {
		t.Fatalf("default index = %d", picker.defaultIndex)
	}
	// The third answer counts: the first two name accounts that cannot serve.
	var out bytes.Buffer
	if id, chosen, err := picker.ask(strings.NewReader("on-hold\n4\n\n"), &out, "sr", eligible); err != nil || !chosen || id != "healthy-high" {
		t.Fatalf("Enter = %q %v %v, want healthy-high", id, chosen, err)
	}
	text := out.String()
	for _, want := range []string{
		"Recommended: 1) healthy-high",
		"default (profile name)",
		"Unusable, cannot be picked: 4, 5",
		"invalid_grant",
		// Upstream's hint is "sr add claude"; the fork names the profile's own
		// repair (PATCHES §36, claudeUsageRowRepair): re-auth it in place.
		"sr claude addr default",
		"restricted by Anthropic",
		"protected",
		"Enter = 1",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("picker display missing %q:\n%s", want, text)
		}
	}
	// Enter picks nobody when nothing is known, or nobody can serve.
	for name, picker := range map[string]claudeAccountPicker{
		"no figures":         newAccountPicker(accounts.ProviderClaude, eligible, nil),
		"one, and it cannot": newAccountPicker(accounts.ProviderClaude, eligible[:1], statuses),
	} {
		if id, chosen, err := picker.choose("", eligible); err != nil || chosen {
			t.Errorf("%s: Enter = %q %v %v, want nobody", name, id, chosen, err)
		}
	}
}

func TestClaudeAccountPickerRefusesBrokenAccounts(t *testing.T) {
	eligible, statuses := pickerFixture()
	picker := newAccountPicker(accounts.ProviderClaude, eligible, statuses)
	for _, answer := range []string{"4", "5", "default", "on-hold"} {
		_, _, err := picker.choose(answer, eligible)
		var unusable *claudePickerUnusableError
		if !errors.As(err, &unusable) {
			t.Fatalf("choose(%q) = %v, want an unusable-account refusal", answer, err)
		}
	}
	if _, _, err := picker.choose("4", eligible); err == nil || !strings.Contains(err.Error(), "needs re-login") {
		t.Fatalf("refusal should say the account needs re-login: %v", err)
	}
	if id, _, err := picker.choose("3", eligible); err != nil || id != "protected" {
		t.Fatalf("a protected account stays selectable: %q %v", id, err)
	}
}

// The account that ran the session last is what Enter picks while the cache is
// warm and it can still take the session. If not, the healthiest is.
func TestClaudeAccountPickerResumeAffinity(t *testing.T) {
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	eligible, statuses := pickerFixture()
	for _, tc := range []struct {
		last     string
		ago      time.Duration
		accounts []proxy.AccountStatus
		statuses []proxy.AccountUsageStatus
		want     string
	}{
		{"healthy-low", 3 * time.Minute, eligible, statuses, "healthy-low"},
		{"default", time.Minute, eligible, statuses, "healthy-high"},
		{"protected", time.Minute, eligible, statuses, "healthy-high"},
		{"gone", 0, eligible, statuses, "healthy-high"},
		{"healthy-low", 2 * time.Hour, eligible, statuses, "healthy-high"}, // the cache is cold
		{"default", 0, eligible, nil, ""},
		{"default", 0, eligible[:1], statuses, ""},
	} {
		picker := newAccountPicker(accounts.ProviderClaude, tc.accounts, tc.statuses)
		picker.applyResumeAffinity(tc.last, now.Add(-tc.ago), now)
		if id, _, err := picker.choose("", tc.accounts); err != nil || id != tc.want {
			t.Errorf("%s ran it %s ago: Enter = %q %v, want %q (%s)", tc.last, tc.ago, id, err, tc.want, picker.defaultReason)
		}
		if tc.want == "" && strings.Contains(picker.defaultReason, "recommending") {
			t.Errorf("%s: it recommends nobody and says %q", tc.last, picker.defaultReason)
		}
	}
}

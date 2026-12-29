package main

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

func TestTakeCodexAccountFlag(t *testing.T) {
	cases := []struct {
		args     []string
		selector string
		pick     bool
		rest     []string
	}{
		{nil, "", false, nil},
		{[]string{"exec", "hi"}, "", false, []string{"exec", "hi"}},
		{[]string{"--account"}, "", true, []string{}},
		{[]string{"--account", "--", "resume", "abc"}, "", true, []string{"resume", "abc"}},
		{[]string{"--account", "--model", "gpt"}, "", true, []string{"--model", "gpt"}},
		{[]string{"--account", "work", "--", "exec", "hi"}, "work", false, []string{"exec", "hi"}},
		{[]string{"--account=work", "resume", "abc"}, "work", false, []string{"resume", "abc"}},
	}
	for _, tc := range cases {
		options, rest, err := takeCodexAccountFlag(tc.args)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if options.selector != tc.selector || options.pick != tc.pick || !reflect.DeepEqual(append([]string{}, rest...), append([]string{}, tc.rest...)) {
			t.Fatalf("%v: got %+v %#v", tc.args, options, rest)
		}
	}
	if _, _, err := takeCodexAccountFlag([]string{"--account="}); err == nil {
		t.Fatal("empty --account= accepted")
	}
	// A later --account belongs to Codex's own argv.
	if options, rest, _ := takeCodexAccountFlag([]string{"exec", "--account", "x"}); options.requested() || len(rest) != 3 {
		t.Fatalf("non-leading --account was taken: %+v %v", options, rest)
	}
}

func TestCodexAccountPickerUsesSharedHealth(t *testing.T) {
	codex := func(id string) proxy.AccountStatus {
		return proxy.AccountStatus{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Label: id}
	}
	eligible := []proxy.AccountStatus{codex("dead@example.com"), codex("ok@example.com"), codex("okish@example.com")}
	window := func(used float64) []accounts.UsageWindow {
		return []accounts.UsageWindow{
			{Name: "primary", UsedPercent: used, LimitWindowSeconds: 5 * 3600},
			{Name: "secondary", UsedPercent: used, LimitWindowSeconds: 7 * 86400},
		}
	}
	statuses := []proxy.AccountUsageStatus{
		{AccountStatus: proxy.AccountStatus{ID: "dead@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Error: "codex refresh failed: invalid_grant"}},
		{AccountStatus: proxy.AccountStatus{ID: "ok@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}, Windows: window(10)},
		{AccountStatus: proxy.AccountStatus{ID: "okish@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}, Windows: window(50)},
	}
	picker := newAccountPicker(accounts.ProviderCodex, eligible, statuses)
	if picker.entries[0].account.ID != "ok@example.com" || picker.entries[2].account.ID != "dead@example.com" {
		t.Fatalf("order = %v, %v, %v", picker.entries[0].account.ID, picker.entries[1].account.ID, picker.entries[2].account.ID)
	}
	if id, chosen, err := picker.choose("", true, nil); err != nil || !chosen || id != "ok@example.com" {
		t.Fatalf("Enter = %q %v %v", id, chosen, err)
	}
	_, _, err := picker.choose("3", true, nil)
	var unusable *claudePickerUnusableError
	if !errors.As(err, &unusable) || !strings.Contains(err.Error(), "sr add") || strings.Contains(err.Error(), "sr add claude") {
		t.Fatalf("broken Codex account refusal = %v", err)
	}
	if id, err := picker.resolveSelector("okish"); err != nil || id != "okish@example.com" {
		t.Fatalf("resolve okish = %q %v", id, err)
	}
	if _, err := picker.resolveSelector("ok"); err == nil {
		t.Fatal("ambiguous selector accepted")
	}
	if id, err := picker.resolveSelector("OK@example.com"); err != nil || id != "ok@example.com" {
		t.Fatalf("exact match = %q %v", id, err)
	}
	if err := picker.refuseBroken("dead@example.com"); err == nil {
		t.Fatal("--account with a dead account must be refused")
	}
	var out bytes.Buffer
	picker.display(&out, "sr", true)
	if !strings.Contains(out.String(), "Unusable, cannot be picked: 3") {
		t.Fatalf("display:\n%s", out.String())
	}
}

func TestCodexPickerRefusesNonTerminalStdin(t *testing.T) {
	_, _, err := resolveCodexLaunchAccount(context.Background(), srServerConfig{Name: "local", URL: "http://127.0.0.1:1"},
		codexAccountOptions{pick: true}, strings.NewReader("1\n"), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("piped stdin = %v", err)
	}
}

// Upstream checks this with --persist-capacity (#382), which this fork's
// launcher does not take (PATCHES §27); --no-goal-resume is the launcher flag
// that remains.
func TestCodexAccountFlagParsedBeforeLauncherFlags(t *testing.T) {
	options, rest, err := takeCodexAccountFlag([]string{"--account", "--", "--no-goal-resume", "exec", "hi"})
	if err != nil || !options.pick {
		t.Fatalf("%+v %v", options, err)
	}
	rest, goalResume := takeCodexGoalResumeFlag(rest)
	if goalResume || !reflect.DeepEqual(rest, []string{"exec", "hi"}) {
		t.Fatalf("--no-goal-resume after --account -- not taken: %v %v", goalResume, rest)
	}
}

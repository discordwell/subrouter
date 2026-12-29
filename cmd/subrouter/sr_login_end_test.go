package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

func TestStatusSaysALoginIsAboutToEnd(t *testing.T) {
	now := time.Now()
	row := func(id string, days int, message string) proxy.AccountUsageStatus {
		status := proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: message == "", Error: message}}
		if days != 0 {
			status.LoginEndsAt = now.Add(time.Duration(days) * 24 * time.Hour)
		}
		return status
	}
	var out bytes.Buffer
	displayUsageRows(&out, "sr", usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{
		row("soon", 6, ""), row("later", 20, ""), row("unknown", 0, ""),
		row("ended", 1, "Claude OAuth refresh failed: 400 Bad Request: invalid_grant"),
	}), false)
	text := out.String()
	day := func(days int) string { return now.Add(time.Duration(days) * 24 * time.Hour).UTC().Format("2006-01-02") }
	want := "soon [claude]: login ends between " + day(3) + " and " + day(6) + " (re-auth with: sr claude addr soon)"
	if !strings.Contains(text, want) {
		t.Errorf("no line %q in:\n%s", want, text)
	}
	if got := strings.Count(text, "login ends"); got != 1 {
		t.Errorf("%d login-end lines, want only the account that ends soon:\n%s", got, text)
	}
}

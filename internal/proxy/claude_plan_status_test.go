package proxy

import (
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// sr status names an account's plan from its login, and its address also when
// the account goes by another name: Claude Code writes that beside the login.
func TestClaudeUsageStatusesNameThePlanAndTheAddress(t *testing.T) {
	store := agentclaude.Store{Dir: t.TempDir()}
	for name, tier := range map[string]string{"work": "default_claude_max_20x", "nofile": "", "direct@example.com": ""} {
		if err := store.ImportProfileCredential(name, agentclaude.CredentialInfo{AccessToken: "token", RefreshToken: "refresh",
			SubscriptionType: "max", RateLimitTier: tier, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(store.PreferredInstancePath(store.InstancePath("work")), ".claude.json")
	if err := os.WriteFile(config, []byte(`{"oauthAccount":{"emailAddress":" Owner@Example.com "}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: store,
		client: &http.Client{Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"five_hour":{"utilization":0,"resets_at":"2099-01-01T00:00:00Z"}}`))}, nil
		})}}
	got := map[string][2]string{}
	for _, status := range ref.UsageStatuses(t.Context()) {
		got[status.ID] = [2]string{status.Email, status.PlanType}
	}
	want := map[string][2]string{"work": {"owner@example.com", "max 20x"}, "nofile": {"", "max"}, "direct@example.com": {"direct@example.com", "max"}}
	if !maps.Equal(got, want) {
		t.Fatalf("addresses and plans = %v, want %v", got, want)
	}
}

package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

func TestSaveConfigUsesOwnerOnlyPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "cloud.json")
	config := Config{
		AccessToken:  "stack-access",
		RefreshToken: "stack-refresh",
		TeamID:       "team-a",
	}
	if err := SaveConfig(path, config); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("config mode = %o, want 600", got)
	}
	loaded, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Ready() {
		t.Fatal("loaded config is not ready")
	}
}

func TestWhichConfigsAreTaken(t *testing.T) {
	for _, row := range []struct {
		name   string
		config Config
		taken  bool
	}{
		{name: "cmux.com", config: Config{BaseURL: "https://cmux.com"}, taken: true},
		{name: "a store that nobody knows", config: Config{BaseURL: "https://cmux.com", CredentialSource: "surprise"}},
		{name: "without TLS", config: Config{BaseURL: "http://cmux.example.com"}},
		{name: "without TLS on this machine", config: Config{BaseURL: "http://127.0.0.1:3000"}, taken: true},
		{name: "a team's server without TLS", config: Config{BaseURL: "https://cmux.com", AccessToken: "a", RefreshToken: "r", TeamID: "team",
			CredentialSource: CredentialSourceTeam, HostedURL: "http://sr.example.com", TenantKey: testTenantKey}},
		{name: "a team's server on this machine", config: Config{BaseURL: "https://cmux.com", AccessToken: "a", RefreshToken: "r", TeamID: "team",
			CredentialSource: CredentialSourceTeam, HostedURL: "http://127.0.0.1:31415", TenantKey: testTenantKey}, taken: true},
	} {
		if err := row.config.Validate(); (err == nil) != row.taken {
			t.Errorf("%s: %v, want it taken: %v", row.name, err, row.taken)
		}
	}
}

func TestLeaseReportSendsBoundedCooldownMetadata(t *testing.T) {
	eventBodies := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid event", http.StatusBadRequest)
			return
		}
		eventBodies <- body
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer server.Close()

	client := NewClient(Config{
		BaseURL:      server.URL,
		AccessToken:  "stack-access",
		RefreshToken: "stack-refresh",
		TeamID:       "team-a",
	})
	retryAt := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Millisecond)
	if err := client.Report(
		context.Background(),
		"lease-rate-limited",
		LeaseReport{
			Outcome:       LeaseRateLimited,
			StatusCode:    http.StatusTooManyRequests,
			CooldownScope: LeaseCooldownQuota,
			RetryAt:       retryAt,
		},
	); err != nil {
		t.Fatal(err)
	}
	event := <-eventBodies
	if event["scope"] != string(LeaseCooldownQuota) ||
		event["retryAt"] != float64(retryAt.UnixMilli()) {
		t.Fatalf("event = %#v", event)
	}
}

func TestInvalidatingOneLeaseEvictsEveryCacheEntryForItsGeneration(
	t *testing.T,
) {
	var requests atomic.Int32
	now := time.Now().UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestNumber := requests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"teamId": "team-a",
			"lease": map[string]any{
				"leaseId":              fmt.Sprintf("lease-%d", requestNumber),
				"accountId":            "codex-a",
				"provider":             "codex",
				"authMode":             "oauth",
				"token":                fmt.Sprintf("access-%d", requestNumber),
				"label":                "Alice",
				"credentialGeneration": 7,
				"issuedAt":             now.Format(time.RFC3339),
				"expiresAt":            now.Add(5 * time.Minute).Format(time.RFC3339),
			},
		})
	}))
	defer server.Close()

	client := NewClient(Config{
		BaseURL:      server.URL,
		AccessToken:  "stack-access",
		RefreshToken: "stack-refresh",
		TeamID:       "team-a",
	})
	requestA := LeaseRequest{
		Provider:  account.ProviderCodex,
		AgentType: "codex",
		SessionID: "session-a",
	}
	requestB := requestA
	requestB.SessionID = "session-b"
	first, err := client.Lease(context.Background(), requestA)
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.Lease(context.Background(), requestB)
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("lease requests = %d, want 2", requests.Load())
	}

	client.InvalidateLease(first.ID)
	replacement, err := client.Lease(context.Background(), requestB)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.ID == second.ID {
		t.Fatalf(
			"lease %q from rejected account generation remained cached",
			second.ID,
		)
	}
	if requests.Load() != 3 {
		t.Fatalf("lease requests after invalidation = %d, want 3", requests.Load())
	}
}

func TestParseLeasePreservesQwenAnthropicTransportProvider(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	lease, err := parseLease(leaseWire{
		LeaseID: "lease-qwen", AccountID: "qwen-token:work",
		Provider: string(account.ProviderQwenAnthropic), AuthMode: string(account.AuthModeAPIKey),
		Token: "token-plan-key", CredentialGeneration: 1,
		IssuedAt: now.Format(time.RFC3339), ExpiresAt: now.Add(5 * time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Account.Provider != account.ProviderQwenAnthropic || lease.Account.ID != "qwen-token:work" {
		t.Fatalf("lease account = %+v", lease.Account)
	}
}

func TestLeaseSerializesAndCachesPreferredAndForcedAccountsSeparately(t *testing.T) {
	base := LeaseRequest{
		Provider: account.ProviderClaude, AgentType: "claude",
		SessionID: "session-a", Model: "claude-opus-4",
	}
	preferred := base
	preferred.PreferAccountID = "account-a"
	forced := base
	forced.ForceAccountID = "account-a"
	if leaseCacheKey(preferred) == leaseCacheKey(forced) {
		t.Fatal("soft preference and hard force shared one lease cache key")
	}

	for _, testCase := range []struct {
		name       string
		request    LeaseRequest
		wantPrefer any
		wantForce  any
	}{
		{name: "preferred", request: preferred, wantPrefer: "account-a"},
		{name: "forced", request: forced, wantForce: "account-a"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			now := time.Now().UTC()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if request["preferAccountId"] != testCase.wantPrefer || request["forceAccountId"] != testCase.wantForce {
					t.Errorf("lease routing fields = prefer %#v force %#v, want prefer %#v force %#v",
						request["preferAccountId"], request["forceAccountId"], testCase.wantPrefer, testCase.wantForce)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"teamId": "team-a",
					"lease": map[string]any{
						"leaseId": "lease-a", "accountId": "account-a",
						"provider": "claude", "authMode": "oauth", "token": "access-a",
						"credentialGeneration": 1,
						"issuedAt":             now.Format(time.RFC3339Nano),
						"expiresAt":            now.Add(5 * time.Minute).Format(time.RFC3339Nano),
					},
				})
			}))
			defer server.Close()
			client := NewClient(Config{
				Version: 1, BaseURL: DefaultBaseURL,
				AccessToken: "cmux-access", RefreshToken: "cmux-refresh",
				TeamID: "team-a", CredentialSource: CredentialSourceTeam,
				HostedURL: server.URL, TenantKey: "srt_0123456789abcdef0123456789abcdef",
			})
			client.HTTPClient = server.Client()
			if _, err := client.Lease(context.Background(), testCase.request); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAccountMutationsRequestCentralCredentialAdoption(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"account": map[string]any{
				"id":   "shared-account",
				"kind": "claude-oauth",
			},
		})
	}))
	defer server.Close()

	client := NewClient(Config{
		BaseURL:      server.URL,
		AccessToken:  "stack-access",
		RefreshToken: "stack-refresh",
		TeamID:       "team-a",
	})
	input := AccountUpload{
		"provider": "claude",
		"claudeAiOauth": map[string]any{
			"accessToken":  "access-only-for-test",
			"refreshToken": "refresh-only-for-test",
		},
	}
	if _, err := client.UploadAccount(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if _, err := client.RepairAccount(
		context.Background(),
		"shared-account",
		input,
	); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"/api/subrouter/accounts?adopt=1",
		"/api/subrouter/accounts/shared-account/repair?adopt=1",
	}
	if fmt.Sprint(paths) != fmt.Sprint(want) {
		t.Fatalf("request paths = %v, want %v", paths, want)
	}
}

func TestClientRefusesRedirectsWithStackCredentials(t *testing.T) {
	var redirectedRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectedRequests.Add(1)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/collect", http.StatusTemporaryRedirect)
	}))
	defer source.Close()

	client := NewClient(Config{
		BaseURL:      source.URL,
		AccessToken:  "stack-access",
		RefreshToken: "stack-refresh",
		TeamID:       "team-a",
	})
	if _, err := client.ListAccounts(context.Background()); err == nil {
		t.Fatal("redirect unexpectedly succeeded")
	}
	if redirectedRequests.Load() != 0 {
		t.Fatalf("credentialed redirect reached target %d times", redirectedRequests.Load())
	}
}

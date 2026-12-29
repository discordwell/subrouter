package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

const testTenantKey = "srt_0123456789abcdef0123456789abcdef"

// lessor is a client whose leases answer makes, over cmux.com or over the team's own server.
func lessor(t *testing.T, team bool, answer http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, session := "/api/subrouter/leases", "Bearer stack-access"
		if team {
			path, session = "/t/"+testTenantKey+"/_subrouter/leases", ""
		}
		if !strings.HasPrefix(r.URL.Path, path) || r.Header.Get("Authorization") != session {
			t.Errorf("%s was asked for with %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	config := Config{Version: 1, BaseURL: server.URL, AccessToken: "stack-access", RefreshToken: "stack-refresh", TeamID: "team"}
	if team {
		config.BaseURL, config.CredentialSource, config.HostedURL, config.TenantKey = DefaultBaseURL, CredentialSourceTeam, server.URL, testTenantKey
	}
	client := NewClient(config)
	client.HTTPClient = server.Client()
	return client
}

func leaseAnswer(id string, lasts time.Duration, changed map[string]any) map[string]any {
	now := time.Now().UTC()
	lease := map[string]any{
		"leaseId": id, "accountId": "ann@example.com", "provider": "codex", "authMode": "oauth", "token": "access-only",
		"credentialGeneration": 7, "sessionToken": "session_of_the_server",
		"issuedAt": now.Format(time.RFC3339Nano), "expiresAt": now.Add(lasts).Format(time.RFC3339Nano),
	}
	maps.Copy(lease, changed)
	return map[string]any{"teamId": "team", "lease": lease}
}

// A lease serves a chat until it is over or until its account is refused. A refusal that comes late, on the lease before, counts
// for the one after it too: both are of one login.
func TestALeaseServesUntilItsAccountIsRefused(t *testing.T) {
	for name, team := range map[string]bool{"cmux.com": false, "the team's server": true} {
		t.Run(name, func(t *testing.T) {
			lasts, leases := 5*time.Minute, 0
			var reports, tokens []any
			client := lessor(t, team, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if strings.HasSuffix(r.URL.Path, "/events") {
					reports = append(reports, body["outcome"], body["statusCode"])
					w.WriteHeader(http.StatusNoContent)
					return
				}
				leases++
				tokens = append(tokens, body["sessionToken"])
				_ = json.NewEncoder(w).Encode(leaseAnswer(fmt.Sprint("lease-", leases), lasts, nil))
			})
			ask := func(want string) {
				t.Helper()
				lease, err := client.Lease(t.Context(), LeaseRequest{Provider: account.ProviderCodex, AgentType: "codex", SessionID: "chat"})
				if err != nil || lease.ID != want || lease.Account.Token != "access-only" {
					t.Fatalf("got %+v, %v; want %s", lease, err, want)
				}
			}
			refuse := func(lease string, outcome LeaseOutcome, status int) {
				t.Helper()
				if err := client.Report(t.Context(), lease, LeaseReport{Outcome: outcome, StatusCode: status}); err != nil {
					t.Fatal(err)
				}
			}
			ask("lease-1")
			ask("lease-1")
			refuse("lease-1", LeaseUnauthorized, http.StatusUnauthorized)
			lasts = 10 * time.Second // too short to begin a turn with
			ask("lease-2")
			lasts = 5 * time.Minute
			ask("lease-3")
			refuse("lease-2", LeaseForbidden, http.StatusForbidden)
			ask("lease-4")
			if want := []any{"unauthorized", 401.0, "forbidden", 403.0}; !reflect.DeepEqual(reports, want) {
				t.Errorf("reported %v, want %v", reports, want)
			}
			if want := []any{nil, "session_of_the_server", "session_of_the_server", "session_of_the_server"}; !reflect.DeepEqual(tokens, want) {
				t.Errorf("the chat was asked for with %v, want %v", tokens, want)
			}
		})
	}
}

// What a server must not answer with is used for no turn and is not kept, and the error repeats no secret of it.
func TestAnswersThatAreNoLease(t *testing.T) {
	for name, changed := range map[string]map[string]any{
		"another account than the pin": {"accountId": "bob@example.com"},
		"another provider":             {"provider": "claude"},
		"another kind of login":        {"authMode": "apikey"},
		"with a refresh token":         {"refreshToken": "a-secret"},
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			client := lessor(t, true, func(w http.ResponseWriter, _ *http.Request) {
				asked++
				_ = json.NewEncoder(w).Encode(leaseAnswer("lease", 5*time.Minute, changed))
			})
			for range 2 {
				_, err := client.Lease(t.Context(), LeaseRequest{Provider: account.ProviderCodex, RequiredAuthMode: account.AuthModeOAuth,
					AgentType: "codex", SessionID: "chat", ForceAccountID: "ann@example.com"})
				if err == nil || strings.Contains(err.Error(), "access-only") || strings.Contains(err.Error(), "a-secret") {
					t.Errorf("the answer is taken, or its error names a secret: %v", err)
				}
			}
			if asked != 2 {
				t.Errorf("asked %d times, want 2: the first answer was kept", asked)
			}
		})
	}
}

func TestAnErrorOfTheServerRepeatsNoSecret(t *testing.T) {
	for name, team := range map[string]bool{"cmux.com": false, "the team's server": true} {
		client := lessor(t, team, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "7")
			http.Error(w, `{"error":"rejected a-secret"}`, http.StatusServiceUnavailable)
		})
		_, err := client.Lease(t.Context(), LeaseRequest{Provider: account.ProviderCodex, AgentType: "codex", SessionID: "chat"})
		var refused *HTTPStatusError
		if err == nil || strings.Contains(err.Error(), "a-secret") {
			t.Errorf("%s: %v", name, err)
		} else if team && (!errors.As(err, &refused) || refused.StatusCode != http.StatusServiceUnavailable || refused.RetryAfter != "7") {
			t.Errorf("%s: %#v, want the status and when to come again", name, err)
		}
	}
}

func TestConcurrentFirstLeasesShareServerSessionCapability(t *testing.T) {
	t.Parallel()
	const key = "srt_0123456789abcdef0123456789abcdef"
	var requests atomic.Int32
	var mu sync.Mutex
	var requestTokens []string
	firstArrived := make(chan struct{})
	releaseFirst := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		number := requests.Add(1)
		mu.Lock()
		requestTokens = append(requestTokens, fmt.Sprint(request["sessionToken"]))
		mu.Unlock()
		if number == 1 {
			close(firstArrived)
			<-releaseFirst
		}
		now := time.Now().UTC()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"teamId": "team-1",
			"lease": map[string]any{
				"leaseId": fmt.Sprintf("lease-%d", number), "accountId": "user@example.com",
				"provider": "codex", "authMode": "oauth", "token": "access-only",
				"label": "user@example.com", "credentialGeneration": 1,
				"sessionToken": "session_server_issued",
				"issuedAt":     now.Format(time.RFC3339Nano),
				"expiresAt":    now.Add(5 * time.Minute).Format(time.RFC3339Nano),
			},
		})
	}))
	defer server.Close()
	client := NewClient(Config{
		Version: 1, BaseURL: DefaultBaseURL,
		AccessToken: "cmux-access", RefreshToken: "cmux-refresh",
		TeamID: "team-1", CredentialSource: CredentialSourceTeam,
		HostedURL: server.URL, TenantKey: key,
	})
	client.HTTPClient = server.Client()
	base := LeaseRequest{
		Provider: account.ProviderCodex, RequiredAuthMode: account.AuthModeOAuth,
		AgentType: "codex", SessionID: "session-1", UserEmail: "alice@example.com",
	}
	first := base
	first.Model = "gpt-5"
	second := base
	second.Model = "gpt-5-codex"
	results := make(chan error, 2)
	go func() { _, err := client.Lease(context.Background(), first); results <- err }()
	select {
	case <-firstArrived:
	case err := <-results:
		t.Fatalf("first lease failed before request: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first lease did not reach server")
	}
	go func() { _, err := client.Lease(context.Background(), second); results <- err }()
	time.Sleep(50 * time.Millisecond)
	close(releaseFirst)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	tokens := append([]string(nil), requestTokens...)
	mu.Unlock()
	if len(tokens) != 2 || tokens[0] != "<nil>" || tokens[1] != "session_server_issued" {
		t.Fatalf("request session tokens = %#v", tokens)
	}
}

func TestConcurrentUsersWithSameSessionDoNotShareServerSessionCapability(t *testing.T) {
	t.Parallel()
	const key = "srt_0123456789abcdef0123456789abcdef"
	var requests atomic.Int32
	var mu sync.Mutex
	requestTokens := make(map[string]string)
	bothArrived := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		userEmail := fmt.Sprint(request["userEmail"])
		mu.Lock()
		requestTokens[userEmail] = fmt.Sprint(request["sessionToken"])
		mu.Unlock()
		if requests.Add(1) == 2 {
			close(bothArrived)
		}
		<-release
		now := time.Now().UTC()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"teamId": "team-1",
			"lease": map[string]any{
				"leaseId": "lease-" + userEmail, "accountId": userEmail,
				"provider": "codex", "authMode": "oauth", "token": "access-only",
				"label": userEmail, "email": userEmail, "credentialGeneration": 1,
				"sessionToken": "session-" + userEmail,
				"issuedAt":     now.Format(time.RFC3339Nano),
				"expiresAt":    now.Add(5 * time.Minute).Format(time.RFC3339Nano),
			},
		})
	}))
	defer server.Close()
	client := NewClient(Config{
		Version: 1, BaseURL: DefaultBaseURL,
		AccessToken: "cmux-access", RefreshToken: "cmux-refresh",
		TeamID: "team-1", CredentialSource: CredentialSourceTeam,
		HostedURL: server.URL, TenantKey: key,
	})
	client.HTTPClient = server.Client()
	base := LeaseRequest{
		Provider: account.ProviderCodex, RequiredAuthMode: account.AuthModeOAuth,
		AgentType: "codex", SessionID: "shared-session",
	}
	results := make(chan error, 2)
	for _, email := range []string{"alice@example.com", "bob@example.com"} {
		request := base
		request.UserEmail = email
		go func() { _, err := client.Lease(context.Background(), request); results <- err }()
	}
	select {
	case <-bothArrived:
		close(release)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("distinct users were serialized behind one session capability flight")
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	tokens := make(map[string]string, len(requestTokens))
	for email, token := range requestTokens {
		tokens[email] = token
	}
	mu.Unlock()
	if len(tokens) != 2 || tokens["alice@example.com"] != "<nil>" || tokens["bob@example.com"] != "<nil>" {
		t.Fatalf("first request tokens = %#v, want independent empty capabilities", tokens)
	}
}

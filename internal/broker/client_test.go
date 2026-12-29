package broker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/account"
)

func TestSaveConfigUsesOwnerOnlyPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "cloud.json")
	if err := SaveConfig(path, Config{AccessToken: "stack-access", RefreshToken: "stack-refresh", TeamID: "team"}); err != nil {
		t.Fatal(err)
	}
	file, err := os.Stat(path)
	if err != nil || file.Mode().Perm() != 0o600 {
		t.Errorf("the login of cmux.com lies in %v (%v), want it for its owner alone", file, err)
	}
	if loaded, err := LoadConfig(path); err != nil || !loaded.Ready() {
		t.Errorf("loaded is %+v, %v", loaded, err)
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

// A lease serves a chat until it is over or until its account is refused, and then every chat of this machine leaves that login. A refusal
// that comes late, on the lease before, counts for the one after it too: both are of one login. A wish for an account is no pin on it, so
// one answer does not do for both. The names of the fields are read by cmux.com and by the team's own server.
func TestALeaseServesUntilItsAccountIsRefused(t *testing.T) {
	for name, team := range map[string]bool{"cmux.com": false, "the team's server": true} {
		t.Run(name, func(t *testing.T) {
			lasts, leases := 5*time.Minute, 0
			var reports, tokens []any
			var asked map[string]any
			client := lessor(t, team, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if strings.HasSuffix(r.URL.Path, "/events") {
					if reports = append(reports, body["outcome"], body["statusCode"], body["scope"], body["retryAt"]); team {
						w.WriteHeader(http.StatusNoContent)
					} else {
						_, _ = io.WriteString(w, `{"ok":true}`)
					}
					return
				}
				leases++
				if asked = body; body["sessionId"] == "chat" {
					tokens = append(tokens, body["sessionToken"])
				}
				_ = json.NewEncoder(w).Encode(leaseAnswer(fmt.Sprint("lease-", leases), lasts, nil))
			})
			ask := func(want string, request LeaseRequest) {
				t.Helper()
				request.Provider, request.AgentType = account.ProviderCodex, "codex"
				lease, err := client.Lease(t.Context(), request)
				if err != nil || lease.ID != want || lease.Account.Token != "access-only" {
					t.Fatalf("got %+v, %v; want %s", lease, err, want)
				}
			}
			tell := func(lease string, report LeaseReport) {
				t.Helper()
				if err := client.Report(t.Context(), lease, report); err != nil {
					t.Fatal(err)
				}
			}
			chat, other := LeaseRequest{SessionID: "chat"}, LeaseRequest{SessionID: "another chat"}
			ask("lease-1", chat)
			ask("lease-1", chat)
			ask("lease-2", other)
			tell("lease-1", LeaseReport{Outcome: LeaseUnauthorized, StatusCode: http.StatusUnauthorized})
			lasts = 10 * time.Second // too short to begin a turn with
			ask("lease-3", chat)
			lasts = 5 * time.Minute
			ask("lease-4", chat)
			ask("lease-5", other)
			again := time.Now().Add(3 * time.Hour)
			tell("lease-3", LeaseReport{Outcome: LeaseRateLimited, StatusCode: http.StatusTooManyRequests, CooldownScope: LeaseCooldownQuota, RetryAt: again})
			ask("lease-6", chat)
			if want := []any{"unauthorized", 401.0, nil, nil, "rate_limited", 429.0, "quota", float64(again.UnixMilli())}; !reflect.DeepEqual(reports, want) {
				t.Errorf("reported %v, want %v", reports, want)
			}
			if want := []any{nil, "session_of_the_server", "session_of_the_server", "session_of_the_server"}; !reflect.DeepEqual(tokens, want) {
				t.Errorf("the chat was asked for with %v, want %v", tokens, want)
			}
			ask("lease-7", LeaseRequest{SessionID: "chat", UserEmail: "bob@example.com"})
			ask("lease-8", LeaseRequest{SessionID: "chat", PreferAccountID: "ann@example.com", UserEmail: "bob@example.com"})
			if asked["preferAccountId"] != "ann@example.com" || asked["forceAccountId"] != nil || asked["userEmail"] != "bob@example.com" {
				t.Errorf("a wish is sent as %v", asked)
			}
			ask("lease-9", LeaseRequest{SessionID: "chat", ForceAccountID: "ann@example.com"})
			if asked["forceAccountId"] != "ann@example.com" || asked["preferAccountId"] != nil {
				t.Errorf("a pin is sent as %v", asked)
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

// The first two requests of one chat, for two models, go one after the other: the second shows the token that the server gave with the
// first, or the server takes them for two chats. Two people whose chats have one name do not wait for each other.
func TestTheFirstLeasesOfAChat(t *testing.T) {
	for name, row := range map[string]struct {
		asks   [2]LeaseRequest
		beside bool
	}{
		"two models of one chat":            {[2]LeaseRequest{{Model: "gpt-5", UserEmail: "ann@example.com"}, {Model: "gpt-5-codex", UserEmail: "ann@example.com"}}, false},
		"two people with chats of one name": {[2]LeaseRequest{{UserEmail: "ann@example.com"}, {UserEmail: "bob@example.com"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var tokens []any
				client := NewClient(Config{Version: 1, BaseURL: DefaultBaseURL, AccessToken: "a", RefreshToken: "r", TeamID: "team",
					CredentialSource: CredentialSourceTeam, HostedURL: "https://sr.example.com", TenantKey: testTenantKey})
				client.HTTPClient = &http.Client{Transport: answers(func(w http.ResponseWriter, r *http.Request) {
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					mu.Lock()
					tokens = append(tokens, body["sessionToken"])
					id := fmt.Sprint("lease-", len(tokens))
					mu.Unlock()
					time.Sleep(time.Second) // the server
					_ = json.NewEncoder(w).Encode(leaseAnswer(id, 5*time.Minute, nil))
				})}
				began := time.Now()
				var both sync.WaitGroup
				for _, ask := range row.asks {
					ask.Provider, ask.AgentType, ask.SessionID = account.ProviderCodex, "codex", "chat"
					both.Go(func() {
						if _, err := client.Lease(t.Context(), ask); err != nil {
							t.Error(err)
						}
					})
				}
				both.Wait()
				took, want := time.Since(began), []any{nil, "session_of_the_server"}
				if row.beside {
					want = []any{nil, nil}
				}
				if !reflect.DeepEqual(tokens, want) || (took < 2*time.Second) != row.beside {
					t.Errorf("asked with %v in %s, want %v, side by side: %v", tokens, took, want, row.beside)
				}
			})
		})
	}
}

// answers is a server without a socket.
type answers http.HandlerFunc

func (a answers) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	a(w, r)
	answer := w.Result()
	answer.Request = r
	return answer, nil
}

// What this machine asks its server for beside leases. A login that is sent has to be renewed there at once (adopt=1), so that two holders
// do not end each other's. The state of the pool is read as it is kept: ?refresh=1 would renew every login of it (PATCHES §44). And the
// login of cmux.com follows no redirect to another host.
func TestWhatAClientAsksItsServerFor(t *testing.T) {
	var asked []string
	server := func(w http.ResponseWriter, r *http.Request) {
		var body struct{ TargetAccountID string }
		raw, _ := io.ReadAll(r.Body)
		if asked = append(asked, r.Method+" "+r.URL.Host+r.URL.RequestURI()); json.Unmarshal(raw, &body) == nil && strings.Contains(string(raw), `"targetAccountID"`) {
			asked = append(asked, "for "+body.TargetAccountID)
		}
		switch {
		case r.Method == http.MethodPost:
			_, _ = io.WriteString(w, `{"account":{"id":"the-account","kind":"claude-oauth"}}`)
		case r.URL.Host == "elsewhere.example":
			_, _ = io.WriteString(w, `{"accounts":[]}`)
		case strings.HasSuffix(r.URL.Path, "/_subrouter/accounts"):
			_, _ = io.WriteString(w, `[{"id":"apikey:work","provider":"claude","auth_mode":"apikey"}]`)
		case strings.HasSuffix(r.URL.Path, "/usage-status"):
			_, _ = io.WriteString(w, `[{"id":"ann@example.com"}]`)
		default:
			http.Redirect(w, r, "https://elsewhere.example/collect", http.StatusTemporaryRedirect)
		}
	}
	config := Config{Version: 1, BaseURL: "https://cmux.example", AccessToken: "stack-access", RefreshToken: "stack-refresh", TeamID: "team"}
	cloud := NewClient(config)
	config.CredentialSource, config.HostedURL, config.TenantKey = CredentialSourceHosted, "https://sr.example.com", testTenantKey
	hosted := NewClient(config)
	for _, client := range []*Client{cloud, hosted} {
		client.HTTPClient.Transport = answers(server)
	}
	login := AccountUpload{"provider": "claude", "claudeAiOauth": map[string]any{"accessToken": "a", "refreshToken": "r"}}
	_, sent := cloud.UploadAccount(t.Context(), login)
	_, repaired := cloud.RepairAccount(t.Context(), "the-account", login)
	_, atTheTeams := hosted.RepairAccount(t.Context(), "the-account", login)
	var rows []struct{ ID string }
	read := hosted.UsageStatus(t.Context(), &rows)
	if err := errors.Join(sent, repaired, atTheTeams, read); err != nil || len(rows) != 1 || rows[0].ID != "ann@example.com" {
		t.Errorf("%v, and the state of the pool is %+v", err, rows)
	}
	if all, err := hosted.ListAccounts(t.Context()); err != nil || len(all) != 1 || all[0].Kind != "anthropic-apikey" { // by which sr asks for a key or for a login
		t.Errorf("the team's accounts are %+v, %v", all, err)
	}
	if _, err := cloud.ListAccounts(t.Context()); err == nil {
		t.Error("an answer that leads elsewhere is taken")
	}
	if want := []string{"POST cmux.example/api/subrouter/accounts?adopt=1", "POST cmux.example/api/subrouter/accounts/the-account/repair?adopt=1",
		"POST sr.example.com/t/" + testTenantKey + "/_subrouter/accounts", "for the-account",
		"GET sr.example.com/t/" + testTenantKey + "/_subrouter/usage-status", "GET sr.example.com/t/" + testTenantKey + "/_subrouter/accounts", "GET cmux.example/api/subrouter/accounts"}; !slices.Equal(asked, want) {
		t.Errorf("asked for %q, want %q", asked, want)
	}
}

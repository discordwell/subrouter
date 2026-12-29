package proxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
	"github.com/discordwell/subrouter/internal/stackauth"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

type fakeStackVerifier struct {
	claims stackauth.Claims
	err    error
}

// Until a tenant's usage is read for the first time, its logins come before its keys, and both protocols of the Qwen plan are one
// account to the scheduler.
func TestANewTenantsLoginsComeBeforeItsKeys(t *testing.T) {
	available := []accounts.Account{
		{ID: "a-key", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey},
		{ID: "login", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		{ID: "qwen-token:direct", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey},
		{ID: "qwen-token:anthropic", Provider: accounts.ProviderQwenAnthropic, AuthMode: accounts.AuthModeAPIKey},
	}
	scheduler := selectacct.NewScheduler(tenantFallbackScores(available))
	if picked, err := scheduler.Pick(SchedulerAccounts(available[:2])); err != nil || picked.ID != "login" {
		t.Errorf("a new chat goes to %q, %v; want the login", picked.ID, err)
	}
	for _, account := range available[2:] {
		if _, known := scheduler.LookupScore(accounts.ProviderQwenToken, account.ID); !known {
			t.Errorf("the scheduler does not know %s", account.ID)
		}
	}
}

func (f fakeStackVerifier) Verify(context.Context, string) (stackauth.Claims, error) {
	return f.claims, f.err
}

type fakeStackTeams struct {
	teams []stackauth.Team
	err   error
}

type signalLogWriter struct {
	match string
	seen  chan struct{}
}

func (w signalLogWriter) Write(body []byte) (int, error) {
	if strings.Contains(string(body), w.match) {
		select {
		case w.seen <- struct{}{}:
		default:
		}
	}
	return len(body), nil
}

const testStackTenantDeleteToken = "0123456789abcdef0123456789abcdef-delete"

func (f fakeStackTeams) ListTeams(context.Context, string) ([]stackauth.Team, error) {
	return f.teams, f.err
}

// newMultiTenantFixture builds an upstream that echoes the Authorization
// header it received, a legacy single-tenant base Server with one account, and
// a MultiTenant wrapper over a fresh registry.
func newMultiTenantFixture(t *testing.T) (*tenant.Registry, http.Handler, func() string) {
	return newMultiTenantFixtureWithAccountImportToken(t, "")
}

func newMultiTenantFixtureWithAccountImportToken(
	t *testing.T,
	accountImportToken string,
) (*tenant.Registry, http.Handler, func() string) {
	return newMultiTenantFixtureWithTransport(t, accountImportToken, nil)
}

func newMultiTenantFixtureWithTransport(
	t *testing.T,
	accountImportToken string,
	transport http.RoundTripper,
) (*tenant.Registry, http.Handler, func() string) {
	t.Helper()
	var lastAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(lastAuth))
	}))
	t.Cleanup(upstream.Close)
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	legacySessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID:       "legacy@example.com",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "legacy-token",
		}},
		Sessions:           legacySessions,
		Scheduler:          selectacct.NewScheduler(nil),
		MaxBodyBytes:       1024,
		AdminToken:         "operators-admin-token",
		AccountImportToken: accountImportToken,
		Transport:          transport,
	}
	registry := tenant.NewRegistry(t.TempDir())
	multi := &MultiTenant{Base: base, Registry: registry}
	return registry, multi.Handler(base.Handler()), func() string { return lastAuth }
}

func TestTenantServerScopesKimiProfilesToTenantState(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	created, _, err := registry.Create("kimi-isolated")
	if err != nil {
		t.Fatal(err)
	}
	multi := &MultiTenant{Base: Server{}, Registry: registry}
	server, err := multi.newTenantServer(t.Context(), created)
	if err != nil {
		t.Fatal(err)
	}
	store := server.AccountRef.kimiStore()
	wantDir := filepath.Join(registry.Dir(created.ID), "kimi")
	if store.ManagedDir != wantDir || filepath.Dir(store.Path) != wantDir {
		t.Fatalf("tenant Kimi store = path %q managed %q, want root %q", store.Path, store.ManagedDir, wantDir)
	}
	if _, err := store.RefreshAccount(t.Context(), http.DefaultClient, accounts.Account{
		ID: "kimi-code", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth,
	}); err == nil {
		t.Fatalf("tenant singleton Kimi refresh error = %v", err)
	}
	installed, err := store.SaveManagedCredential("work", agentkimi.CredentialInfo{
		AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if installed.ID != "kimi-subscription:work" {
		t.Fatalf("installed account = %+v", installed)
	}
	entries, err := os.ReadDir(wantDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("tenant Kimi credential was not stored under tenant state: entries=%v err=%v", entries, err)
	}
}

// A tenant's login may be of the person that runs the daemon. Its renewal is the tenant's: the login of their own Codex stays.
func TestATenantsRenewalLeavesTheLoginOfTheDaemonsUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	token := func(name string, lasts time.Duration) string {
		return proxyTestCodexJWT("ann@example.com", name, time.Now().Add(lasts))
	}
	own := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"refresh_token":"own","id_token":%q,"account_id":"workspace"}}`, token("own", time.Hour), token("id", time.Hour))
	if err := errors.Join(os.MkdirAll(filepath.Join(home, ".codex"), 0o700), os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(own), 0o600)); err != nil {
		t.Fatal(err)
	}
	renewed := fmt.Sprintf(`{"access_token":%q,"refresh_token":"renewed","id_token":%q}`, token("renewed", time.Hour), token("id", time.Hour))
	registry, handler, _ := newMultiTenantFixtureWithTransport(t, "", proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(renewed))}, nil
	}))
	created, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	store := accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "ann@example.com", Provider: accounts.ProviderCodex, OAuthCredentialOrigin: accounts.CodexOAuthOriginServerAttested,
		Auth: accounts.CodexAuthFile{AuthMode: "chatgpt", Tokens: &accounts.CodexTokens{
			AccessToken: token("old", -time.Hour), RefreshToken: "old", IDToken: token("id", time.Hour), AccountID: "workspace"}},
	}); err != nil {
		t.Fatal(err)
	}
	doProxyRequest(t, handler, "/t/"+key+"/v1/responses", "chat")
	if stored, _, err := store.FindStoredKey("ann@example.com"); err != nil || stored.Auth.Tokens == nil || stored.Auth.Tokens.RefreshToken != "renewed" {
		t.Fatalf("calibration: the tenant's login was not renewed: %+v, %v", stored.Auth.Tokens, err)
	}
	if now, err := os.ReadFile(filepath.Join(home, ".codex", "auth.json")); err != nil || string(now) != own {
		t.Errorf("the login of the daemon's user is now %s, %v", now, err)
	}
}

func writeTenantAPIKeyAccount(t *testing.T, registry *tenant.Registry, tenantID, email, apiKey string) {
	t.Helper()
	dir := filepath.Join(registry.Dir(tenantID), "codex", "accounts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"email":%q,"addedAt":"2026-01-01T00:00:00Z","auth":{"auth_mode":"apikey","OPENAI_API_KEY":%q}}`, email, apiKey)
	name := strings.NewReplacer("@", "_at_", ":", "_").Replace(email)
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func doProxyRequest(t *testing.T, handler http.Handler, path, sessionID string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := requestFromHere(http.MethodPost, path, strings.NewReader(`{}`))
	if sessionID != "" {
		req.Header.Set("X-Subrouter-Session", sessionID)
	}
	for _, fn := range mutate {
		fn(req)
	}
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	return resp
}

// Until 2026-12-29 a tenant's server was a copy of the operator's with some fields cleared. So a shared proxy token refused every
// turn of every tenant, a tenant's key spent the operator's AWS, Azure and Fable keys, and the health page named the operator's
// account. And a tenant's turn ended at the first bad answer of the provider, where the operator's waits. The operator here has
// everything that serve can give.
func TestATenantHasNothingOfTheOperators(t *testing.T) {
	var mu sync.Mutex
	spent, stumble := map[string]int{}, true
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		spent[r.Header.Get("X-Api-Key")+r.Header.Get("Authorization")]++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case stumble:
			stumble = false
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"upstream connect error"}}`)
		case strings.Contains(string(body), "fable"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"no more"}}`)
		default:
			_, _ = io.WriteString(w, `{"input_tokens":1}`)
		}
	}))
	t.Cleanup(provider.Close)
	operators := func(name string) http.RoundTripper {
		return proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			spent[name]++
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})
	}
	named, _ := namedTokenServer(t)
	base := Server{
		ClaudeUpstream: mustParseURL(t, provider.URL), CodexUpstream: mustParseURL(t, provider.URL), Sessions: newSessionStore(t),
		Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1 << 20,
		Accounts:        []accounts.Account{{ID: "operator@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "operators-key"}},
		LocalProxyToken: "shared-proxy-token", AdminToken: "shared-admin-token", AccessTokens: named.AccessTokens,
		IdentityAccountID: "operator@example.com", IdentityPinRequired: true,
		ClaudeFableAPIKey: "operators-fable-key", FableBedrockPrimary: true,
		Bedrock: &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: operators("aws")},
		AzureCodex: &AzureCodexConfig{Transport: operators("azure"), Endpoints: []AzureCodexEndpoint{
			{Name: "operators-azure", BaseURL: mustParseURL(t, "https://azure.example.com/openai/v1"), APIKey: "operators-azure-key"},
		}},
	}
	waitsFor(5 * time.Second).on(&base)
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := (accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}).SaveStored(accounts.StoredCodexAccount{
		Email: "claude-key", Provider: accounts.ProviderClaude, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-tenant"},
	}); err != nil {
		t.Fatal(err)
	}
	multi := &MultiTenant{Base: base, Registry: registry}
	handler := multi.Handler(base.Handler())
	ask := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/t/"+key+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Claude-Code-Session-Id", "a-chat")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	if got := ask(http.MethodPost, "/v1/messages/count_tokens", `{"model":"claude-sonnet-4-5","messages":[]}`); got.Code != http.StatusOK {
		t.Errorf("a turn at a bad moment of the provider = %d %q", got.Code, got.Body)
	}
	if got := ask(http.MethodGet, "/_subrouter/health", ""); got.Code != http.StatusOK || strings.Contains(got.Body.String(), "operator") {
		t.Errorf("the health page = %d %s", got.Code, got.Body)
	}
	ask(http.MethodPost, "/bedrock/model/anthropic.claude/invoke", `{}`)
	ask(http.MethodPost, "/v1/messages", `{"model":"claude-fable-5-2","max_tokens":1,"messages":[]}`)
	ask(http.MethodPost, "/v1/responses", `{"model":"gpt-5.4","input":[]}`)
	mu.Lock()
	if stumble || spent["sk-tenant"] < 2 {
		t.Errorf("the provider was asked %d times on the tenant's key", spent["sk-tenant"])
	}
	for with := range spent {
		if with != "sk-tenant" {
			t.Errorf("a tenant's request went out on %q", with)
		}
	}
	mu.Unlock()
	// Whether an operator ever made an administrator's token says nothing about a tenant's passes.
	if got := ask(http.MethodPost, "/internal/v1/session-leases", `{}`); got.Code != http.StatusBadRequest {
		t.Errorf("an empty question for a pass = %d %q", got.Code, got.Body)
	}
}

func TestMultiTenantIsolatesAccountPools(t *testing.T) {
	registry, handler, _ := newMultiTenantFixture(t)
	alpha, keyA, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, keyB, err := registry.Create("beta")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, alpha.ID, "apikey:a", "sk-tenant-a")
	writeTenantAPIKeyAccount(t, registry, beta.ID, "apikey:b", "sk-tenant-b")

	for i := 0; i < 3; i++ {
		resp := doProxyRequest(t, handler, "/t/"+keyA+"/v1/responses", fmt.Sprintf("sess-a-%d", i))
		if resp.Code != http.StatusOK {
			t.Fatalf("tenant A status = %d, body = %s", resp.Code, resp.Body.String())
		}
		if got := resp.Body.String(); got != "Bearer sk-tenant-a" {
			t.Fatalf("tenant A routed with %q", got)
		}
	}
	resp := doProxyRequest(t, handler, "/t/"+keyB+"/v1/responses", "sess-b")
	if got := resp.Body.String(); got != "Bearer sk-tenant-b" {
		t.Fatalf("tenant B routed with %q", got)
	}

	// Header-borne key (how Claude Code sends ANTHROPIC_AUTH_TOKEN) routes to
	// the same tenant pool without a path prefix.
	resp = doProxyRequest(t, handler, "/v1/responses", "sess-a-header", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+keyA)
	})
	if got := resp.Body.String(); got != "Bearer sk-tenant-a" {
		t.Fatalf("header-key routing used %q", got)
	}
	resp = doProxyRequest(t, handler, "/v1/responses", "sess-b-header", func(r *http.Request) {
		r.Header.Set("X-Api-Key", keyB)
	})
	if got := resp.Body.String(); got != "Bearer sk-tenant-b" {
		t.Fatalf("x-api-key routing used %q", got)
	}

	// Without a tenant's key nobody has the operator's pool.
	resp = doProxyRequest(t, handler, "/v1/responses", "sess-operator")
	if resp.Code != http.StatusForbidden {
		t.Fatalf("a turn with no key = %d %q", resp.Code, resp.Body.String())
	}
}

func TestMultiTenantRejectsUnknownKeys(t *testing.T) {
	const unknown = "srt_00000000000000000000000000000000"
	for _, tenants := range []string{"none yet", "one", "the last one is deleted"} {
		registry, handler, _ := newMultiTenantFixture(t)
		keys := []string{unknown}
		if tenants != "none yet" {
			created, key, err := registry.Create("alpha")
			if err != nil {
				t.Fatal(err)
			}
			if tenants != "one" {
				_, retired := registry.RetireExternal(created.ID)
				if _, err := registry.DeleteRetired(created.ID); errors.Join(retired, err) != nil {
					t.Fatal(retired, err)
				}
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			inPath := doProxyRequest(t, handler, "/t/"+key+"/v1/responses", "s")
			inHeader := doProxyRequest(t, handler, "/v1/responses", "s", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) })
			if inPath.Code != http.StatusUnauthorized || inHeader.Code != http.StatusUnauthorized {
				t.Errorf("tenants: %s. A key that opens nothing is answered with %d in the path and %d in the header, want 401", tenants, inPath.Code, inHeader.Code)
			}
		}
		if got := doProxyRequest(t, handler, "/t/not-a-key/v1/responses", "s"); got.Code != http.StatusUnauthorized {
			t.Errorf("tenants: %s. What is no key is answered with %d, want 401", tenants, got.Code)
		}
	}
}

// A build that takes no team's key is no good, and that a person ends the keys, or that strangers guess some, says nothing about it. A
// refused key was counted nowhere, so of a build that refused every team its supervisor heard that nobody had asked (2026-12-29).
func TestABuildThatRefusesEveryTeam(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	t.Cleanup(provider.Close)
	registry, keys := tenant.NewRegistry(t.TempDir()), []string{}
	for _, name := range []string{"alpha", "beta"} {
		created, key, err := registry.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:"+name, "sk-"+name)
		keys = append(keys, key)
	}
	// says is what a build that reads this registry says of itself, once two chats of each key have asked it three times.
	says := func(registry *tenant.Registry, keys []string, meanwhile func()) SettingsReport {
		base := Server{Upstream: mustParseURL(t, provider.URL), MaxBodyBytes: 1024, Traffic: NewTrafficStats(time.Now()), Lifecycle: NewLifecycle()}
		handler := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
		time.Sleep(20 * time.Millisecond) // a file's time is that of the last tick
		meanwhile()
		for range 3 {
			for _, key := range keys {
				doProxyRequest(t, handler, "/t/"+key+"/v1/responses", "one")
				doProxyRequest(t, handler, "/v1/responses", "two", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) })
			}
		}
		return SettingsReport{Callers: base.Traffic.Callers()}
	}
	nothing := func() {}
	before := says(registry, keys, nothing)
	judge := func(page SettingsReport) Verdict {
		return Judge(before, ServedBy(before.Callers, nil), page, time.Minute)
	}
	if is := judge(says(registry, keys, nothing)); is.Fault != nil || !is.Serves {
		t.Errorf("a good build: %v (it %s)", is.Fault, is.Says)
	}
	if is := judge(says(tenant.NewRegistry(t.TempDir()), keys, nothing)); is.Fault == nil {
		t.Errorf("a build that finds no team stays: it %s", is.Says)
	}
	if is := judge(says(registry, []string{"srt_" + strings.Repeat("0", 32), "srt_" + strings.Repeat("1", 32)}, nothing)); is.Fault != nil {
		t.Errorf("strangers with made-up keys: %v", is.Fault)
	}
	if is := judge(says(registry, keys, func() {
		for _, key := range keys {
			team, _, _, err := registry.ResolveCredential(key)
			if _, gone := registry.RevokeKey(team.ID, key); err != nil || gone != nil {
				t.Fatal(err, gone)
			}
		}
	})); is.Fault != nil {
		t.Errorf("a person has ended every key: %v", is.Fault)
	}
}

func TestMultiTenantKeyRevocationAndRotation(t *testing.T) {
	registry, handler, _ := newMultiTenantFixture(t)
	created, key, err := registry.Create("gamma")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:g", "sk-tenant-g")

	if resp := doProxyRequest(t, handler, "/t/"+key+"/v1/responses", "s1"); resp.Code != http.StatusOK {
		t.Fatalf("initial key status = %d", resp.Code)
	}

	// Mint a second key through the admin API, then revoke the first.
	keysReq := loopbackAdminRequest(http.MethodPost, "/_subrouter/tenants/"+created.ID+"/keys", nil)
	keysReq.Header.Set("Authorization", "Bearer operators-admin-token")
	keysResp := httptest.NewRecorder()
	handler.ServeHTTP(keysResp, keysReq)
	if keysResp.Code != http.StatusOK {
		t.Fatalf("key create status = %d, body = %s", keysResp.Code, keysResp.Body.String())
	}
	var minted struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(keysResp.Body.Bytes(), &minted); err != nil {
		t.Fatal(err)
	}

	revokeReq := loopbackAdminRequest(http.MethodDelete, "/_subrouter/tenants/"+created.ID+"/keys/"+created.Keys[0].Prefix, nil)
	revokeReq.Header.Set("Authorization", "Bearer operators-admin-token")
	revokeResp := httptest.NewRecorder()
	handler.ServeHTTP(revokeResp, revokeReq)
	if revokeResp.Code != http.StatusOK {
		t.Fatalf("revoke status = %d, body = %s", revokeResp.Code, revokeResp.Body.String())
	}

	if resp := doProxyRequest(t, handler, "/t/"+key+"/v1/responses", "s2"); resp.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key status = %d", resp.Code)
	}
	resp := doProxyRequest(t, handler, "/t/"+minted.Key+"/v1/responses", "s3")
	if resp.Code != http.StatusOK || resp.Body.String() != "Bearer sk-tenant-g" {
		t.Fatalf("rotated key = %d %q", resp.Code, resp.Body.String())
	}
}

func TestMultiTenantStickySessionsScopedPerTenant(t *testing.T) {
	registry, handler, _ := newMultiTenantFixture(t)
	alpha, keyA, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, keyB, err := registry.Create("beta")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, alpha.ID, "apikey:a1", "sk-a1")
	writeTenantAPIKeyAccount(t, registry, alpha.ID, "apikey:a2", "sk-a2")
	writeTenantAPIKeyAccount(t, registry, beta.ID, "apikey:b1", "sk-b1")

	const sharedSession = "shared-session-id"
	first := doProxyRequest(t, handler, "/t/"+keyA+"/v1/responses", sharedSession)
	if first.Code != http.StatusOK {
		t.Fatalf("tenant A status = %d", first.Code)
	}
	assigned := first.Body.String()
	if assigned != "Bearer sk-a1" && assigned != "Bearer sk-a2" {
		t.Fatalf("tenant A assigned %q", assigned)
	}
	for i := 0; i < 3; i++ {
		resp := doProxyRequest(t, handler, "/t/"+keyA+"/v1/responses", sharedSession)
		if resp.Body.String() != assigned {
			t.Fatalf("sticky assignment moved from %q to %q", assigned, resp.Body.String())
		}
	}
	// The same session ID on tenant B must not see or reuse tenant A's
	// assignment; it gets tenant B's own account.
	resp := doProxyRequest(t, handler, "/t/"+keyB+"/v1/responses", sharedSession)
	if resp.Body.String() != "Bearer sk-b1" {
		t.Fatalf("tenant B session got %q", resp.Body.String())
	}
	// And tenant A keeps its assignment afterwards.
	resp = doProxyRequest(t, handler, "/t/"+keyA+"/v1/responses", sharedSession)
	if resp.Body.String() != assigned {
		t.Fatalf("tenant A assignment clobbered by tenant B: %q", resp.Body.String())
	}
}

func TestMultiTenantScopedControlEndpoints(t *testing.T) {
	registry, handler, _ := newMultiTenantFixtureWithAccountImportToken(t, "the-operators-import-token")
	created, key, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:a", "sk-tenant-a")

	get := func(path string) *httptest.ResponseRecorder {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, path, nil))
		return resp
	}

	accountsResp := get("/t/" + key + "/_subrouter/accounts")
	if accountsResp.Code != http.StatusOK {
		t.Fatalf("tenant accounts status = %d", accountsResp.Code)
	}
	var listed []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(accountsResp.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != "apikey:a" {
		t.Fatalf("tenant accounts = %+v", listed)
	}

	whoami := get("/t/" + key + "/_subrouter/whoami")
	if whoami.Code != http.StatusOK || !strings.Contains(whoami.Body.String(), created.ID) {
		t.Fatalf("whoami = %d %s", whoami.Code, whoami.Body.String())
	}

	for _, path := range []string{"/_subrouter/sessions", "/_subrouter/usage-status"} {
		if resp := get("/t/" + key + path); resp.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, resp.Code)
		}
	}
	// Endpoints outside the tenant-visible allowlist stay hidden.
	for _, path := range []string{"/_subrouter/transcripts", "/_subrouter/dashboard", "/_subrouter/drain-status"} {
		if resp := get("/t/" + key + path); resp.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, resp.Code)
		}
	}
}

func TestTenantSessionsRequireManageAccountsCapability(t *testing.T) {
	registry, handler, _ := newMultiTenantFixture(t)
	const tenantID = "privacy-test"
	const useKey = "srt_11111111111111111111111111111111"
	const manageKey = "srt_22222222222222222222222222222222"
	if _, err := registry.EnsureExternal(tenantID, "privacy", useKey, []tenant.Capability{tenant.CapabilityUse}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.EnsureExternal(tenantID, "privacy", manageKey, []tenant.Capability{tenant.CapabilityManageAccounts}); err != nil {
		t.Fatal(err)
	}
	// Two sessions in the tenant's own store, written before the tenant's
	// handler (and its store) is first built.
	seeded, err := session.NewStore(filepath.Join(registry.Dir(tenantID), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sess-1", "sess-2"} {
		if _, err := seeded.Put("claude", id, "acct-"+id, id+"@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		key  string
		want int
	}{{useKey, http.StatusForbidden}, {manageKey, http.StatusOK}} {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/t/"+test.key+"/_subrouter/sessions", nil))
		if resp.Code != test.want {
			t.Fatalf("sessions with scoped key status = %d, want %d", resp.Code, test.want)
		}
	}
	// A use key may look up one session by ID (a client status line asking
	// which account serves it), but never list sessions or delete one.
	for _, test := range []struct {
		method, query string
		want          int
	}{
		{http.MethodGet, "?agent_type=claude&session_id=sess-1", http.StatusOK},
		{http.MethodGet, "?agent_type=claude", http.StatusForbidden},
		{http.MethodDelete, "?agent_type=claude&session_id=sess-1", http.StatusForbidden},
	} {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(test.method, "/t/"+useKey+"/_subrouter/sessions"+test.query, nil))
		if resp.Code != test.want {
			t.Fatalf("use key %s %s status = %d, want %d", test.method, test.query, resp.Code, test.want)
		}
		// The use-key grant (#429, tenantRoutes) trusts
		// handleSessions to filter by session_id; without that filter the
		// lookup answers 200 with every session of the tenant (account IDs,
		// session IDs, user emails), which the status check above misses.
		if test.method == http.MethodGet && resp.Code == http.StatusOK {
			var views []struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal(resp.Body.Bytes(), &views); err != nil {
				t.Fatalf("use key lookup body: %v\n%s", err, resp.Body.String())
			}
			if len(views) != 1 || views[0].SessionID != "sess-1" {
				t.Fatalf("use key lookup for sess-1 answered %s", resp.Body.String())
			}
		}
	}
}

func TestMultiTenantAccountImportUsesTenantKeyAndStaysInTenantPool(t *testing.T) {
	registry, handler, _ := newMultiTenantFixture(t)
	created, key, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	payload := `{
		"provider":"codex",
		"codex":{
			"email":"apikey:tenant-import",
			"provider":"codex",
			"auth":{"auth_mode":"apikey","OPENAI_API_KEY":"sk-tenant-import"}
		}
	}`
	request := httptest.NewRequest(http.MethodPost, "/t/"+key+"/_subrouter/account-import", strings.NewReader(payload))
	request.RemoteAddr = "100.64.0.20:4321"
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("tenant import status = %d, body = %s", response.Code, response.Body.String())
	}
	stored, err := (accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}).ListStored()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].Email != "apikey:tenant-import" {
		t.Fatalf("tenant stored accounts = %+v", stored)
	}
	proxied := doProxyRequest(t, handler, "/t/"+key+"/v1/responses", "tenant-import-session")
	if proxied.Code != http.StatusOK || proxied.Body.String() != "Bearer sk-tenant-import" {
		t.Fatalf("tenant imported account was not hot-loaded: %d %q", proxied.Code, proxied.Body.String())
	}

	global := httptest.NewRequest(http.MethodPost, "/_subrouter/account-import", strings.NewReader(payload))
	global.RemoteAddr = "100.64.0.20:4321"
	global.Header.Set("Content-Type", "application/json")
	globalResponse := httptest.NewRecorder()
	handler.ServeHTTP(globalResponse, global)
	if globalResponse.Code != http.StatusUnauthorized {
		t.Fatalf("unscoped import status = %d, want 401", globalResponse.Code)
	}
}

func TestMultiTenantOAuthAccountImportRotatesUntrustedCredential(t *testing.T) {
	idToken := proxyTestCodexJWT("owner@example.com", "id-token", time.Now().Add(time.Hour))
	transport := proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			return usageOKResponse(), nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
				`{"access_token":%q,"refresh_token":"server-refresh","id_token":%q}`,
				proxyTestCodexJWT("owner@example.com", "access-token", time.Now().Add(time.Hour)), idToken,
			))),
		}, nil
	})
	registry, handler, _ := newMultiTenantFixtureWithTransport(t, "", transport)
	created, key, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{
		"provider":"codex",
		"codex":{
			"email":"owner@example.com",
			"provider":"codex",
			"oauthCredentialOrigin":"interactive-import",
			"auth":{"auth_mode":"chatgpt","tokens":{
				"access_token":%q,"refresh_token":"caller-refresh","id_token":%q,"account_id":"workspace:owner@example.com"
			}}
		}
	}`, proxyTestCodexJWT("owner@example.com", "caller-access", time.Now().Add(time.Hour)), idToken)
	request := httptest.NewRequest(http.MethodPost, "/t/"+key+"/_subrouter/account-import", strings.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("tenant OAuth import status = %d, body = %s", response.Code, response.Body.String())
	}
	stored, err := (accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}).ListStored()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].OAuthCredentialOrigin != accounts.CodexOAuthOriginServerAttested ||
		stored[0].Auth.Tokens == nil || stored[0].Auth.Tokens.RefreshToken != "server-refresh" {
		t.Fatalf("tenant import stored caller-declared provenance: %#v", stored)
	}
}

func TestMultiTenantAdminCRUDRequiresAdminToken(t *testing.T) {
	registry, _, _ := newMultiTenantFixture(t)
	base := Server{AdminToken: "secret", MaxBodyBytes: 1024}
	multi := &MultiTenant{Base: base, Registry: registry}
	handler := multi.Handler(base.Handler())

	unauth := httptest.NewRequest(http.MethodPost, "/_subrouter/tenants", strings.NewReader(`{"name":"acme"}`))
	unauthResp := httptest.NewRecorder()
	handler.ServeHTTP(unauthResp, unauth)
	if unauthResp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create status = %d", unauthResp.Code)
	}

	create := httptest.NewRequest(http.MethodPost, "/_subrouter/tenants", strings.NewReader(`{"name":"acme"}`))
	create.Header.Set("Authorization", "Bearer secret")
	createResp := httptest.NewRecorder()
	handler.ServeHTTP(createResp, create)
	if createResp.Code != http.StatusOK {
		t.Fatalf("create status = %d, body = %s", createResp.Code, createResp.Body.String())
	}
	var created struct {
		Tenant struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"tenant"`
		Key string `json:"key"`
	}
	if err := json.Unmarshal(createResp.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Tenant.Name != "acme" || !tenant.ValidKeyFormat(created.Key) {
		t.Fatalf("create payload = %+v", created)
	}

	list := httptest.NewRequest(http.MethodGet, "/_subrouter/tenants", nil)
	list.Header.Set("Authorization", "Bearer secret")
	listResp := httptest.NewRecorder()
	handler.ServeHTTP(listResp, list)
	if listResp.Code != http.StatusOK {
		t.Fatalf("list status = %d", listResp.Code)
	}
	if body := listResp.Body.String(); !strings.Contains(body, created.Tenant.ID) || strings.Contains(body, created.Key) {
		t.Fatalf("list body leaks key or misses tenant: %s", body)
	}
}

func TestMultiTenantStripsKeyBeforeUpstream(t *testing.T) {
	var lastXAPIKey, lastAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastXAPIKey = r.Header.Get("X-Api-Key")
		lastAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:a", "sk-tenant-a")
	base := Server{Upstream: upstreamURL, MaxBodyBytes: 1024}
	multi := &MultiTenant{Base: base, Registry: registry}
	handler := multi.Handler(base.Handler())

	// Key in X-Api-Key: Codex-routed forwarding leaves X-Api-Key alone, so the
	// wrapper must have scrubbed it before dispatch.
	resp := doProxyRequest(t, handler, "/v1/responses", "s1", func(r *http.Request) {
		r.Header.Set("X-Api-Key", key)
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d", resp.Code)
	}
	if lastXAPIKey != "" {
		t.Fatalf("tenant key leaked upstream in X-Api-Key: %q", lastXAPIKey)
	}
	// Key in the path plus a stray copy in X-Api-Key is scrubbed too.
	resp = doProxyRequest(t, handler, "/t/"+key+"/v1/responses", "s2", func(r *http.Request) {
		r.Header.Set("X-Api-Key", key)
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d", resp.Code)
	}
	if lastXAPIKey != "" || strings.Contains(lastAuth, key) {
		t.Fatalf("tenant key leaked upstream: x-api-key=%q auth=%q", lastXAPIKey, lastAuth)
	}
}

func TestStackLoginCreatesStableTenantAndAcceptsDirectAccountUpload(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	// A hosted server always has operator tokens. Tenant account reads must
	// still authorize with the tenant path key rather than falling through to
	// the unrelated server-admin gate.
	base := Server{
		MaxBodyBytes:       1024,
		AdminToken:         "operator-secret",
		AccountImportToken: "import-secret",
	}
	multi := &MultiTenant{
		Base: base, Registry: registry, PublicURL: "https://sr.example",
		StackTenantKeySecret:   []byte("0123456789abcdef0123456789abcdef"),
		StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
		StackVerifier: fakeStackVerifier{claims: stackauth.Claims{
			ProjectID: "project", SelectedTeamID: "team-123",
			Email: "user@example.com",
		}},
	}
	handler := multi.Handler(base.Handler())
	exchange := func() map[string]any {
		t.Helper()
		req := httptest.NewRequest(
			http.MethodPost,
			"/_subrouter/auth/stack",
			strings.NewReader(`{"teamId":"team-123","teamName":"Acme"}`),
		)
		req.Header.Set("Authorization", "Bearer stack-access")
		req.Header.Set("X-Subrouter-Stack-Control-Token", testStackTenantDeleteToken)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("exchange status = %d: %s", response.Code, response.Body.String())
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("cache-control = %q", got)
		}
		var body map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	first := exchange()
	second := exchange()
	if first["tenantKey"] != second["tenantKey"] {
		t.Fatalf("tenant key changed: %v != %v", first["tenantKey"], second["tenantKey"])
	}
	key, _ := first["tenantKey"].(string)
	if !tenant.ValidKeyFormat(key) {
		t.Fatalf("bad tenant key %q", key)
	}
	if first["proxyUrl"] != "https://sr.example/t/"+key {
		t.Fatalf("proxy URL = %v", first["proxyUrl"])
	}
	if got := first["capabilities"]; !reflect.DeepEqual(
		got,
		[]any{"manage_accounts", "use"},
	) {
		t.Fatalf("capabilities = %#v", got)
	}

	upload := httptest.NewRequest(
		http.MethodPost,
		"/t/"+key+"/_subrouter/accounts",
		strings.NewReader(`{"provider":"openai-apikey","label":"work","apiKey":"sk-test"}`),
	)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, upload)
	if response.Code != http.StatusOK {
		t.Fatalf("upload status = %d: %s", response.Code, response.Body.String())
	}
	list := httptest.NewRecorder()
	handler.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/t/"+key+"/_subrouter/accounts", nil))
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "openai-apikey:work") {
		t.Fatalf("accounts = %d: %s", list.Code, list.Body.String())
	}
	remove := httptest.NewRecorder()
	handler.ServeHTTP(
		remove,
		httptest.NewRequest(
			http.MethodDelete,
			"/t/"+key+"/_subrouter/accounts/apikey:openai-apikey:work",
			nil,
		),
	)
	if remove.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", remove.Code, remove.Body.String())
	}
	missing := httptest.NewRecorder()
	handler.ServeHTTP(
		missing,
		httptest.NewRequest(
			http.MethodDelete,
			"/t/"+key+"/_subrouter/accounts/missing",
			nil,
		),
	)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing delete = %d: %s", missing.Code, missing.Body.String())
	}
}

const testStackKeySecret = "0123456789abcdef0123456789abcdef"

// Sign-in and deletion let the same people in: the service with the control token, for somebody who is in the team.
func TestWhoMaySignInOrDeleteATeam(t *testing.T) {
	member := fakeStackVerifier{claims: stackauth.Claims{Subject: "ann", ProjectID: "project", SelectedTeamID: "team"}}
	elsewhere := fakeStackVerifier{claims: stackauth.Claims{Subject: "ann", ProjectID: "project", SelectedTeamID: "other"}}
	for _, row := range []struct {
		name            string
		person          fakeStackVerifier
		teams           fakeStackTeams
		body            string
		control         string
		bearer          string
		signIn, deletes int
	}{
		{name: "a member", person: member, signIn: http.StatusOK, deletes: http.StatusOK},
		{name: "without the service", person: member, control: "somebody", signIn: http.StatusUnauthorized, deletes: http.StatusUnauthorized},
		{name: "without a person", person: member, bearer: "Bearer ", signIn: http.StatusUnauthorized, deletes: http.StatusUnauthorized},
		{name: "a token that Stack does not know", person: fakeStackVerifier{err: errors.New("bad token")}, signIn: http.StatusUnauthorized, deletes: http.StatusUnauthorized},
		{name: "of another team", person: elsewhere, teams: fakeStackTeams{teams: []stackauth.Team{{ID: "other"}}}, signIn: http.StatusForbidden, deletes: http.StatusForbidden},
		{name: "of both teams", person: elsewhere, teams: fakeStackTeams{teams: []stackauth.Team{{ID: "other"}, {ID: "team"}}}, signIn: http.StatusOK, deletes: http.StatusOK},
		{name: "Stack does not answer", person: elsewhere, teams: fakeStackTeams{err: errors.New("no answer")}, signIn: http.StatusServiceUnavailable, deletes: http.StatusServiceUnavailable},
		{name: "a team's id that is a path", person: member, body: `{"teamId":"../other"}`, signIn: http.StatusBadRequest, deletes: http.StatusBadRequest},
		{name: "a name with a line break", person: member, body: `{"teamId":"team","teamName":"Acme\nroot"}`, signIn: http.StatusBadRequest, deletes: http.StatusOK},
		{name: "a name without an end", person: member, body: `{"teamId":"team","teamName":"` + strings.Repeat("x", 321) + `"}`, signIn: http.StatusBadRequest, deletes: http.StatusOK},
	} {
		t.Run(row.name, func(t *testing.T) {
			ask := func(method, path, header string, team bool) (int, bool) {
				registry := tenant.NewRegistry(t.TempDir())
				if team {
					if _, err := registry.EnsureExternal("team", "Acme", "srt_"+testStackKeySecret, []tenant.Capability{tenant.CapabilityUse}); err != nil {
						t.Fatal(err)
					}
				}
				base := Server{MaxBodyBytes: 1024}
				request := httptest.NewRequest(method, path, strings.NewReader(cmp.Or(row.body, `{"teamId":"team"}`)))
				request.Header.Set("Authorization", cmp.Or(row.bearer, "Bearer stack-access"))
				request.Header.Set(header, cmp.Or(row.control, testStackTenantDeleteToken))
				answer := httptest.NewRecorder()
				(&MultiTenant{
					Base: base, Registry: registry, PublicURL: "https://sr.example.com", StackVerifier: row.person, StackTeams: row.teams,
					StackTenantKeySecret: []byte(testStackKeySecret), StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
				}).Handler(base.Handler()).ServeHTTP(answer, request)
				_, there, err := registry.Find("team")
				if err != nil {
					t.Fatal(err)
				}
				return answer.Code, there
			}
			if code, there := ask(http.MethodPost, "/_subrouter/auth/stack", "X-Subrouter-Stack-Control-Token", false); code != row.signIn || there != (code == http.StatusOK) {
				t.Errorf("a sign-in is answered with %d, want %d; the team is there: %v", code, row.signIn, there)
			}
			if code, there := ask(http.MethodDelete, "/_subrouter/auth/stack/tenant", "X-Subrouter-Tenant-Delete-Token", true); code != row.deletes || there != (code != http.StatusOK) {
				t.Errorf("a deletion is answered with %d, want %d; the team is there: %v", code, row.deletes, there)
			}
		})
	}
}

// Until August 2026 upstream gave a team a key that named no rights. A server from then may still have such keys on its list.
func TestAStackKeyThatNamesNoRightsOpensNothing(t *testing.T) {
	key, err := tenant.DeriveKey([]byte(testStackKeySecret), "project", "team")
	if err != nil {
		t.Fatal(err)
	}
	registry := tenant.NewRegistry(t.TempDir())
	if _, err := registry.EnsureExternal("team", "Acme", key, []tenant.Capability{tenant.CapabilityUse}); err != nil {
		t.Fatal(err)
	}
	base := Server{MaxBodyBytes: 1024}
	handler := (&MultiTenant{Base: base, Registry: registry, StackProjectID: "project", StackTenantKeySecret: []byte(testStackKeySecret)}).Handler(base.Handler())
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/t/"+key+"/_subrouter/whoami", nil))
	if answer.Code != http.StatusUnauthorized {
		t.Errorf("the key opens the server: %d %s", answer.Code, answer.Body.String())
	}
}

// Whatever is in the way, a tenant that is to be deleted goes as soon as it is out of the way, also after a new start.
func TestATenantGoesOnceNothingIsInTheWay(t *testing.T) {
	inTheWay := func(t *testing.T, path string) (clear func()) {
		aside := path + ".aside"
		there := os.Rename(path, aside) == nil
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("in the way"), 0o600)); err != nil {
			t.Fatal(err)
		}
		return func() {
			err := os.Remove(path)
			if there {
				err = errors.Join(err, os.Rename(aside, path))
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, row := range []struct {
		name    string
		way     string // in the state folder
		restart bool
	}{
		{name: "the list of tenants", way: "tenants.json"},
		{name: "the mark of the deletion", way: "retiring-tenants"},
		{name: "the lock", way: "tenant-use-locks"},
		{name: "the transcripts", way: "transcripts/tenants"},
		{name: "the list of tenants at the start", way: "tenants.json", restart: true},
		{name: "the transcripts at the start", way: "transcripts/tenants", restart: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			state := t.TempDir()
			registry := tenant.NewRegistry(state)
			if _, err := registry.EnsureExternal("ann", "Ann", "srt_"+testStackKeySecret, []tenant.Capability{tenant.CapabilityUse}); err != nil {
				t.Fatal(err)
			}
			writeTenantAPIKeyAccount(t, registry, "ann", "apikey:openai-apikey:work", "sk-test")
			if row.restart {
				if _, err := registry.RetireExternal("ann"); err != nil {
					t.Fatal(err)
				}
			}
			clear := inTheWay(t, filepath.Join(state, row.way))
			failed := make(chan struct{}, 1)
			base := Server{MaxBodyBytes: 1024, Transcripts: transcript.NewRecorder(filepath.Join(state, "transcripts")),
				Logger: slog.New(slog.NewTextHandler(signalLogWriter{match: "a tenant is not deleted yet", seen: failed}, nil))}
			multi := &MultiTenant{
				Base: base, Registry: registry, StackVerifier: fakeStackVerifier{claims: stackauth.Claims{Subject: "ann", ProjectID: "project"}},
				StackTenantKeySecret: []byte(testStackKeySecret), StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
			}
			deletionsEnd(t, multi)
			handler := multi.Handler(base.Handler())
			if !row.restart {
				request := httptest.NewRequest(http.MethodDelete, "/_subrouter/auth/stack/tenant", strings.NewReader(`{"teamId":"ann"}`))
				request.Header.Set("Authorization", "Bearer stack-access")
				request.Header.Set("X-Subrouter-Tenant-Delete-Token", testStackTenantDeleteToken)
				answer := httptest.NewRecorder()
				handler.ServeHTTP(answer, request)
				if answer.Code != http.StatusInternalServerError {
					t.Fatalf("the deletion is answered with %d %s, want a 500", answer.Code, answer.Body.String())
				}
			}
			select {
			case <-failed:
			case <-time.After(5 * time.Second):
				t.Fatal("nobody tries it again")
			}
			if _, err := os.Stat(registry.Dir("ann")); (err == nil) == strings.HasPrefix(row.way, "transcripts") {
				t.Fatalf("the logins go before the transcripts, and not before the keys: %v", err)
			}
			clear()
			for until := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				_, there, err := registry.Find("ann")
				if _, gone := os.Stat(registry.Dir("ann")); errors.Is(gone, os.ErrNotExist) && err == nil && !there {
					return
				}
				if time.Now().After(until) {
					t.Fatalf("the tenant is still there: on the list %v, %v", there, err)
				}
			}
		})
	}
}

// deletionsEnd has the test wait at its end for each deletion that m goes on with after its answer: it writes the list of teams last,
// into a folder that goes with the test.
func deletionsEnd(t *testing.T, m *MultiTenant) {
	t.Cleanup(func() {
		eventually(t, "every deletion is over", func() bool {
			m.deletionMu.Lock()
			defer m.deletionMu.Unlock()
			return len(m.deletions) == 0
		})
	})
}

// teamsToDelete is a server with two teams, ann and bob, that each have a login and a key, and the request that deletes one.
func teamsToDelete(t *testing.T, base Server, forget func(context.Context, string) error) (registry *tenant.Registry, handler http.Handler, whoami func(team string) int, remove func(team string) *httptest.ResponseRecorder) {
	t.Helper()
	registry = tenant.NewRegistry(t.TempDir())
	keys, teams := map[string]string{}, []stackauth.Team{}
	for _, team := range []string{"ann", "bob"} {
		keys[team] = "srt_" + strings.Repeat(team[:1], 32)
		if _, err := registry.EnsureExternal(team, team, keys[team], []tenant.Capability{tenant.CapabilityUse, tenant.CapabilityManageAccounts}); err != nil {
			t.Fatal(err)
		}
		writeTenantAPIKeyAccount(t, registry, team, "apikey:openai-apikey:work", "sk-test")
		teams = append(teams, stackauth.Team{ID: team})
	}
	base.MaxBodyBytes = 1024
	multi := &MultiTenant{
		Base: base, Registry: registry, ForgetTranscripts: forget,
		StackVerifier: fakeStackVerifier{claims: stackauth.Claims{Subject: "cid", ProjectID: "project"}}, StackTeams: fakeStackTeams{teams: teams},
		StackTenantKeySecret: []byte(testStackKeySecret), StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
	}
	handler = multi.Handler(base.Handler())
	deletionsEnd(t, multi)
	ask := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer stack-access")
		request.Header.Set("X-Subrouter-Tenant-Delete-Token", testStackTenantDeleteToken)
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, request)
		return answer
	}
	return registry, handler, func(team string) int {
			return ask(http.MethodGet, "/t/"+keys[team]+"/_subrouter/whoami", "").Code
		}, func(team string) *httptest.ResponseRecorder {
			return ask(http.MethodDelete, "/_subrouter/auth/stack/tenant", `{"teamId":"`+team+`"}`)
		}
}

// eventually waits for what another goroutine does.
func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for until := time.Now().Add(10 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("after ten seconds it is still not so that %s", what)
		}
	}
}

// Until 2026-12-29 one team was deleted at a time, keys and all, and a cloud can take half an hour over the copies of one.
func TestADeletedTeamsKeyEndsWhileAnotherDeletionWaits(t *testing.T) {
	waiting, cloud := make(chan struct{}, 2), make(chan struct{})
	registry, _, whoami, remove := teamsToDelete(t, Server{Transcripts: transcript.NewRecorder(t.TempDir())}, func(context.Context, string) error {
		waiting <- struct{}{}
		<-cloud
		return nil
	})
	var deletions sync.WaitGroup
	defer deletions.Wait()
	defer close(cloud)
	deletions.Go(func() { remove("ann") })
	<-waiting
	if code := whoami("bob"); code != http.StatusOK {
		t.Fatalf("before the deletion bob's key is answered with %d", code)
	}
	deletions.Go(func() { remove("bob") })
	eventually(t, "bob's key opens nothing", func() bool { return whoami("bob") == http.StatusUnauthorized })
	eventually(t, "bob's logins are gone", func() bool { _, err := os.Stat(registry.Dir("bob")); return errors.Is(err, os.ErrNotExist) })
	if _, there, err := registry.Find("ann"); !there || err != nil {
		t.Errorf("ann's deletion did not wait for the cloud: %v", err)
	}
}

// Until 2026-12-29 the copies in the clouds went first. A cloud that was gone, or a credential that may not list there, kept the
// logins of a deleted team on the disk for good.
func TestATeamsLoginsGoThoughTheCloudRefuses(t *testing.T) {
	var allowed atomic.Bool
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !allowed.Load() {
			http.Error(w, "AuthorizationPermissionMismatch", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "<EnumerationResults></EnumerationResults>")
	}))
	t.Cleanup(cloud.Close) // after the deletions, which go on asking it
	container, err := transcript.NewAzureBlobClient(transcript.AzureBlobClientConfig{Destination: cloud.URL + "/box", SASToken: "sp=racw&sig=secret"})
	if err != nil {
		t.Fatal(err)
	}
	folder, named := t.TempDir(), make(chan struct{}, 1)
	registry, _, whoami, remove := teamsToDelete(t, Server{
		Transcripts: transcript.NewRecorder(folder),
		Logger:      slog.New(slog.NewTextHandler(signalLogWriter{match: cloud.URL + "/box", seen: named}, nil)),
	}, transcript.NewCopier(transcript.CopierConfig{Dir: folder, Clouds: []transcript.Cloud{container}}).Forget)
	if answer := remove("ann"); answer.Code != http.StatusAccepted {
		t.Errorf("the deletion is answered with %d %s, want a 202, for what the cloud still has", answer.Code, answer.Body.String())
	}
	if _, err := os.Stat(registry.Dir("ann")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the logins are still there: %v", err)
	}
	if code := whoami("ann"); code != http.StatusUnauthorized {
		t.Errorf("the key is answered with %d", code)
	}
	select {
	case <-named:
	case <-time.After(10 * time.Second):
		t.Error("the log does not name the cloud that refuses")
	}
	allowed.Store(true)
	eventually(t, "the team is gone once the cloud allows it", func() bool { return remove("ann").Code == http.StatusOK })
}

// Found on 2026-12-29: what goes on without its request was not waited for when a team was deleted, and made the team's folder anew
// once the provider had answered. A login whose renewal was refused lay there for good, or the names and limits of the accounts.
func TestNothingOfADeletedTeamComesBack(t *testing.T) {
	const ann = "/t/srt_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, row := range []struct {
		name, path string
		lasts      time.Duration // the login
		stale      time.Duration // after which a turn has the limits read again, beside itself
		stays      bool          // the caller, until it has its answer
	}{
		{name: "a turn has the limits read", path: ann + "/v1/responses", lasts: time.Hour, stale: time.Nanosecond},
		{name: "an agent leaves during a renewal", path: ann + "/v1/responses", lasts: -time.Hour, stale: time.Hour},
		{name: "somebody of the team leaves during a reload", path: ann + "/_subrouter/reload-accounts", lasts: time.Hour, stale: time.Hour},
		{name: "the operator reloads every team", path: "/_subrouter/reload-accounts", lasts: time.Hour, stale: time.Hour, stays: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				asked, answer := false, make(chan struct{})
				registry, handler, whoami, remove := teamsToDelete(t, Server{UsageScoreTTL: row.stale, AdminToken: "operator", Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					status, body := http.StatusOK, `{}`
					switch r.URL.Path {
					case "/backend-api/wham/usage":
						status, body = http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`
					case "/oauth/token":
						status, body = http.StatusUnauthorized, `{"error":{"code":"refresh_token_reused","message":"already used"}}`
					}
					if status != http.StatusOK {
						asked = true
						<-answer
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}, nil)
				login := proxyStoredOAuthAccount("ann@example.com", "ann", time.Now().Add(row.lasts))
				if err := (accounts.CodexStore{Dir: filepath.Join(registry.Dir("ann"), "codex", "accounts")}).SaveStored(login); err != nil {
					t.Fatal(err)
				}
				if whoami("ann") != http.StatusOK || whoami("bob") != http.StatusOK {
					t.Error("the teams' keys open nothing")
				}
				time.Sleep(time.Second) // the limits are stale
				caller, leaves := context.WithCancel(t.Context())
				defer leaves()
				go doProxyRequest(t, handler, row.path, "chat", func(r *http.Request) {
					*r = *r.WithContext(caller)
					if row.path[0:3] != "/t/" {
						r.Header.Set(adminTokenHeader, "operator")
					}
				})
				synctest.Wait()
				if !asked {
					t.Error("the provider is not asked for anything that it takes long over")
				}
				if !row.stays {
					leaves()
					synctest.Wait()
				}
				remove("ann")
				remove("bob")
				close(answer)
				time.Sleep(3 * time.Minute) // longer than the front of a test lives
				synctest.Wait()
				if left, err := registry.PendingDeletionIDs(); err != nil || len(left) > 0 {
					t.Errorf("not deleted: %v %v", left, err)
				}
				_ = filepath.WalkDir(registry.TenantsDir(), func(path string, entry os.DirEntry, err error) error {
					if err == nil && !entry.IsDir() {
						t.Errorf("the teams are deleted, and %s is there", strings.TrimPrefix(path, registry.TenantsDir()))
					}
					return nil
				})
			})
		})
	}
}

func TestStackUseCredentialCannotManageTenantAccounts(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	base := Server{MaxBodyBytes: 1024}
	handler := (&MultiTenant{
		Base: base, Registry: registry, PublicURL: "https://sr.example",
		StackTenantKeySecret:   []byte("0123456789abcdef0123456789abcdef"),
		StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
		StackVerifier: fakeStackVerifier{claims: stackauth.Claims{
			ProjectID: "project", SelectedTeamID: "team-123",
		}},
	}).Handler(base.Handler())
	exchange := httptest.NewRequest(
		http.MethodPost,
		"/_subrouter/auth/stack",
		strings.NewReader(`{"teamId":"team-123","teamName":"Acme","capabilities":["use"]}`),
	)
	exchange.Header.Set("Authorization", "Bearer stack-access")
	exchange.Header.Set("X-Subrouter-Stack-Control-Token", testStackTenantDeleteToken)
	exchangeResponse := httptest.NewRecorder()
	handler.ServeHTTP(exchangeResponse, exchange)
	if exchangeResponse.Code != http.StatusOK {
		t.Fatalf("exchange status = %d: %s", exchangeResponse.Code, exchangeResponse.Body.String())
	}
	var body struct {
		TenantKey string `json:"tenantKey"`
	}
	if err := json.Unmarshal(exchangeResponse.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	upload := httptest.NewRequest(
		http.MethodPost,
		"/t/"+body.TenantKey+"/_subrouter/accounts",
		strings.NewReader(`{"provider":"openai-apikey","label":"work","apiKey":"sk-test"}`),
	)
	uploadResponse := httptest.NewRecorder()
	handler.ServeHTTP(uploadResponse, upload)
	if uploadResponse.Code != http.StatusForbidden {
		t.Fatalf("upload status = %d, want 403: %s", uploadResponse.Code, uploadResponse.Body.String())
	}
	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(
		listResponse,
		httptest.NewRequest(
			http.MethodGet,
			"/t/"+body.TenantKey+"/_subrouter/accounts",
			nil,
		),
	)
	if listResponse.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200: %s", listResponse.Code, listResponse.Body.String())
	}
}

func TestStackTenantDeletionRemovesTenantTranscripts(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	key, err := tenant.DeriveKey(
		[]byte("0123456789abcdef0123456789abcdef"),
		"project",
		"user-1",
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.EnsureExternal("user-1", "User One", key, []tenant.Capability{tenant.CapabilityUse, tenant.CapabilityManageAccounts}); err != nil {
		t.Fatal(err)
	}
	transcriptRoot := t.TempDir()
	tenantTranscriptDir := filepath.Join(transcriptRoot, "tenants", "user-1")
	if err := os.MkdirAll(tenantTranscriptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tenantTranscriptDir, "session.jsonl"), []byte("secret transcript"), 0o600); err != nil {
		t.Fatal(err)
	}

	base := Server{MaxBodyBytes: 1024, Transcripts: transcript.NewRecorder(transcriptRoot)}
	var forgotten []string
	handler := (&MultiTenant{
		Base: base, Registry: registry,
		ForgetTranscripts: func(_ context.Context, folder string) error { forgotten = append(forgotten, folder); return nil },
		StackVerifier: fakeStackVerifier{claims: stackauth.Claims{
			Subject: "user-1", ProjectID: "project", SelectedTeamID: "team-123",
		}},
		StackTenantKeySecret:   []byte("0123456789abcdef0123456789abcdef"),
		StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
	}).Handler(base.Handler())
	req := httptest.NewRequest(
		http.MethodDelete,
		"/_subrouter/auth/stack/tenant",
		strings.NewReader(`{"teamId":"user-1"}`),
	)
	req.Header.Set("Authorization", "Bearer stack-access")
	req.Header.Set("X-Subrouter-Tenant-Delete-Token", testStackTenantDeleteToken)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(tenantTranscriptDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tenant transcripts remain after deletion: %v", err)
	}
	if !slices.Equal(forgotten, []string{"tenants/user-1"}) {
		t.Fatalf("the copies of %q were deleted, want those of the tenant's folder", forgotten)
	}
}

func TestStackTenantDeletionRevokesNewRequestsThenDrainsInFlightTraffic(t *testing.T) {
	t.Parallel()
	releaseUpstream := make(chan struct{})
	upstreamReleased := false
	backgroundFailure := make(chan struct{}, 1)
	defer func() {
		if !upstreamReleased {
			close(releaseUpstream)
		}
	}()
	upstreamStarted := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-upstreamStarted:
		default:
			close(upstreamStarted)
		}
		<-releaseUpstream
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := Server{
		Upstream:     upstreamURL,
		Sessions:     sessions,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1024,
		Logger: slog.New(slog.NewTextHandler(signalLogWriter{
			match: "a tenant is not deleted yet",
			seen:  backgroundFailure,
		}, nil)),
	}
	registry := tenant.NewRegistry(t.TempDir())
	key, err := tenant.DeriveKey(
		[]byte("0123456789abcdef0123456789abcdef"),
		"project",
		"user-1",
	)
	if err != nil {
		t.Fatal(err)
	}
	created, err := registry.EnsureExternal("user-1", "User One", key, []tenant.Capability{tenant.CapabilityUse, tenant.CapabilityManageAccounts})
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:openai-apikey:work", "sk-test")
	multi := &MultiTenant{
		Base: base, Registry: registry, PublicURL: "https://sr.example",
		StackTenantKeySecret:   []byte("0123456789abcdef0123456789abcdef"),
		StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
		StackVerifier: fakeStackVerifier{claims: stackauth.Claims{
			Subject: "user-1", ProjectID: "project", SelectedTeamID: "team-123",
		}},
	}
	deletionsEnd(t, multi)
	handler := multi.Handler(base.Handler())

	inFlightDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		inFlightDone <- doProxyRequest(t, handler, "/v1/responses", "held-session", func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+key)
		})
	}()
	select {
	case <-upstreamStarted:
	case <-time.After(time.Second):
		t.Fatal("tenant request did not reach upstream")
	}

	deleteTenant := func() *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(
			http.MethodDelete,
			"/_subrouter/auth/stack/tenant",
			strings.NewReader(`{"teamId":"user-1"}`),
		)
		req.Header.Set("Authorization", "Bearer stack-access")
		req.Header.Set("X-Subrouter-Tenant-Delete-Token", testStackTenantDeleteToken)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}

	firstDelete := deleteTenant()
	if firstDelete.Code != http.StatusAccepted {
		t.Fatalf("first deletion status = %d, body = %s", firstDelete.Code, firstDelete.Body.String())
	}
	var pending map[string]any
	if err := json.Unmarshal(firstDelete.Body.Bytes(), &pending); err != nil {
		t.Fatal(err)
	}
	if pending["deletionPending"] != true {
		t.Fatalf("pending deletion response = %#v", pending)
	}
	if _, _, ok, err := registry.ResolveCredential(key); err != nil || ok {
		t.Fatalf("retired key still resolves: ok=%v err=%v", ok, err)
	}
	rejected := doProxyRequest(t, handler, "/v1/responses", "new-session", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+key)
	})
	if rejected.Code != http.StatusUnauthorized {
		t.Fatalf("new request after retirement status = %d", rejected.Code)
	}
	registryBackup := registry.Path() + ".test-backup"
	if err := os.Rename(registry.Path(), registryBackup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry.Path(), 0o700); err != nil {
		t.Fatal(err)
	}

	close(releaseUpstream)
	upstreamReleased = true
	select {
	case response := <-inFlightDone:
		if response.Code != http.StatusOK {
			t.Fatalf("in-flight request status = %d, body = %s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight request did not drain")
	}
	select {
	case <-backgroundFailure:
	case <-time.After(time.Second):
		t.Fatal("background tenant deletion did not report the injected transient failure")
	}
	if err := os.Remove(registry.Path()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(registryBackup, registry.Path()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		_, err := os.Stat(registry.Dir("user-1"))
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("retired tenant was not deleted after in-flight requests drained")
		}
		time.Sleep(10 * time.Millisecond)
	}
	eventually(t, "the deletion is answered as done", func() bool { return deleteTenant().Code == http.StatusOK })
	if _, err := os.Stat(registry.Dir("user-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tenant state remains after deletion: %v", err)
	}
	if _, found, err := registry.Find("user-1"); err != nil || found {
		t.Fatalf("tenant registry entry remains: found=%v err=%v", found, err)
	}
	reactivate := httptest.NewRequest(
		http.MethodPost,
		"/_subrouter/auth/stack",
		strings.NewReader(`{"teamId":"user-1","teamName":"User One","capabilities":["use"]}`),
	)
	reactivate.Header.Set("Authorization", "Bearer stack-access")
	reactivate.Header.Set("X-Subrouter-Stack-Control-Token", testStackTenantDeleteToken)
	reactivateResponse := httptest.NewRecorder()
	handler.ServeHTTP(reactivateResponse, reactivate)
	if reactivateResponse.Code != http.StatusGone {
		t.Fatalf("retired tenant reactivation status = %d, body = %s", reactivateResponse.Code, reactivateResponse.Body.String())
	}
	if repeated := deleteTenant(); repeated.Code != http.StatusOK {
		t.Fatalf("idempotent deletion status = %d, body = %s", repeated.Code, repeated.Body.String())
	}
}

func TestTenantAccountUploadValidatesRepairTargetAndBodyShape(t *testing.T) {
	registry, handler, _ := newMultiTenantFixture(t)
	_, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	path := "/t/" + key + "/_subrouter/accounts"
	request := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(
			response,
			httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)),
		)
		return response
	}

	mismatch := request(`{
		"provider":"openai-apikey",
		"label":"work",
		"apiKey":"sk-test",
		"targetAccountID":"apikey:openai-apikey:other"
	}`)
	if mismatch.Code != http.StatusConflict {
		t.Fatalf("mismatched repair status = %d, body = %s", mismatch.Code, mismatch.Body.String())
	}
	list := httptest.NewRecorder()
	handler.ServeHTTP(list, httptest.NewRequest(http.MethodGet, path, nil))
	if list.Code != http.StatusOK || strings.TrimSpace(list.Body.String()) != "[]" {
		t.Fatalf("mismatched repair mutated accounts: %d %s", list.Code, list.Body.String())
	}

	for name, body := range map[string]string{
		"unknown field":  `{"provider":"openai-apikey","label":"work","apiKey":"sk-test","refreshToken":"secret"}`,
		"trailing value": `{"provider":"openai-apikey","label":"work","apiKey":"sk-test"}{}`,
	} {
		t.Run(name, func(t *testing.T) {
			response := request(body)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
			}
		})
	}

	matching := request(`{
		"provider":"openai-apikey",
		"label":"work",
		"apiKey":"sk-test",
		"targetAccountID":"apikey:openai-apikey:work"
	}`)
	if matching.Code != http.StatusOK {
		t.Fatalf("matching repair status = %d, body = %s", matching.Code, matching.Body.String())
	}
}

func TestTenantCodexAccountListSeparatesRoutingIDFromOAuthIdentity(t *testing.T) {
	idToken := proxyTestCodexJWT("owner@example.com", "id-token", time.Now().Add(time.Hour))
	var submittedRefresh string
	transport := proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			return usageOKResponse(), nil
		}
		var payload struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		submittedRefresh = payload.RefreshToken
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
				`{"access_token":%q,"refresh_token":"server-refresh","id_token":%q}`,
				proxyTestCodexJWT("owner@example.com", "access-token", time.Now().Add(time.Hour)), idToken,
			))),
		}, nil
	})
	registry, handler, _ := newMultiTenantFixtureWithTransport(t, "", transport)
	_, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(
		http.MethodPost,
		"/t/"+key+"/_subrouter/accounts",
		strings.NewReader(fmt.Sprintf(`{
			"provider":"codex",
			"accountId":"hosted#blue",
			"label":"Production Codex",
			"oauthCredentialOrigin":"interactive-import",
			"tokens":{
				"accessToken":"access",
				"refreshToken":"refresh",
				"idToken":%q,
				"accountID":"provider-account"
			}
		}`, idToken)),
	))
	if response.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body = %s", response.Code, response.Body.String())
	}

	sameLabel := httptest.NewRecorder()
	handler.ServeHTTP(sameLabel, httptest.NewRequest(http.MethodPost, "/t/"+key+"/_subrouter/accounts",
		strings.NewReader(`{"provider":"openai-apikey","accountId":"a-key","label":"Production Codex","apiKey":"sk-test"}`)))
	if sameLabel.Code != http.StatusOK {
		t.Fatalf("a key with the same label = %d, body = %s", sameLabel.Code, sameLabel.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(
		http.MethodGet,
		"/t/"+key+"/_subrouter/accounts",
		nil,
	))
	if response.Code != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", response.Code, response.Body.String())
	}
	type row struct {
		ID    string `json:"id"`
		Label string `json:"label"`
		Email string `json:"email"`
	}
	var listed []row
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(listed, func(a, b row) int { return strings.Compare(b.ID, a.ID) })
	if len(listed) != 2 || listed[0].ID != "hosted#blue" || listed[0].Label != "Production Codex" || listed[0].Email != "owner@example.com" ||
		listed[1].ID != "a-key" || listed[1].Label != "Production Codex" {
		t.Fatalf("listed accounts = %#v", listed)
	}
	if submittedRefresh != "refresh" {
		t.Fatalf("server attestation used refresh token %q, want submitted chain", submittedRefresh)
	}
	tenants, err := registry.List()
	if err != nil {
		t.Fatal(err)
	}
	tenantRecord := tenants[0]
	store := accounts.CodexStore{Dir: filepath.Join(registry.Dir(tenantRecord.ID), "codex", "accounts")}
	storedAccounts, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	storedAccounts = slices.DeleteFunc(storedAccounts, func(account accounts.StoredCodexAccount) bool { return account.IsAPIKey() })
	if len(storedAccounts) != 1 ||
		storedAccounts[0].OAuthCredentialOrigin != accounts.CodexOAuthOriginServerAttested ||
		storedAccounts[0].Auth.Tokens == nil || storedAccounts[0].Auth.Tokens.RefreshToken != "server-refresh" {
		t.Fatalf("stored credential was not server-attested: %#v", storedAccounts)
	}
}

func TestTenantCodexRepairPreservesOAuthIdentity(t *testing.T) {
	var refreshedIdentity = "owner@example.com"
	var refreshCalls atomic.Int32
	transport := proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			refreshCalls.Add(1)
		}
		idToken := proxyTestCodexJWT(refreshedIdentity, "id-token", time.Now().Add(time.Hour))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
				`{"access_token":%q,"refresh_token":"server-refresh","id_token":%q}`,
				proxyTestCodexJWT(refreshedIdentity, "access-token", time.Now().Add(time.Hour)), idToken,
			))),
		}, nil
	})
	registry, handler, _ := newMultiTenantFixtureWithTransport(t, "", transport)
	created, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	path := "/t/" + key + "/_subrouter/accounts"
	upload := func(identity, refreshToken, target string) *httptest.ResponseRecorder {
		t.Helper()
		idToken := proxyTestCodexJWT(identity, "submitted-id", time.Now().Add(time.Hour))
		body := fmt.Sprintf(`{
			"provider":"codex","accountId":"stable-routing-id","label":"Production Codex",
			"targetAccountID":%q,
			"tokens":{"accessToken":%q,"refreshToken":%q,"idToken":%q,"accountID":"workspace:owner@example.com"}
		}`,
			target,
			proxyTestCodexJWT(identity, "submitted-access", time.Now().Add(time.Hour)),
			refreshToken,
			idToken,
		)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return response
	}

	if response := upload("owner@example.com", "owner-refresh", ""); response.Code != http.StatusOK {
		t.Fatalf("initial upload status = %d, body = %s", response.Code, response.Body.String())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("initial refresh calls = %d, want 1", refreshCalls.Load())
	}
	if response := upload("owner@example.com", "duplicate-refresh", ""); response.Code != http.StatusConflict {
		t.Fatalf("duplicate add status = %d, want 409, body = %s", response.Code, response.Body.String())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("duplicate add consumed refresh token: calls = %d, want 1", refreshCalls.Load())
	}
	refreshedIdentity = "other@example.com"
	response := upload("other@example.com", "other-refresh", "stable-routing-id")
	if response.Code != http.StatusConflict {
		t.Fatalf("cross-identity repair status = %d, want 409, body = %s", response.Code, response.Body.String())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("cross-identity repair consumed refresh token: calls = %d, want 1", refreshCalls.Load())
	}
	store := accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}
	stored, found, err := store.FindStored("stable-routing-id")
	if err != nil || !found {
		t.Fatalf("find original account: found=%v err=%v", found, err)
	}
	identity, err := accounts.ExtractEmailFromJWT(stored.Auth.Tokens.IDToken)
	if err != nil || identity != "owner@example.com" {
		t.Fatalf("cross-identity repair changed stored identity: identity=%q err=%v", identity, err)
	}
}

// A name that is part of another account's name is not that account: "team" can be added beside "team-2", and a repair of
// ann@example.com does not touch joann@example.com (found 2026-12-28).
func TestATenantsAccountIsMeantByItsWholeName(t *testing.T) {
	jwt := func(email, name string) string { return proxyTestCodexJWT(email, name, time.Now().Add(time.Hour)) }
	for _, row := range []struct {
		there, login    string // the account that is there, and whose it is
		id, who, target string // what is sent
		want            int
	}{
		{there: "team-2", login: "bob@example.com", id: "team", who: "ann@example.com", want: http.StatusOK},
		{there: "team", login: "bob@example.com", id: "team", who: "ann@example.com", want: http.StatusConflict},
		{there: "joann@example.com", login: "joann@example.com", id: "ann@example.com", target: "ann@example.com", who: "joann@example.com", want: http.StatusConflict},
		{there: "joann@example.com", login: "joann@example.com", id: "JoAnn@example.com", target: "JoAnn@example.com", who: "joann@example.com", want: http.StatusOK},
	} {
		registry, handler, _ := newMultiTenantFixtureWithTransport(t, "", proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPost {
				return usageOKResponse(), nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(
				fmt.Sprintf(`{"access_token":%q,"refresh_token":"new","id_token":%q}`, jwt(row.who, "access"), jwt(row.who, "id"))))}, nil
		}))
		created, key, err := registry.Create("team")
		if err != nil {
			t.Fatal(err)
		}
		store := accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email: row.there, Provider: accounts.ProviderCodex, OAuthCredentialOrigin: accounts.CodexOAuthOriginServerAttested,
			Auth: accounts.CodexAuthFile{AuthMode: "chatgpt", Tokens: &accounts.CodexTokens{
				AccessToken: jwt(row.login, "old"), RefreshToken: "old", IDToken: jwt(row.login, "id"), AccountID: "workspace"}},
		}); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"provider": "codex", "accountId": row.id, "targetAccountID": row.target, "label": "Ann",
			"tokens": map[string]string{"accessToken": "a", "refreshToken": "r", "idToken": jwt(row.who, "id"), "accountID": "workspace"}})
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, httptest.NewRequest(http.MethodPost, "/t/"+key+"/_subrouter/accounts", bytes.NewReader(body)))
		stored, err := store.ListStored()
		if err != nil {
			t.Fatal(err)
		}
		changed := ""
		for _, account := range stored {
			if account.Auth.Tokens.RefreshToken == "new" {
				changed += account.LoginEmail()
			}
		}
		renewed := ""
		if row.want == http.StatusOK {
			renewed = row.who
		}
		if answer.Code != row.want || changed != renewed {
			t.Errorf("%s sent as %q for %q beside %s: %d %s, and the new login is of %q; want %d and %q",
				row.who, row.id, row.target, row.there, answer.Code, answer.Body.String(), changed, row.want, renewed)
		}
	}
}

// The server renews a Codex login as it takes it, so it knows whose it is. One that it can not tell, or that turns into
// somebody else's, is not stored.
func TestATenantsCodexLoginIsProvenBeforeItIsStored(t *testing.T) {
	jwt := func(email string) string { return proxyTestCodexJWT(email, "id", time.Now().Add(time.Hour)) }
	for name, row := range map[string]struct {
		sent, renewed string
		asked         int32
	}{
		"sent without an identity":         {sent: "id", renewed: jwt("ann@example.com")},
		"renewed without an identity":      {sent: jwt("ann@example.com"), renewed: "not-a-jwt", asked: 1},
		"renewed to an identity of others": {sent: jwt("ann@example.com"), renewed: jwt("bob@example.com"), asked: 1},
	} {
		var asked atomic.Int32
		registry, handler, _ := newMultiTenantFixtureWithTransport(t, "", proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			asked.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"access_token":%q,"refresh_token":"renewed","id_token":%q}`, row.renewed, row.renewed)))}, nil
		}))
		created, key, err := registry.Create("team")
		if err != nil {
			t.Fatal(err)
		}
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, httptest.NewRequest(http.MethodPost, "/t/"+key+"/_subrouter/accounts", strings.NewReader(fmt.Sprintf(
			`{"provider":"codex","accountId":"ours","label":"Ours","oauthCredentialOrigin":"interactive-import","tokens":{"accessToken":"a","refreshToken":"r","idToken":%q,"accountID":"workspace"}}`, row.sent))))
		stored, err := (accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}).ListStored()
		if answer.Code != http.StatusBadRequest || err != nil || len(stored) != 0 || asked.Load() != row.asked {
			t.Errorf("%s: %d %s, %d stored (%v), the provider asked %d times; want a 400, none, and %d", name, answer.Code, answer.Body.String(), len(stored), err, asked.Load(), row.asked)
		}
	}
}

// What a tenant calls an account is printed in terminals and stored in file names.
func TestTenantAccountTextRejectsControlsAndUsesUTF8ByteLimits(t *testing.T) {
	registry, handler, _ := newMultiTenantFixture(t)
	_, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id, label string
		want      int
	}{
		{"safe-account", "unsafe\x1b[31m", http.StatusBadRequest},
		{"unsafe\naccount", "Shared account", http.StatusBadRequest},
		{"safe-account", strings.Repeat("é", 161), http.StatusBadRequest},
		{"safe-account", strings.Repeat("é", 160), http.StatusOK},
	} {
		body, err := json.Marshal(map[string]string{"provider": "openai-apikey", "accountId": c.id, "label": c.label, "apiKey": "sk-test"})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/t/"+key+"/_subrouter/accounts", strings.NewReader(string(body))))
		if response.Code != c.want {
			t.Errorf("id %.20q, label %.20q (%d bytes) = %d %s, want %d", c.id, c.label, len(c.label), response.Code, response.Body, c.want)
		}
	}
}

func TestStackLoginAcceptsAnotherTeamAfterMembershipCheck(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	base := Server{MaxBodyBytes: 1024}
	handler := (&MultiTenant{
		Base: base, Registry: registry, PublicURL: "https://sr.example",
		StackVerifier: fakeStackVerifier{claims: stackauth.Claims{
			ProjectID: "project", SelectedTeamID: "selected-team",
		}},
		StackTeams: fakeStackTeams{teams: []stackauth.Team{{
			ID: "requested-team", DisplayName: "Requested Team",
		}}},
		StackTenantKeySecret:   []byte("0123456789abcdef0123456789abcdef"),
		StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
	}).Handler(base.Handler())
	req := httptest.NewRequest(
		http.MethodPost,
		"/_subrouter/auth/stack",
		strings.NewReader(`{"teamId":"requested-team","capabilities":["use"]}`),
	)
	req.Header.Set("Authorization", "Bearer access")
	req.Header.Set("X-Subrouter-Stack-Control-Token", testStackTenantDeleteToken)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["tenantName"] != "Requested Team" {
		t.Fatalf("tenant name = %v", body["tenantName"])
	}
	expectedKey, err := tenant.DeriveKey(
		[]byte("0123456789abcdef0123456789abcdef"),
		stackTenantKeyNamespace("project", []tenant.Capability{tenant.CapabilityUse}),
		"requested-team",
	)
	if err != nil {
		t.Fatal(err)
	}
	if body["tenantKey"] != expectedKey {
		t.Fatalf("tenant key = %v, want %s", body["tenantKey"], expectedKey)
	}
}

func TestTenantQwenDeleteKeepsAccountWhenCredentialCleanupFails(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	stored := accounts.StoredCodexAccount{
		Email:    "qwen-token:work",
		Provider: accounts.ProviderQwenToken,
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: "model-secret",
		},
	}
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	stored, _, err := store.FindStored(stored.Email)
	if err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(store, nil, nil)
	if err := os.MkdirAll(ref.qwenRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), agentqwen.ConsoleConfigDirIn(ref.qwenRoot(), stored.Email)); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	handleTenantAccountDelete(
		&Server{AccountRef: ref},
		response,
		httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts/"+stored.Email, nil),
	)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("response = %d: %s", response.Code, response.Body.String())
	}
	if _, ok, err := store.FindStored(stored.Email); err != nil || !ok {
		t.Fatalf("Qwen account changed before failed cleanup: ok=%v err=%v", ok, err)
	}
}

func TestAccountListDoesNotRefreshOrRewriteOAuthCredentials(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	stored := proxyStoredOAuthAccount(
		"broken@example.com",
		"broken",
		time.Now().Add(-time.Hour),
	)
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	account, ok := stored.Account(stored.SourcePath(store))
	if !ok {
		t.Fatal("stored account was not loadable")
	}
	var upstreamRequests atomic.Int32
	client := &http.Client{Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
		upstreamRequests.Add(1)
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
		}, nil
	})}
	accountRef := NewAccountRef(store, []accounts.Account{account}, client)
	accountRef.claudeStore = agentclaude.Store{Dir: filepath.Join(t.TempDir(), "claude")}
	server := Server{AccountRef: accountRef}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(
		response,
		loopbackAdminRequest(http.MethodGet, "/_subrouter/accounts", nil),
	)
	if response.Code != http.StatusOK {
		t.Fatalf("response = %d: %s", response.Code, response.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %#v", items)
	}
	if upstreamRequests.Load() != 0 {
		t.Fatalf("account list made %d provider request(s)", upstreamRequests.Load())
	}
	if _, ok := items[0]["health"]; ok {
		t.Fatalf("account list presented uncached health: %#v", items[0])
	}
}

// One way takes an account out of a pool, the operator's and a tenant's. The account goes in all its parts, and the worker of a
// deploy that is under way stops using it. Until 2026-12-29 a name that was gone took the next one that contains it: the second
// delete of ann@example.com deleted joann@example.com.
func TestAnAccountIsRemovedWholeAndByItsWholeName(t *testing.T) {
	const secret = "a-secret-of-the-account"
	key := func(id string, provider accounts.Provider) func(*testing.T, *AccountRef) {
		return func(t *testing.T, ref *AccountRef) {
			if err := ref.store.SaveStored(accounts.StoredCodexAccount{Email: id, Provider: provider, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: secret}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	claude := func(t *testing.T, ref *AccountRef) {
		if err := ref.claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{AccessToken: secret, RefreshToken: secret}); err != nil {
			t.Fatal(err)
		}
	}
	// A sign-in at Alibaba that broke off, with the old token and the key that it was lent.
	console := func(id string) func(*testing.T, *AccountRef) {
		return func(t *testing.T, ref *AccountRef) {
			if err := agentqwen.SaveConsoleCredentialIn(ref.qwenRoot(), id, agentqwen.ConsoleCredential{AccessToken: secret}); err != nil {
				t.Fatal(err)
			}
			if err := agentqwen.PrepareConsoleLoginIn(ref.qwenRoot(), id, secret, "https://example.test/v1"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		what, name string
		parts      []func(*testing.T, *AccountRef)
	}{
		{"a key", "apikey:work", []func(*testing.T, *AccountRef){key("apikey:work", accounts.ProviderCodex)}},
		{"a key by its label", "work", []func(*testing.T, *AccountRef){key("apikey:work", accounts.ProviderCodex)}},
		{"a key by an email", "ann@example.com", []func(*testing.T, *AccountRef){key("ann@example.com", accounts.ProviderClaude)}},
		{"a Claude login", "work", []func(*testing.T, *AccountRef){claude}},
		{"a Claude login that is torn", "work", []func(*testing.T, *AccountRef){claude, func(t *testing.T, ref *AccountRef) {
			if err := os.WriteFile(filepath.Join(ref.claudeStore.ClaudeConfigDir("work"), ".credentials.json"), []byte("{"+secret), 0o600); err != nil {
				t.Fatal(err)
			}
		}}},
		{"a Qwen key with its sign-in, and a Claude login of the same name", "work", []func(*testing.T, *AccountRef){key("work", accounts.ProviderQwenToken), console("work"), claude}},
	} {
		for _, whose := range []string{"a tenant's", "the operator's"} {
			t.Run(whose+", "+c.what, func(t *testing.T) {
				root := t.TempDir()
				open := func() *AccountRef {
					ref, err := OpenAccountRef(accounts.CodexStore{Dir: filepath.Join(root, "accounts")}, agentclaude.Store{Dir: root}, nil)
					if err != nil {
						t.Fatal(err)
					}
					return ref
				}
				first := open()
				key("joann@example.com", accounts.ProviderClaude)(t, first)
				for _, add := range c.parts {
					add(t, first)
				}
				ref, sibling := open(), open()
				before := len(sibling.All())
				server := Server{AccountRef: ref, tenantControlAuthorized: true, tenantAccountImportAuthorized: true}
				remove := func(ctx context.Context) int {
					w := httptest.NewRecorder()
					if whose == "a tenant's" {
						handleTenantAccountDelete(&server, w, httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts/"+c.name, nil).WithContext(ctx))
					} else {
						name := url.QueryEscape(c.name)
						server.handleAccountDelete(w, httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts?account="+name+"&confirm="+name, nil).WithContext(ctx))
					}
					return w.Code
				}
				// Whoever adds or repairs a login holds this, and a removal waits for it.
				held, err := lockAccountImportTransaction(t.Context(), ref.store.StoreDir())
				if err != nil {
					t.Fatal(err)
				}
				short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer cancel()
				if code := remove(short); code == http.StatusOK || len(savedAccounts(t, root)) != before {
					t.Errorf("beside an import it answers %d, and %d of %d accounts are left", code, len(savedAccounts(t, root)), before)
				}
				if err := held.Close(); err != nil {
					t.Fatal(err)
				}
				if code := remove(t.Context()); code != http.StatusOK {
					t.Fatalf("the removal answers %d", code)
				}
				if code := remove(t.Context()); code != http.StatusNotFound {
					t.Errorf("the same removal again answers %d", code)
				}
				if _, _, err := sibling.reloadIfDiskGenerationChanged(t.Context()); err != nil {
					t.Fatal(err)
				}
				for who, ref := range map[string]*AccountRef{"this worker": ref, "the other worker": sibling} {
					if left := ref.All(); len(left) != 1 || left[0].ID != "joann@example.com" {
						t.Errorf("%s goes on with %+v", who, left)
					}
				}
				_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, _ error) error {
					if body, err := os.ReadFile(path); err == nil && strings.Contains(string(body), secret) && !strings.Contains(path, "joann") {
						t.Errorf("a secret of the account is still in %s", path)
					}
					return nil
				})
			})
		}
	}
}

// savedAccounts is what a daemon that starts now would serve, read without a lock.
func savedAccounts(t *testing.T, root string) []accounts.Account {
	t.Helper()
	loaded, err := loadAccountRefAccounts(accounts.CodexStore{Dir: filepath.Join(root, "accounts")}, agentclaude.Store{Dir: root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

// A removal by a build from before 2026-12-29 that was cut short left the login set aside, and a journal that stopped every account
// when it could not be read (2026-12-26).
func TestWhatAnOlderBuildsRemovalLeftIsCleared(t *testing.T) {
	root := t.TempDir()
	store, claudeStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}, agentclaude.Store{Dir: root}
	if err := claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{AccessToken: "access", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	qwen := agentqwen.ConsoleRootForStore(store)
	left := []string{
		filepath.Join(store.StoreDir(), ".account-rollback-active"), filepath.Join(store.Dir, "gone.json.delete-staged"),
		filepath.Join(qwen, "gone.delete-staged", "config.json"), filepath.Join(qwen, "gone.delete-journal.json"),
	}
	for _, path := range left {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("{"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := OpenAccountRef(store, claudeStore, nil)
	if err != nil || len(ref.All()) != 1 {
		t.Fatalf("the daemon starts with %+v (%v), want its account", ref.All(), err)
	}
	for _, path := range left {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s is still there", path)
		}
	}
}

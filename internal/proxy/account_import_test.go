package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
)

type failingAccountInventorySource struct {
	stubOAuthSource
	err error
}

func (s failingAccountInventorySource) AccountInventoryCount(context.Context) (int, error) {
	return 0, s.err
}

func TestAccountImportPreflightRequiresAdminTokenFromAnywhere(t *testing.T) {
	for _, tc := range []struct {
		name       string
		adminToken string
		auth       string
		wantStatus int
	}{
		{name: "missing server token fails closed", wantStatus: http.StatusUnauthorized},
		{name: "missing request token", adminToken: "secret", wantStatus: http.StatusUnauthorized},
		{name: "wrong request token", adminToken: "secret", auth: "Bearer wrong", wantStatus: http.StatusUnauthorized},
		{name: "matching request token", adminToken: "secret", auth: "Bearer secret", wantStatus: http.StatusOK},
	} {
		for _, from := range []string{"127.0.0.1:4321", "100.64.0.20:4321"} {
			ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, nil)
			ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
			handler := Server{AccountRef: ref, AdminToken: tc.adminToken}.Handler()
			req := httptest.NewRequest(http.MethodGet, "/_subrouter/account-import", nil)
			req.RemoteAddr = from
			req.Header.Set("Authorization", tc.auth)
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)

			if resp.Code != tc.wantStatus {
				t.Errorf("%s, from %s: status = %d, want %d, body = %s", tc.name, from, resp.Code, tc.wantStatus, resp.Body.String())
			}
		}
	}
}

func TestAccountImportCodexPersistsAndHotLoadsWithoutReturningSecrets(t *testing.T) {
	codexStore := accounts.CodexStore{Dir: t.TempDir()}
	claudeStore := agentclaude.Store{Dir: t.TempDir()}
	rotated := proxyStoredOAuthAccount("founders@manaflow.ai", "server", time.Now().Add(time.Hour))
	client := &http.Client{Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
		body, err := json.Marshal(map[string]string{
			"access_token":  rotated.Auth.Tokens.AccessToken,
			"refresh_token": rotated.Auth.Tokens.RefreshToken,
			"id_token":      rotated.Auth.Tokens.IDToken,
		})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})}
	ref := NewAccountRef(codexStore, nil, client)
	ref.claudeStore = claudeStore
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	account := proxyStoredOAuthAccount("founders@manaflow.ai", "fresh", time.Now().Add(time.Hour))
	payload, err := json.Marshal(map[string]any{
		"provider": "codex",
		"codex":    account,
	})
	if err != nil {
		t.Fatal(err)
	}

	resp := serveProtectedAccountImport(handler, payload)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), "fresh-refresh") || strings.Contains(resp.Body.String(), "fresh-access") {
		t.Fatalf("response leaked OAuth credentials: %s", resp.Body.String())
	}
	stored, ok, err := codexStore.FindStored("founders@manaflow.ai")
	if err != nil || !ok {
		t.Fatalf("stored account = found:%v err:%v", ok, err)
	}
	if stored.Auth.Tokens == nil || stored.Auth.Tokens.RefreshToken != "server-refresh" ||
		stored.OAuthCredentialOrigin != accounts.CodexOAuthOriginServerAttested {
		t.Fatal("stored account does not contain the server-attested refresh-token chain")
	}
	info, err := os.Stat(stored.SourcePath(codexStore))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("credential mode = %o, want 600", got)
	}
	loaded := ref.All()
	if len(loaded) != 1 || loaded[0].Email != "founders@manaflow.ai" {
		t.Fatalf("hot-loaded accounts = %+v", loaded)
	}
}

func TestAccountImportSeparatesCodexWorkspacesWithOneEmail(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	client := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		var request map[string]string
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		rotated := proxyStoredOAuthAccount("shared@example.com", "rotated-"+request["refresh_token"], time.Now().Add(time.Hour))
		body, _ := json.Marshal(rotated.Auth.Tokens)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	ref := NewAccountRef(store, nil, client)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	for _, workspace := range []string{"personal", "team", "team"} {
		account := proxyStoredOAuthAccount("shared@example.com", workspace, time.Now().Add(time.Hour))
		account.Auth.Tokens.AccountID = workspace
		body, _ := json.Marshal(accountImportRequest{Provider: accounts.ProviderCodex, Codex: &account})
		response := serveProtectedAccountImport(handler, body)
		if response.Code != http.StatusOK {
			t.Fatalf("%s import status=%d body=%s", workspace, response.Code, response.Body.String())
		}
	}
	all := ref.All()
	if len(all) != 2 || all[0].ID == all[1].ID || all[0].AccountID == all[1].AccountID {
		t.Fatal("server did not retain two independent routable workspaces")
	}
	for _, account := range all {
		if account.Email != "shared@example.com" {
			t.Fatalf("login email changed: %q", account.Email)
		}
	}
}

func TestAccountImportCanonicalizesDeclaredProviderAlias(t *testing.T) {
	resetConfiguredProviders(t)
	if err := ConfigureOpenAICompatibleProviders([]OpenAICompatibleProvider{{
		Name: "acme-relay", Aliases: []string{"acme"}, BaseURL: "https://relay.example/v1",
	}}); err != nil {
		t.Fatal(err)
	}
	codexStore := accounts.CodexStore{Dir: t.TempDir()}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	payload, err := json.Marshal(map[string]any{
		"provider": "acme",
		"codex": accounts.StoredCodexAccount{
			Email: "acme:work",
			Auth:  accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "test-provider-key"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp := serveProtectedAccountImport(handler, payload)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.Code, resp.Body.String())
	}
	stored, ok, err := codexStore.FindStored("acme-relay:work")
	if err != nil || !ok {
		t.Fatalf("canonical account found=%t err=%v", ok, err)
	}
	if stored.Provider != accounts.Provider("acme-relay") {
		t.Fatalf("stored provider = %q, want acme-relay", stored.Provider)
	}
	if _, aliasExists, err := codexStore.FindStored("acme:work"); err != nil || aliasExists {
		t.Fatalf("alias storage entry exists=%t err=%v", aliasExists, err)
	}
}

func TestAccountImportCanonicalizesSharedSubscriptionOwner(t *testing.T) {
	input := accountImportRequest{
		Provider: accounts.ProviderQwenAnthropic,
		Codex: &accounts.StoredCodexAccount{
			Email: "qwen-anthropic:work",
			Auth:  accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "test-provider-key"},
		},
	}
	canonicalizeAccountImportProvider(&input)
	if input.Provider != accounts.ProviderQwenToken || input.Codex.Provider != accounts.ProviderQwenToken || input.Codex.Email != "qwen-token:work" {
		t.Fatalf("canonical input = %+v, want qwen-token owner", input)
	}
}

// importServer is a daemon with two empty stores, which reaches no provider.
func importServer(t *testing.T) (http.Handler, accounts.CodexStore, agentclaude.Store) {
	codexStore, claudeStore := accounts.CodexStore{Dir: t.TempDir()}, agentclaude.Store{Dir: t.TempDir()}
	ref := NewAccountRef(codexStore, nil, &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected request to " + req.URL.Host)
	})})
	ref.claudeStore = claudeStore
	return Server{AccountRef: ref, AdminToken: "secret"}.Handler(), codexStore, claudeStore
}

func keyImport(name, key string) []byte {
	return []byte(`{"provider":"codex","codex":{"email":"` + name + `","provider":"codex","auth":{"auth_mode":"apikey","OPENAI_API_KEY":"` + key + `"}}}`)
}

// A login under a name that its own tokens do not carry is refused, and so is
// a name with escape codes, which would write into every terminal that lists
// it. Nothing of them is stored.
func TestAccountImportRefusesAWrongNameWithoutWriting(t *testing.T) {
	account := proxyStoredOAuthAccount("token-owner@example.com", "fresh", time.Now().Add(time.Hour))
	account.Email = "attacker@example.com"
	mismatch, err := json.Marshal(map[string]any{"provider": "codex", "codex": account})
	if err != nil {
		t.Fatal(err)
	}
	for reason, payload := range map[string][]byte{
		"identity does not match":        mismatch,
		"account identifier is invalid":  keyImport(`apikey:founders\u001b[2J`, "sk-test-secret"),
		"Claude profile name is invalid": []byte(`{"provider":"claude","claude":{"name":"founders\u001b[2J@example.com","credential":{"accessToken":"access-secret","refreshToken":"refresh-secret"}}}`),
	} {
		handler, codexStore, claudeStore := importServer(t)
		if resp := serveProtectedAccountImport(handler, payload); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), reason) {
			t.Errorf("status = %d, body = %s, want 400 because %s", resp.Code, resp.Body.String(), reason)
		}
		stored, err := codexStore.ListStored()
		if profiles := claudeStore.ListProfiles(); err != nil || len(stored)+len(profiles) != 0 {
			t.Errorf("%s: %d Codex records (err %v) and the profiles %+v were stored", reason, len(stored), err, profiles)
		}
	}
}

func TestRejectedAccountImportDoesNotPublishGeneration(t *testing.T) {
	codexStore := accounts.CodexStore{Dir: t.TempDir()}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()

	before, err := readAccountDiskGeneration(codexStore.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	response := serveProtectedAccountImport(handler, []byte(`{"provider":"unsupported"}`))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body = %s", response.Code, response.Body.String())
	}
	after, err := readAccountDiskGeneration(codexStore.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("rejected import published generation %q, previous %q", after, before)
	}
}

// Signing in again under the same name in other capitals renews the account
// that is there, and no answer carries a token.
func TestAccountImportClaudeCaseVariantRotatesCanonicalProfile(t *testing.T) {
	handler, _, claudeStore := importServer(t)
	const canonical = "founders@manaflow.ai"
	for _, name := range []string{canonical, "FOUNDERS@manaflow.ai"} {
		response := serveProtectedAccountImport(handler, fmt.Appendf(nil,
			`{"provider":"claude","claude":{"name":%q,"credential":{"accessToken":"secret-access","refreshToken":"secret-of-%s","expiresAt":4102444800000}}}`, name, name))
		if body := response.Body.String(); response.Code != http.StatusOK || !strings.Contains(body, `"account": "`+canonical+`"`) || strings.Contains(body, "secret") {
			t.Fatalf("import as %s: status = %d, body = %s, want 200 for %s without a token", name, response.Code, body, canonical)
		}
	}
	if profiles := claudeStore.ListProfiles(); len(profiles) != 1 || profiles[0].Name != canonical {
		t.Fatalf("profiles = %+v, want %s alone", profiles, canonical)
	}
	credential, err := claudeStore.ReadCredential(t.Context(), claudeStore.ClaudeConfigDir(canonical))
	if err != nil || credential == nil || credential.RefreshToken != "secret-of-FOUNDERS@manaflow.ai" {
		t.Fatalf("the second sign-in is not what is stored (err %v)", err)
	}
}

func TestAccountImportSupportsEveryAPIKeyProvider(t *testing.T) {
	codexStore := accounts.CodexStore{Dir: t.TempDir()}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()

	providers := []struct {
		provider accounts.Provider
		email    string
		key      string
	}{
		{provider: accounts.ProviderCodex, email: "apikey:openai", key: "sk-openai-test"},
		{provider: accounts.ProviderClaude, email: "claude:anthropic", key: "anthropic-test"},
	}
	for _, entry := range builtinKeyedProviders {
		name := string(entry.Provider)
		providers = append(providers, struct {
			provider accounts.Provider
			email    string
			key      string
		}{provider: entry.Provider, email: name + ":" + name, key: name + "-test"})
	}

	for _, tc := range providers {
		account := accounts.StoredCodexAccount{
			Email:    tc.email,
			Provider: tc.provider,
			Auth: accounts.CodexAuthFile{
				AuthMode:     "apikey",
				OpenAIAPIKey: tc.key,
			},
		}
		payload, err := json.Marshal(map[string]any{"provider": tc.provider, "codex": account})
		if err != nil {
			t.Fatal(err)
		}
		resp := serveProtectedAccountImport(handler, payload)
		if resp.Code != http.StatusOK {
			t.Fatalf("provider %s status = %d, body = %s", tc.provider, resp.Code, resp.Body.String())
		}
		if strings.Contains(resp.Body.String(), tc.key) {
			t.Fatalf("provider %s response leaked its API key", tc.provider)
		}
	}

	loaded := ref.All()
	if len(loaded) != len(providers) {
		t.Fatalf("loaded accounts = %d, want %d: %+v", len(loaded), len(providers), loaded)
	}
	for _, account := range loaded {
		if account.AuthMode != accounts.AuthModeAPIKey || account.Token == "" {
			t.Fatalf("invalid loaded API-key account: %+v", account)
		}
	}
}

// While the list of Claude accounts is torn nothing can be counted, so an
// import is refused with the reason, and the list stays as it is for repair.
func TestAccountImportReportsUnreadableClaudeRegistry(t *testing.T) {
	handler, _, claudeStore := importServer(t)
	registry := claudeStore.ProfilesPath()
	if err := os.MkdirAll(filepath.Dir(registry), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registry, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	response := serveProtectedAccountImport(handler, keyImport("apikey:new", "sk-new"))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "unavailable for claude") {
		t.Fatalf("status = %d, body = %s, want 503 that names claude", response.Code, response.Body.String())
	}
	if body, err := os.ReadFile(registry); err != nil || string(body) != "{not-json" {
		t.Fatalf("the torn list changed: %q, err %v", body, err)
	}
}

func TestAccountImportReportsUnavailableOAuthInventoryWithoutDetails(t *testing.T) {
	codexStore := accounts.CodexStore{Dir: t.TempDir()}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	secretDetail := filepath.Join(t.TempDir(), "private-inventory.json")
	ref.oauthSources = []OAuthAccountSource{&failingAccountInventorySource{
		stubOAuthSource: stubOAuthSource{provider: accounts.ProviderKimi},
		err:             fmt.Errorf("read %s: denied", secretDetail),
	}}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	payload, err := json.Marshal(map[string]any{
		"provider": accounts.ProviderCodex,
		"codex": accounts.StoredCodexAccount{
			Email: "apikey:new", Provider: accounts.ProviderCodex,
			Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-new"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	response := serveProtectedAccountImport(handler, payload)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "account inventory unavailable for kimi") {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), secretDetail) || strings.Contains(response.Body.String(), "private-inventory.json") {
		t.Fatalf("inventory error leaked source details: %s", response.Body.String())
	}
}

// A body that does not say its length is cut off too.
func TestAccountImportRefusesAnOversizedBody(t *testing.T) {
	handler, _, _ := importServer(t)
	req := httptest.NewRequest(http.MethodPost, "/_subrouter/account-import", strings.NewReader(strings.Repeat("x", 512<<10)))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413, body = %s", resp.Code, resp.Body.String())
	}
}

func TestTenantOAuthImportChecksCapacityBeforeRotatingCredential(t *testing.T) {
	t.Parallel()
	store := accounts.CodexStore{Dir: t.TempDir()}
	for i := 0; i < maxAccountImportAccounts; i++ {
		account := accounts.StoredCodexAccount{
			Email: fmt.Sprintf("apikey:existing-%03d", i), Provider: accounts.ProviderCodex,
			Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-existing"},
		}
		if err := store.SaveStored(account); err != nil {
			t.Fatal(err)
		}
	}
	var refreshCalls atomic.Int32
	client := &http.Client{Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
		refreshCalls.Add(1)
		return nil, errors.New("refresh must not be called")
	})}
	ref := NewAccountRef(store, nil, client)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	server := Server{AccountRef: ref, tenantAccountImportAuthorized: true}
	token := proxyTestCodexJWT("new@example.com", "new", time.Now().Add(time.Hour))
	_, err := server.installImportedAccount(context.Background(), accountImportRequest{
		Provider: accounts.ProviderCodex,
		Codex: &accounts.StoredCodexAccount{
			Email: "new@example.com", Provider: accounts.ProviderCodex,
			OAuthCredentialOrigin: accounts.CodexOAuthOriginInteractiveImport,
			Auth: accounts.CodexAuthFile{AuthMode: "chatgpt", Tokens: &accounts.CodexTokens{
				AccessToken: token, RefreshToken: "caller-refresh", IDToken: token, AccountID: "workspace:new@example.com",
			}},
		},
	})
	var capacityErr *accountImportCapacityError
	if !errors.As(err, &capacityErr) {
		t.Fatalf("import error = %v, want capacity error", err)
	}
	if refreshCalls.Load() != 0 {
		t.Fatalf("refresh calls = %d, want 0 before capacity rejection", refreshCalls.Load())
	}
}

// A full pool refuses one more account and still renews one that it has, also
// under its name in other capitals.
func TestAccountImportCapsDistinctAccountsButAllowsCredentialRotation(t *testing.T) {
	t.Parallel()
	handler, store, _ := importServer(t)
	for index := range maxAccountImportAccounts {
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email: fmt.Sprintf("apikey:seed-%03d", index), Provider: accounts.ProviderCodex,
			Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: fmt.Sprintf("sk-seed-%03d", index)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if resp := serveProtectedAccountImport(handler, keyImport("apikey:over-limit", "sk-new")); resp.Code != http.StatusInsufficientStorage {
		t.Fatalf("one account too many: status = %d, want 507, body = %s", resp.Code, resp.Body.String())
	}
	if resp := serveProtectedAccountImport(handler, keyImport("apikey:SEED-000", "sk-renewed")); resp.Code != http.StatusOK {
		t.Fatalf("renewing a known account: status = %d, want 200, body = %s", resp.Code, resp.Body.String())
	}
	stored, err := store.ListStored()
	if err != nil || len(stored) != maxAccountImportAccounts {
		t.Fatalf("%d accounts are stored (err %v), want %d", len(stored), err, maxAccountImportAccounts)
	}
	known, ok, err := store.FindStored("apikey:seed-000")
	if err != nil || !ok || known.Auth.OpenAIAPIKey != "sk-renewed" {
		t.Fatalf("the known account has not got the new key (found %v, err %v)", ok, err)
	}
}

func TestAccountImportCapacityCountsEveryProviderFromDisk(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexStore := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
	for index := 0; index < maxAccountImportAccounts-2; index++ {
		account := accounts.StoredCodexAccount{
			Email:    fmt.Sprintf("apikey:seed-%03d", index),
			Provider: accounts.ProviderCodex,
			Auth: accounts.CodexAuthFile{
				AuthMode: "apikey", OpenAIAPIKey: fmt.Sprintf("sk-seed-%03d", index),
			},
		}
		if err := codexStore.SaveStored(account); err != nil {
			t.Fatal(err)
		}
	}
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude")}
	if _, err := claudeStore.UpsertCredentialProfile("claude-work", agentclaude.CredentialInfo{
		AccessToken: "claude-access", RefreshToken: "claude-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	kimiStore := agentkimi.Store{
		Path:       filepath.Join(root, "kimi", "cli.json"),
		ManagedDir: filepath.Join(root, "kimi", "managed"),
	}
	if _, err := kimiStore.SaveManagedCredential("kimi-work", agentkimi.CredentialInfo{
		AccessToken: "kimi-access", RefreshToken: "kimi-refresh",
		OAuthDeviceID: "device-kimi-work", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = claudeStore
	ref.oauthSources = []OAuthAccountSource{kimiStore}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	newAccount := accounts.StoredCodexAccount{
		Email:    "apikey:over-mixed-limit",
		Provider: accounts.ProviderCodex,
		Auth:     accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-over-mixed-limit"},
	}
	payload, err := json.Marshal(map[string]any{"provider": "codex", "codex": newAccount})
	if err != nil {
		t.Fatal(err)
	}
	beforeGeneration, err := readAccountDiskGeneration(codexStore.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	response := serveProtectedAccountImport(handler, payload)
	if response.Code != http.StatusInsufficientStorage {
		t.Fatalf("status = %d, want 507, body = %s", response.Code, response.Body.String())
	}
	afterGeneration, err := readAccountDiskGeneration(codexStore.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	if afterGeneration != beforeGeneration {
		t.Fatal("mixed-provider capacity rejection published an account generation")
	}
}

func TestPartialOAuthInventoryErrorDoesNotBlockOtherProviderImport(t *testing.T) {
	root := t.TempDir()
	codexStore := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude")}
	kimiStore := agentkimi.Store{
		Path:       filepath.Join(root, "kimi", "cli.json"),
		ManagedDir: filepath.Join(root, "kimi", "managed"),
	}
	credential := agentkimi.CredentialInfo{
		AccessToken: "access", RefreshToken: "refresh",
		OAuthDeviceID: "device", ExpiresAt: time.Now().Add(time.Hour),
	}
	if _, err := kimiStore.SaveManagedCredential("broken", credential); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(kimiStore.ManagedDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("broken Kimi fixture entries = %d, err = %v", len(entries), err)
	}
	brokenPath := filepath.Join(kimiStore.ManagedDir, entries[0].Name())
	if _, err := kimiStore.SaveManagedCredential("healthy", credential); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brokenPath, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	partial, listErr := kimiStore.ListAccounts(t.Context())
	if listErr == nil || len(partial) != 1 {
		t.Fatalf("partial Kimi fixture accounts = %d, err = %v", len(partial), listErr)
	}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = claudeStore
	ref.oauthSources = []OAuthAccountSource{kimiStore}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	newAccount := accounts.StoredCodexAccount{
		Email: "apikey:new", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-new"},
	}
	payload, err := json.Marshal(map[string]any{"provider": "codex", "codex": newAccount})
	if err != nil {
		t.Fatal(err)
	}
	response := serveProtectedAccountImport(handler, payload)
	if response.Code != http.StatusOK {
		t.Fatalf("partial OAuth inventory blocked Codex import: status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestUnreadableMultiAccountOAuthInventoryFailsClosed(t *testing.T) {
	root := t.TempDir()
	codexStore := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
	claudeStore := agentclaude.Store{Dir: filepath.Join(root, "claude")}
	kimiStore := agentkimi.Store{
		Path:       filepath.Join(root, "kimi", "cli.json"),
		ManagedDir: filepath.Join(root, "kimi", "managed"),
	}
	if err := os.MkdirAll(filepath.Dir(kimiStore.ManagedDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kimiStore.ManagedDir, []byte("not-a-directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = claudeStore
	ref.oauthSources = []OAuthAccountSource{kimiStore}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	newAccount := accounts.StoredCodexAccount{
		Email: "apikey:new", Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-new"},
	}
	payload, err := json.Marshal(map[string]any{"provider": "codex", "codex": newAccount})
	if err != nil {
		t.Fatal(err)
	}
	beforeGeneration, err := readAccountDiskGeneration(codexStore.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	response := serveProtectedAccountImport(handler, payload)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body = %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), kimiStore.ManagedDir) {
		t.Fatalf("Kimi inventory error leaked its path: %s", response.Body.String())
	}
	afterGeneration, err := readAccountDiskGeneration(codexStore.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	if afterGeneration != beforeGeneration {
		t.Fatal("unreadable durable inventory published an account generation")
	}
}

func TestCompletedImportIsObservedByAnotherWorkerGeneration(t *testing.T) {
	codexStore := accounts.CodexStore{Dir: t.TempDir()}
	seed := accounts.StoredCodexAccount{
		Email:    "apikey:seed",
		Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: "sk-seed",
		},
	}
	if err := codexStore.SaveStored(seed); err != nil {
		t.Fatal(err)
	}
	initial, err := codexStore.List()
	if err != nil {
		t.Fatal(err)
	}
	newWorkerRef := NewAccountRef(codexStore, initial, nil)
	newWorkerRef.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	newWorkerRef.usageStatusAt = time.Now()
	newWorker := Server{AccountRef: newWorkerRef}
	retiringWorkerRef := NewAccountRef(codexStore, initial, nil)
	retiringWorkerRef.claudeStore = newWorkerRef.claudeStore
	retiringHandler := Server{AccountRef: retiringWorkerRef, AdminToken: "secret"}.Handler()

	imported := accounts.StoredCodexAccount{
		Email:    "apikey:imported",
		Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: "sk-imported",
		},
	}
	payload, err := json.Marshal(map[string]any{"provider": "codex", "codex": imported})
	if err != nil {
		t.Fatal(err)
	}
	if resp := serveProtectedAccountImport(retiringHandler, payload); resp.Code != http.StatusOK {
		t.Fatalf("import status = %d, want 200, body = %s", resp.Code, resp.Body.String())
	}

	found := false
	for _, account := range newWorker.accountList() {
		if account.ID == imported.Email {
			found = true
		}
	}
	if !found {
		t.Fatalf("active worker did not observe completed import: %+v", newWorker.accountList())
	}
	if !newWorkerRef.usageStatusAt.IsZero() {
		t.Fatal("active worker retained usage cache after observing account generation")
	}
}

func serveProtectedAccountImport(handler http.Handler, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/_subrouter/account-import", bytes.NewReader(body))
	req.RemoteAddr = "100.64.0.20:4321"
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	return resp
}

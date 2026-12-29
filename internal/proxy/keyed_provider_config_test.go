package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A declared provider must route end to end without any code shipping for it:
// that is the whole point of declaring one.
func TestConfiguredProviderRoutesEndToEnd(t *testing.T) {
	declaresNothing(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("upstream path = %q, want /v1/chat/completions", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer declared-key" {
			t.Fatalf("Authorization = %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	if err := providers.Declare([]providers.Declared{
		{Name: "acme-relay", Also: []string{"acme"}, Address: upstream.URL + "/v1"},
	}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	store, err := session.NewStore(t.TempDir() + "/sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	server := Server{
		Accounts: []accounts.Account{{
			ID: "acme-relay:main", Provider: accounts.Provider("acme-relay"),
			AuthMode: accounts.AuthModeAPIKey, Token: "declared-key",
		}},
		Sessions:     store,
		MaxBodyBytes: 1024,
	}
	req := requestFromHere(http.MethodPost, "/acme-relay/v1/chat/completions", strings.NewReader(`{"model":"qwen3-max"}`))
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}

	// Its aliases and lookups behave like a built-in entry's.
	if p, _, ok := providers.Find("acme"); !ok || p.Name != "acme-relay" {
		t.Fatal("the other name of a declared provider did not resolve")
	}
	if !isKeyedProvider(accounts.Provider("acme-relay")) {
		t.Fatal("a declared provider must be a keyed provider")
	}
	// The standalone CLI cannot recover the serving process's alias map, so an
	// account stored under an alias must still join the canonical provider pool.
	aliasAccounts := []accounts.Account{{
		ID: "acme:main", Provider: accounts.Provider("acme"),
		AuthMode: accounts.AuthModeAPIKey, Token: "declared-key",
	}}
	if got := filterAccountsForProvider(aliasAccounts, accounts.Provider("acme-relay")); len(got) != 1 || got[0].Provider != accounts.Provider("acme-relay") {
		t.Fatalf("alias-stored accounts = %+v, want one canonical provider account", got)
	}
	if got := ProviderEndpoints("acme-relay"); !slices.Equal(got, []string{"/acme-relay"}) {
		t.Fatalf("declared-provider endpoints = %v, want /acme-relay", got)
	}
}

func TestConfiguredProviderFailsOverAndCommitsStickyAccount(t *testing.T) {
	declaresNothing(t)
	var attempts []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.Header.Get("Authorization") {
		case "Bearer primary-key":
			attempts = append(attempts, "primary")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"quota exceeded"}}`)
		case "Bearer secondary-key":
			attempts = append(attempts, "secondary")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		default:
			t.Error("upstream received an unexpected configured-provider key")
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer upstream.Close()

	if err := providers.Declare([]providers.Declared{{
		Name: "acme-relay", Address: upstream.URL + "/v1",
	}}); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	provider := accounts.Provider("acme-relay")
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server := Server{
		Accounts: []accounts.Account{
			{ID: "acme-relay:a-primary", Provider: provider, AuthMode: accounts.AuthModeAPIKey, Token: "primary-key"},
			{ID: "acme-relay:z-secondary", Provider: provider, AuthMode: accounts.AuthModeAPIKey, Token: "secondary-key"},
		},
		Sessions: store, SchedulerRef: schedulerRef, MaxBodyBytes: 1024,
	}
	req := requestFromHere(http.MethodPost, "/acme-relay/chat/completions", strings.NewReader(`{"model":"acme-model","messages":[]}`))
	req.Header.Set("X-Subrouter-Session", "acme-failover")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if want := []string{"primary", "secondary"}; !reflect.DeepEqual(attempts, want) {
		t.Fatalf("configured-provider attempts = %v, want %v", attempts, want)
	}
	if !schedulerRef.Get().Exhausted(provider, "acme-relay:a-primary") {
		t.Fatal("quota-limited configured-provider key was not exhausted")
	}
	assignment, ok := store.Get("acme-relay", "acme-failover")
	if !ok || assignment.AccountID != "acme-relay:z-secondary" {
		t.Fatalf("configured-provider sticky assignment = %+v, want secondary key", assignment)
	}
}

func TestUsageStatusProbesKeyThroughConfiguredUpstream(t *testing.T) {
	declaresNothing(t)
	var gotAuthorization string
	var healthRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		healthRequests.Add(1)
		gotAuthorization = r.Header.Get("Authorization")
		if r.URL.Path != "/models" {
			t.Fatalf("health path = %q, want /models", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{},{}]}`))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	store := accounts.CodexStore{Dir: t.TempDir()}
	// Preserve a legacy endpoint-named record: health still comes from the
	// shared credential owner's Token Plan upstream.
	stored, _, err := store.AddProviderAPIKey(accounts.ProviderQwenAnthropic, "main", "test-provider-key")
	if err != nil {
		t.Fatal(err)
	}
	account, ok := stored.Account(stored.SourcePath(store))
	if !ok {
		t.Fatal("stored API key did not produce a routing account")
	}
	ref := NewAccountRef(store, []accounts.Account{account}, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	handler := Server{AccountRef: ref, AdminToken: "admin", ProviderUpstreams: providers.Set{"qwen-token": upstreamURL}}.Handler()
	req := httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status", nil)
	req.Header.Set("Authorization", "Bearer admin")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.Code, resp.Body.String())
	}
	var statuses []AccountUsageStatus
	if err := json.Unmarshal(resp.Body.Bytes(), &statuses); err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Provider != accounts.ProviderQwenToken || statuses[0].ProviderHealth != "auth ok" || statuses[0].ProviderModels == nil || *statuses[0].ProviderModels != 2 || !slices.Equal(statuses[0].ProviderEndpoints, []string{"/qwen-anthropic", "/qwen-token"}) {
		t.Fatalf("usage statuses = %+v, want healthy key with 2 models", statuses)
	}
	if gotAuthorization != "Bearer test-provider-key" {
		t.Fatal("configured upstream did not receive the selected provider credential")
	}
	if got := healthRequests.Load(); got != 1 {
		t.Fatalf("configured upstream health requests = %d, want 1", got)
	}
}

// A vendor that exposes one subscription on two protocol endpoints must not
// require the key to be stored twice. Registering it once against the owning
// provider has to serve both entries, or rotating the key means editing every
// copy and account listings double-count one subscription.
func TestOneSubscriptionServesBothProtocolEntries(t *testing.T) {
	if got := accountProviderFor(accounts.ProviderQwenAnthropic); got != accounts.ProviderQwenToken {
		t.Fatalf("accountProviderFor(qwen-anthropic) = %q, want qwen-token", got)
	}
	if got := accountProviderFor(accounts.ProviderQwenToken); got != accounts.ProviderQwenToken {
		t.Fatalf("a provider that owns its accounts must resolve to itself, got %q", got)
	}
	if got := accountProviderFor(accounts.ProviderCodex); got != accounts.ProviderCodex {
		t.Fatalf("a non-registry provider must resolve to itself, got %q", got)
	}

	// One stored account, under the owning provider only.
	stored := []accounts.Account{{
		ID: "qwen-token:main", Provider: accounts.ProviderQwenToken,
		AuthMode: accounts.AuthModeAPIKey, Token: "sk-sp-one",
	}}
	for _, provider := range []accounts.Provider{accounts.ProviderQwenToken, accounts.ProviderQwenAnthropic} {
		got := filterAccountsForProvider(stored, provider)
		if len(got) != 1 || got[0].Token != "sk-sp-one" {
			t.Fatalf("provider %q selected %d accounts, want the single shared credential", provider, len(got))
		}
		// The selected account must carry the REQUESTED provider, since
		// upstream selection and path rewriting key on it. Carrying the
		// credential owner's provider routes the Anthropic endpoint through the
		// OpenAI upstream and 404s.
		if got[0].Provider != provider {
			t.Fatalf("selected account carries provider %q, want the requested %q", got[0].Provider, provider)
		}
		if got[0].ID != "qwen-token:main" {
			t.Fatalf("account id changed to %q; stickiness and forced selection key on it", got[0].ID)
		}
	}
	// A credential stored against the protocol endpoint rather than the owning
	// provider must still be found, or a key added that way is silently
	// orphaned.
	underEndpoint := []accounts.Account{{
		ID: "qwen-anthropic:main", Provider: accounts.ProviderQwenAnthropic,
		AuthMode: accounts.AuthModeAPIKey, Token: "sk-sp-endpoint",
	}}
	for _, provider := range []accounts.Provider{accounts.ProviderQwenAnthropic, accounts.ProviderQwenToken} {
		if got := filterAccountsForProvider(underEndpoint, provider); len(got) != 1 {
			t.Fatalf("provider %q found %d accounts stored under the endpoint name, want 1", provider, len(got))
		}
	}

	// Stamping must not mutate the caller's slice.
	if stored[0].Provider != accounts.ProviderQwenToken {
		t.Fatalf("the stored account was mutated to %q", stored[0].Provider)
	}

	// Sharing must not leak across unrelated providers.
	if got := filterAccountsForProvider(stored, accounts.ProviderGrok); len(got) != 0 {
		t.Fatalf("grok selected %d qwen accounts, want none", len(got))
	}
	if got := filterAccountsForProvider(stored, accounts.ProviderCodex); len(got) != 0 {
		t.Fatalf("codex selected %d qwen accounts, want none", len(got))
	}
}

func TestQwenAnthropicSchedulingUsesSharedTokenPlanSessionLoad(t *testing.T) {
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("qwen-anthropic", "existing", "qwen-token:a-busy", ""); err != nil {
		t.Fatal(err)
	}
	scheduler := selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "qwen-token:a-busy", Provider: accounts.ProviderQwenToken, Headroom: 1, ShortHeadroom: 1},
		{AccountID: "qwen-token:z-idle", Provider: accounts.ProviderQwenToken, Headroom: 1, ShortHeadroom: 1},
	}).WithSessionCounts(SchedulerSessionCounts(store))
	candidates := filterAccountsForProvider([]accounts.Account{
		{ID: "qwen-token:a-busy", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "busy"},
		{ID: "qwen-token:z-idle", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "idle"},
	}, accounts.ProviderQwenAnthropic)
	picked, err := scheduler.Pick(SchedulerAccounts(candidates))
	if err != nil {
		t.Fatal(err)
	}
	if picked.ID != "qwen-token:z-idle" {
		t.Fatalf("shared Token Plan session load picked %q, want idle account", picked.ID)
	}
	candidate := candidates[0]
	if normalized := schedulerAccount(candidate); normalized.Provider != accounts.ProviderQwenToken {
		t.Fatalf("scheduler provider = %q, want Token Plan owner", normalized.Provider)
	}
	if candidate.Provider != accounts.ProviderQwenAnthropic {
		t.Fatalf("transport provider = %q, want Anthropic endpoint", candidate.Provider)
	}
}

// On 2026-12-29 a test that had set no addresses sent its key to a real provider, whose address stood in the table. Kimi's
// and Grok's renewals, Kimi's usage and Qwen's console are asked at addresses of their own, so they hang on the same rule: a
// provider without an address is asked nothing. With one, each of these acts asks somebody.
func TestAProviderWithoutAnAddressIsAskedNothing(t *testing.T) {
	declaresNothing(t)
	if err := providers.Declare([]providers.Declared{{Name: "acme"}}); err == nil {
		t.Error("a provider was declared without an address")
	}
	type machine struct {
		ref   *AccountRef
		turns http.Handler
		login accounts.Account
	}
	type act struct {
		what string
		do   func(machine)
	}
	set := providers.Set{}
	for _, p := range providers.Table {
		acts := []act{{"a reading", func(m machine) { m.ref.UsageStatuses(t.Context()) }}}
		for _, d := range p.Doors {
			set[d.Path], set[d.Setting(true)] = mustParseURL(t, d.Key), mustParseURL(t, d.Key)
			acts = append(acts, act{"a turn at /" + d.Path, func(m machine) {
				m.turns.ServeHTTP(httptest.NewRecorder(), requestFromHere(http.MethodPost, d.Turns(), strings.NewReader(`{"model":"m","messages":[]}`)))
			}})
		}
		switch p.Name {
		case accounts.ProviderKimi:
			acts = append(acts, act{"a reading of a login", func(m machine) { _, _, _, _, _ = m.ref.fetchAccountUsageLive(t.Context(), m.ref.client, m.login) }})
			fallthrough
		case accounts.ProviderGrok:
			acts = append(acts, act{"a renewal", func(m machine) { _, _ = m.ref.Refresh(t.Context(), m.login) }})
		}
		for _, addressed := range []bool{true, false} {
			for _, act := range acts {
				var asked []string
				var mu sync.Mutex
				nobody := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					defer mu.Unlock()
					asked = append(asked, r.Method+" "+r.URL.String())
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(
						`{"access_token":"new","refresh_token":"r","expires_in":3600,"token_endpoint":"https://auth.x.ai/token","device_authorization_endpoint":"https://auth.x.ai/device"}`))}, nil
				})
				m, dir := machine{}, t.TempDir()
				store := accounts.CodexStore{Dir: filepath.Join(dir, "codex", "accounts")}
				kimi := agentkimi.Store{Path: filepath.Join(dir, "none.json"), ManagedDir: filepath.Join(dir, "kimi")}
				grok := agentgrok.Store{Path: filepath.Join(dir, "grok.json")}
				key, _, err := store.AddProviderAPIKey(p.Name, "work", "a-key")
				soon := time.Now().Add(5 * time.Second) // so the first act that uses the login renews it
				switch {
				case err != nil:
				case p.Name == accounts.ProviderKimi:
					m.login, err = kimi.SaveManagedCredential("work", agentkimi.CredentialInfo{AccessToken: "old", RefreshToken: "r", OAuthDeviceID: strings.Repeat("a", 32), ExpiresAt: soon})
				case p.Name == accounts.ProviderGrok:
					m.login, err = grok.SaveCredential(agentgrok.CredentialInfo{AccessToken: "old", RefreshToken: "r", ExpiresAt: soon})
				case p.Name == accounts.ProviderQwenToken:
					err = agentqwen.SaveConsoleCredentialIn(agentqwen.ConsoleRootForStore(store), key.Email, agentqwen.ConsoleCredential{AccessToken: "console"})
				}
				if err != nil {
					t.Fatal(err)
				}
				if m.ref, err = OpenAccountRefWithSources(t.Context(), store, agentclaude.Store{Dir: filepath.Join(dir, "claude")}, &http.Client{Transport: nobody}, []OAuthAccountSource{kimi, grok}); err != nil {
					t.Fatal(err)
				}
				sessions, err := session.NewStore(filepath.Join(dir, "sessions.json"))
				if err != nil {
					t.Fatal(err)
				}
				server := Server{AccountRef: m.ref, Sessions: sessions, Transport: nobody, MaxBodyBytes: 1024}
				if addressed {
					server.ProviderUpstreams = set
				}
				m.turns = server.Handler()
				act.do(m)
				if p.KeyPage == providers.NotAsked && act.what == "a reading" {
					if len(asked) != 0 {
						t.Errorf("%s asks its provider nothing but turns, and %v went out", p.Name, asked)
					}
					continue
				}
				if addressed && len(asked) == 0 {
					t.Errorf("%s of %s asked nobody although it has an address, so this test shows nothing for it", act.what, p.Name)
				}
				if !addressed && len(asked) != 0 {
					t.Errorf("%s of %s, which has no address, asked %v", act.what, p.Name, asked)
				}
			}
		}
	}
}

// A provider that somebody declared is one address for turns. He said nothing of a page that opens for a good key, so his key
// goes out with his turns alone.
func TestAReadingSendsNoKeyToADeclaredProvider(t *testing.T) {
	declaresNothing(t)
	if err := providers.Declare([]providers.Declared{{Name: "mine", Address: "https://mine.test/v1"}}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(dir, "codex", "accounts")}
	if _, _, err := store.AddProviderAPIKey("mine", "work", "a-key"); err != nil {
		t.Fatal(err)
	}
	ref, err := OpenAccountRef(store, agentclaude.Store{Dir: filepath.Join(dir, "claude")}, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("a reading asked %s", r.URL)
		return nil, http.ErrHandlerTimeout
	})})
	if err != nil {
		t.Fatal(err)
	}
	if got := ref.UsageStatuses(t.Context()); len(got) != 1 || got[0].Provider != "mine" {
		t.Errorf("the key's row is %+v", got)
	}
}

package proxy

import (
	"cmp"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

func opencodeProviderTestServer(t *testing.T, account accounts.Account, provider accounts.Provider, upstreamRaw string) Server {
	t.Helper()
	upstream, err := url.Parse(upstreamRaw)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := Server{
		Accounts:     []accounts.Account{account},
		Sessions:     store,
		MaxBodyBytes: 1024,
	}
	// Resolve through the registry so a newly registered provider is testable
	// without editing this helper, and so an entry whose Upstream accessor reads
	// the wrong field fails loudly instead of silently routing nowhere.
	entry, ok := keyedProviderFor(provider)
	if !ok {
		t.Fatalf("unsupported provider %s", provider)
	}
	switch entry.Provider {
	case accounts.ProviderKimi:
		server.KimiUpstream = upstream
	case accounts.ProviderZAI:
		server.ZAIUpstream = upstream
	case accounts.ProviderOpenRouter:
		server.OpenRouterUpstream = upstream
	case accounts.ProviderDeepSeek:
		server.DeepSeekUpstream = upstream
	case accounts.ProviderTogether:
		server.TogetherUpstream = upstream
	case accounts.ProviderFireworks:
		server.FireworksUpstream = upstream
	case accounts.ProviderOpenCodeZen:
		server.OpenCodeZenUpstream = upstream
	case accounts.ProviderGrok:
		server.GrokUpstream = upstream
	case accounts.ProviderQwen:
		server.QwenUpstream = upstream
	case accounts.ProviderQwenToken:
		server.QwenTokenUpstream = upstream
	case accounts.ProviderQwenAnthropic:
		server.QwenAnthropicUpstream = upstream
	default:
		t.Fatalf("no upstream field wired for provider %s", provider)
	}
	if entry.Upstream(server, account.AuthMode) != upstream {
		t.Fatalf("provider %s upstream accessor does not read the field this helper set", provider)
	}
	return server
}

// Where a turn of each vendor goes. A version in its base address is not said twice, one that the base lacks stays, and Qwen's
// Anthropic page keeps the client's. The client's own key goes nowhere.
func TestHandlerRoutesEachVendorsTurn(t *testing.T) {
	for _, c := range []struct {
		provider     accounts.Provider
		base, to, at string
		keyHeader    bool // the vendor takes its key in X-Api-Key too
	}{
		{accounts.ProviderKimi, "/coding/v1", "/kimi/messages", "/coding/v1/messages", true},
		{accounts.ProviderKimi, "", "/kimi/v1/messages", "/v1/messages", true},
		{accounts.ProviderZAI, "/api/coding/paas/v4", "/zai/chat/completions", "/api/coding/paas/v4/chat/completions", false},
		{accounts.ProviderOpenRouter, "/api/v1", "/openrouter/chat/completions", "/api/v1/chat/completions", false},
		{accounts.ProviderOpenRouter, "/api/v1", "/openrouter/v1/chat/completions", "/api/v1/chat/completions", false},
		{accounts.ProviderOpenRouter, "", "/openrouter/v1/chat/completions", "/v1/chat/completions", false},
		{accounts.ProviderGrok, "/v1", "/grok/chat/completions", "/v1/chat/completions", false},
		{accounts.ProviderGrok, "/v1", "/grok/v1/chat/completions", "/v1/chat/completions", false},
		{accounts.ProviderQwen, "/v1", "/qwen/v1/chat/completions", "/v1/chat/completions", false},
		{accounts.ProviderQwenAnthropic, "/apps/anthropic", "/qwen-anthropic/v1/messages", "/apps/anthropic/v1/messages", false},
		{accounts.ProviderDeepSeek, "/v1", "/deepseek/chat/completions", "/v1/chat/completions", false},
		{accounts.ProviderTogether, "/v1", "/together/chat/completions", "/v1/chat/completions", false},
		{accounts.ProviderFireworks, "/v1", "/fireworks/chat/completions", "/v1/chat/completions", false},
		{accounts.ProviderOpenCodeZen, "/v1", "/" + string(accounts.ProviderOpenCodeZen) + "/chat/completions", "/v1/chat/completions", false},
	} {
		var got *http.Request
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r
			w.WriteHeader(http.StatusNoContent)
		}))
		handler := opencodeProviderTestServer(t, accounts.Account{ID: string(c.provider) + ":main", Provider: c.provider,
			AuthMode: accounts.AuthModeAPIKey, Token: "vendor-key"}, c.provider, upstream.URL+c.base).Handler()
		req := requestFromHere(http.MethodPost, c.to, strings.NewReader(`{"model":"test"}`))
		req.Header.Set("X-Api-Key", "client-key")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		upstream.Close()
		if rec.Code != http.StatusNoContent || got == nil {
			t.Errorf("%s: %d %s", c.to, rec.Code, rec.Body)
			continue
		}
		wantKey := map[bool]string{true: "vendor-key"}[c.keyHeader]
		if got.URL.Path != c.at || got.Header.Get("Authorization") != "Bearer vendor-key" || got.Header.Get("X-Api-Key") != wantKey {
			t.Errorf("%s at a base of %q goes to %s, want %s; its own key is shown: %v, in X-Api-Key: %v", c.to, c.base, got.URL.Path, c.at,
				got.Header.Get("Authorization") == "Bearer vendor-key", got.Header.Get("X-Api-Key") == wantKey)
		}
		if anthropic := got.Header.Get("Anthropic-Version") != ""; anthropic != (c.provider == accounts.ProviderKimi) && c.provider != accounts.ProviderQwenAnthropic {
			t.Errorf("%s says a version of Anthropic's: %v", c.to, anthropic)
		}
	}
}

// A Grok login and a Grok key have an address each. The login's names the subscription and the model, and what a client says of
// either goes nowhere.
func TestHandlerRoutesGrokOAuthToTheSubscriptionUpstream(t *testing.T) {
	for mode, want := range map[accounts.AuthMode][3]string{
		accounts.AuthModeOAuth:  {"subscription", "xai-grok-cli", "grok-4"},
		accounts.AuthModeAPIKey: {"keys", "", ""},
	} {
		var got [3]string
		address := func(name string) string {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got = [3]string{name, r.Header.Get("X-XAI-Token-Auth"), r.Header.Get("X-Grok-Model-Override")}; r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer grok-secret" {
					t.Errorf("%s: the turn goes to %s, with its account's secret: %v", mode, r.URL.Path, r.Header.Get("Authorization") == "Bearer grok-secret")
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
			}))
			t.Cleanup(upstream.Close)
			return upstream.URL + "/v1"
		}
		server := opencodeProviderTestServer(t, accounts.Account{ID: "grok:main", Provider: accounts.ProviderGrok, AuthMode: accounts.AuthModeAPIKey, Token: "grok-secret"}, accounts.ProviderGrok, address("keys"))
		server.Accounts[0].AuthMode = mode
		server.GrokSubscriptionUpstream = mustParseURL(t, address("subscription"))
		req := requestFromHere(http.MethodPost, "/grok/v1/chat/completions", strings.NewReader(`{"model":"grok-4"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-XAI-Token-Auth", "spoofed")
		req.Header.Set("X-Grok-Model-Override", "spoofed-model")
		rec := httptest.NewRecorder()
		if server.Handler().ServeHTTP(rec, req); rec.Code != http.StatusOK || got != want {
			t.Errorf("%s: %d, and the vendor saw %v, want %v", mode, rec.Code, got, want)
		}
	}
}

func TestSessionLeaseInfersBareQwenFromAvailablePlanPool(t *testing.T) {
	tokenPlan := accounts.Account{ID: "qwen-token:main", Provider: accounts.ProviderQwenToken}
	codingPlan := accounts.Account{ID: "qwen:main", Provider: accounts.ProviderQwen}
	sharedAnthropic := accounts.Account{ID: "qwen-token:anthropic", Provider: accounts.ProviderQwenAnthropic}

	for _, test := range []struct {
		name     string
		provider string
		model    string // "" for a bare Qwen one
		pool     []accounts.Account
		want     accounts.Provider
	}{
		{name: "token plan only", pool: []accounts.Account{tokenPlan}, want: accounts.ProviderQwenToken},
		{name: "shared anthropic view only", pool: []accounts.Account{sharedAnthropic}, want: accounts.ProviderQwenToken},
		{name: "coding plan only", pool: []accounts.Account{codingPlan}, want: accounts.ProviderQwen},
		{name: "both prefer coding plan", pool: []accounts.Account{tokenPlan, codingPlan}, want: accounts.ProviderQwen},
		{name: "explicit coding plan is not redirected", provider: "qwen", pool: []accounts.Account{tokenPlan}, want: accounts.ProviderQwen},
		{name: "explicit token plan is preserved", provider: "qwen-token", pool: []accounts.Account{codingPlan}, want: accounts.ProviderQwenToken},
		{name: "explicit anthropic protocol is preserved", provider: "qwen-anthropic", pool: []accounts.Account{codingPlan, tokenPlan}, want: accounts.ProviderQwenAnthropic},
		{name: "no pool", want: accounts.ProviderQwen},
		{name: "another name of Qwen", provider: "dashscope", want: accounts.ProviderQwen},
		{name: "a third", provider: "modelstudio", want: accounts.ProviderQwen},
		{name: "a Grok model", model: "grok-4", want: accounts.ProviderGrok},
		{name: "another name of Grok", provider: "xai", model: "grok-4", want: accounts.ProviderGrok},
		{name: "a third of Grok", provider: "x-ai", model: "grok-4", want: accounts.ProviderGrok},
		{name: "another vendor's model", provider: "grok", model: "openai/gpt-5"},
	} {
		t.Run(test.name, func(t *testing.T) {
			asked := cmp.Or(test.model, "qwen3-coder-plus")
			provider, model, err := sessionLeaseProviderForAccounts(test.provider, asked, test.pool)
			if test.want == "" {
				if err == nil {
					t.Fatalf("%s gives a lease for %s", test.provider, asked)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if provider != test.want || model != asked {
				t.Fatalf("got (%q, %q), want (%q, %q)", provider, model, test.want, asked)
			}
		})
	}
}

// The Token Plan is a different subscription from the Coding Plan, with its own
// key and its own host, so both must be able to serve at once rather than the
// operator choosing one. The Token Plan base ends in /compatible-mode/v1, so a
// client's own /v1 still has to collapse.
func TestHandlerRoutesQwenTokenPlanAlongsideCodingPlan(t *testing.T) {
	var codingHits, tokenHits int
	coding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		codingHits++
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("coding-plan path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-sp-coding" {
			t.Fatal("upstream did not receive the expected Qwen Coding Plan credential")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer coding.Close()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits++
		if r.URL.Path != "/compatible-mode/v1/chat/completions" {
			t.Fatalf("token-plan path = %q, want /compatible-mode/v1/chat/completions", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-token-plan" {
			t.Fatal("upstream did not receive the expected Qwen Token Plan credential")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer token.Close()

	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := Server{
		Accounts: []accounts.Account{
			{ID: "qwen:coding", Provider: accounts.ProviderQwen, AuthMode: accounts.AuthModeAPIKey, Token: "sk-sp-coding"},
			{ID: "qwen-token:main", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "sk-token-plan"},
		},
		Sessions:          store,
		QwenUpstream:      mustParseURL(t, coding.URL+"/v1"),
		QwenTokenUpstream: mustParseURL(t, token.URL+"/compatible-mode/v1"),
		MaxBodyBytes:      1024,
	}
	handler := server.Handler()

	for path, wantHits := range map[string]*int{
		"/qwen/v1/chat/completions":       &codingHits,
		"/qwen-token/v1/chat/completions": &tokenHits,
	} {
		req := requestFromHere(http.MethodPost, path, strings.NewReader(`{"model":"qwen3.8-max"}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s status = %d body = %s", path, rec.Code, rec.Body.String())
		}
		if *wantHits != 1 {
			t.Fatalf("%s did not reach its own upstream exactly once", path)
		}
	}
}

// A sandbox that is given Qwen's Anthropic page needs Anthropic's variables, and one on the page beside it OpenAI's.
func TestALeaseForQwenSpeaksTheProtocolOfItsPage(t *testing.T) {
	for provider, variable := range map[accounts.Provider]string{accounts.ProviderQwenAnthropic: "ANTHROPIC_API_KEY", accounts.ProviderQwenToken: "OPENAI_API_KEY"} {
		server := opencodeProviderTestServer(t, accounts.Account{ID: string(provider) + ":main", Provider: provider,
			AuthMode: accounts.AuthModeAPIKey, Token: "sk-token-plan"}, provider, "https://qwen.test/v1")
		server.AdminToken = "service-admin-token"
		lease, _ := issueSessionLease(t, server.Handler(), string(provider), "qwen3.7-plus")
		both := lease.Environment["ANTHROPIC_API_KEY"] + lease.Environment["OPENAI_API_KEY"]
		if token := lease.Environment["CLOUDMUX_SUBROUTER_LEASE_TOKEN"]; both != token || lease.Environment[variable] != token || (lease.Pi.API == "anthropic-messages") != (variable == "ANTHROPIC_API_KEY") {
			t.Errorf("a lease for %s has not %s alone, or speaks %s", provider, variable, lease.Pi.API)
		}
	}
}

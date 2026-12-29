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
	"github.com/discordwell/subrouter/internal/providers"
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
	server.ProviderUpstreams = providers.Set{string(provider): upstream}
	return server
}

// Where a turn goes that is not as the story what-each-answer-does-to-a-turn-by-key has it: a client may leave the version out, and
// an address may have none, which then stays the client's. Kimi alone takes its key in X-Api-Key too, and there as well no client's
// own key goes along.
func TestHandlerRoutesEachVendorsTurn(t *testing.T) {
	for _, c := range []struct {
		provider     accounts.Provider
		base, to, at string
	}{
		{accounts.ProviderKimi, "/coding/v1", "/kimi/messages", "/coding/v1/messages"},
		{accounts.ProviderKimi, "", "/kimi/v1/messages", "/v1/messages"},
		{accounts.ProviderZAI, "/api/coding/paas/v4", "/zai/chat/completions", "/api/coding/paas/v4/chat/completions"},
		{accounts.ProviderOpenRouter, "", "/openrouter/v1/chat/completions", "/v1/chat/completions"},
		{accounts.ProviderQwenAnthropic, "/apps/anthropic", "/qwen-anthropic/v1/messages", "/apps/anthropic/v1/messages"},
	} {
		var got *http.Request
		upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r }))
		handler := opencodeProviderTestServer(t, accounts.Account{ID: string(c.provider) + ":main", Provider: c.provider,
			AuthMode: accounts.AuthModeAPIKey, Token: "vendor-key"}, c.provider, upstream.URL+c.base).Handler()
		req := requestFromHere(http.MethodPost, c.to, strings.NewReader(`{"model":"test"}`))
		req.Header.Set("X-Api-Key", "client-key")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		upstream.Close()
		if rec.Code != http.StatusOK || got == nil {
			t.Errorf("%s: %d %s", c.to, rec.Code, rec.Body)
			continue
		}
		kimi := c.provider == accounts.ProviderKimi
		if got.URL.Path != c.at || got.Header.Get("Authorization") != "Bearer vendor-key" || got.Header.Get("X-Api-Key") != map[bool]string{true: "vendor-key"}[kimi] {
			t.Errorf("%s at a base of %q goes to %s with %q in X-Api-Key, want %s", c.to, c.base, got.URL.Path, got.Header.Get("X-Api-Key"), c.at)
		}
		if kimi && got.Header.Get("Anthropic-Version") == "" {
			t.Errorf("%s says no version of Anthropic's", c.to)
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
		server.ProviderUpstreams["grok-subscription"] = mustParseURL(t, address("subscription"))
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

// Which provider a sandbox's lease is for, by what it asks for and what the pool has. OpenRouter's models are named with their vendor,
// and keep that name; for everybody else it names the provider.
func TestWhichProviderALeaseIsFor(t *testing.T) {
	const coder = "qwen3-coder-plus"
	coding, token, shared := accounts.ProviderQwen, accounts.ProviderQwenToken, accounts.ProviderQwenAnthropic
	for _, c := range []struct {
		provider, model string
		pool            []accounts.Provider
		want            accounts.Provider
		as              string // the model's name, if it is another
	}{
		{"", coder, []accounts.Provider{token}, token, ""},
		{"", coder, []accounts.Provider{shared}, token, ""},
		{"", coder, []accounts.Provider{coding}, coding, ""},
		{"", coder, []accounts.Provider{token, coding}, coding, ""},
		{"", coder, nil, coding, ""},
		{"qwen", coder, []accounts.Provider{token}, coding, ""},
		{"qwen-token", coder, []accounts.Provider{coding}, token, ""},
		{"qwen-anthropic", coder, []accounts.Provider{coding, token}, shared, ""},
		{"dashscope", coder, nil, coding, ""},
		{"", "grok-4", nil, accounts.ProviderGrok, ""},
		{"x-ai", "grok-4", nil, accounts.ProviderGrok, ""},
		{"grok", "openai/gpt-5", nil, "", ""},
		{"claude", "openai/gpt-5", nil, "", ""},
		{"claude", "anthropic/claude-opus-5", nil, accounts.ProviderClaude, "claude-opus-5"},
		{"openrouter", "anthropic/claude-opus-5", nil, accounts.ProviderOpenRouter, ""},
		{"", "openrouter/vendor-model", nil, accounts.ProviderOpenRouter, ""},
	} {
		var pool []accounts.Account
		for _, provider := range c.pool {
			pool = append(pool, accounts.Account{ID: string(provider), Provider: provider})
		}
		provider, model, err := sessionLeaseProviderForAccounts(c.provider, c.model, pool)
		if (err != nil) != (c.want == "") || err == nil && (provider != c.want || model != cmp.Or(c.as, c.model)) {
			t.Errorf("%q asks for %q with %v in the pool: %q, %q, %v, want %q", c.provider, c.model, c.pool, provider, model, err, c.want)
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

// No login goes over a wire in the clear, whatever address somebody set. It may to this machine.
func TestNoLoginGoesOverPlainHTTP(t *testing.T) {
	for address, safe := range map[string]bool{"https://openrouter.example/v1": true, "http://127.0.0.1:8080/v1": true, "http://[::1]:8080/v1": true, "http://localhost:8080/v1": true,
		"http://openrouter.example/v1": false, "https:///v1": false} {
		for name, server := range map[string]Server{"openrouter": {ProviderUpstreams: providers.Set{"openrouter": mustParseURL(t, address)}}, "ClaudeUpstream": {ClaudeUpstream: mustParseURL(t, address)}, "CodexUpstream": {CodexUpstream: mustParseURL(t, address)}} {
			if err := server.ValidateCredentialUpstreams(); (err == nil) != safe || err != nil && !strings.Contains(err.Error(), name) {
				t.Errorf("%s at %s: %v", name, address, err)
			}
		}
	}
}

// A key for somebody's own gateway is asked about there, and never at the vendor's.
func TestAKeyForAGatewayIsNotShownToTheVendor(t *testing.T) {
	for upstream, c := range map[string]struct {
		page   string
		vendor bool
	}{
		"": {"", false}, "https://api.kimi.com/coding/v1": {"https://api.kimi.com/coding/v1/models", true}, "https://API.KIMI.COM:443/gateway": {"https://API.KIMI.COM:443/gateway/models", true},
		"https://gateway.example/v1?tenant=alpha#x": {"https://gateway.example/v1/models?tenant=alpha", false}, "https://api.kimi.com:8443/v1": {"https://api.kimi.com:8443/v1/models", false}, "http://api.kimi.com/v1": {"http://api.kimi.com/v1/models", false},
	} {
		if page, vendor := ProviderHealthURL(accounts.ProviderKimi, upstream), providerUpstreamUsesDefaultAuthority(accounts.ProviderKimi, upstream); page != c.page || vendor != c.vendor {
			t.Errorf("a key at %q is tried at %q, and counts as the vendor's own: %v", upstream, page, vendor)
		}
	}
}

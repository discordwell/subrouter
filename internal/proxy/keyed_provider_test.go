package proxy

import (
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/providers"
)

func TestValidateCredentialUpstreamsRejectsNonLoopbackCleartext(t *testing.T) {
	t.Parallel()

	server := Server{
		ProviderUpstreams: providers.Set{"openrouter": mustParseURL(t, "http://openrouter.example/v1")},
	}
	if err := server.ValidateCredentialUpstreams(); err == nil || !strings.Contains(err.Error(), "openrouter") || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("ValidateCredentialUpstreams() error = %v, want OpenRouter HTTPS error", err)
	}
}

func TestValidateCredentialUpstreamsAllowsHTTPSAndLoopbackHTTP(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"https://openrouter.example/v1",
		"http://127.0.0.1:8080/v1",
		"http://[::1]:8080/v1",
		"http://localhost:8080/v1",
	} {
		t.Run(raw, func(t *testing.T) {
			server := Server{ProviderUpstreams: providers.Set{"openrouter": mustParseURL(t, raw)}}
			if err := server.ValidateCredentialUpstreams(); err != nil {
				t.Fatalf("ValidateCredentialUpstreams() error = %v", err)
			}
		})
	}
}

func TestValidateCredentialUpstreamsRejectsMissingHost(t *testing.T) {
	t.Parallel()

	server := Server{ProviderUpstreams: providers.Set{"openrouter": mustParseURL(t, "https:///v1")}}
	if err := server.ValidateCredentialUpstreams(); err == nil || !strings.Contains(err.Error(), "host") {
		t.Fatalf("ValidateCredentialUpstreams() error = %v, want missing-host error", err)
	}
}

func TestAPIKeyProviderListNamesEveryProvider(t *testing.T) {
	list := APIKeyProviderList()
	for _, want := range append([]string{"codex", "claude"}, keyedProviderNames()...) {
		if !strings.Contains(list, want) {
			t.Fatalf("provider list %q omits %q", list, want)
		}
	}
	if !strings.Contains(list, ", or ") {
		t.Fatalf("provider list %q should read as a sentence", list)
	}
}

func TestProviderHealthURLRequiresTheConfiguredUpstream(t *testing.T) {
	if got := ProviderHealthURL(accounts.ProviderQwenToken, ""); got != "" {
		t.Fatalf("unknown configured upstream produced health URL %q; this could disclose a gateway key", got)
	}
	if got := ProviderHealthURL(accounts.ProviderQwenToken, "https://gateway.example/v1"); got != "https://gateway.example/v1/models" {
		t.Fatalf("configured gateway health URL = %q", got)
	}
	if got := ProviderHealthURL(accounts.ProviderQwenToken, "https://gateway.example/v1?tenant=alpha#ignored"); got != "https://gateway.example/v1/models?tenant=alpha" {
		t.Fatalf("configured gateway health URL with query = %q", got)
	}
}

func TestProviderUpstreamUsesDefaultAuthority(t *testing.T) {
	for _, test := range []struct {
		name     string
		upstream string
		want     bool
	}{
		{name: "documented upstream", upstream: "https://api.kimi.com/coding/v1", want: true},
		{name: "explicit default port", upstream: "https://API.KIMI.COM:443/gateway", want: true},
		{name: "custom gateway", upstream: "https://custom.kimi.test/coding/v1", want: false},
		{name: "different port", upstream: "https://api.kimi.com:8443/coding/v1", want: false},
		{name: "cleartext", upstream: "http://api.kimi.com/coding/v1", want: false},
		{name: "missing", upstream: "", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := providerUpstreamUsesDefaultAuthority(accounts.ProviderKimi, test.upstream); got != test.want {
				t.Fatalf("providerUpstreamUsesDefaultAuthority(%q) = %v, want %v", test.upstream, got, test.want)
			}
		})
	}
}

// A provider that addresses models as vendor/model must keep the whole id,
// while every other provider keeps reading the leading segment as a provider
// selector.
func TestSessionLeaseProviderHonoursVendorPrefixedModels(t *testing.T) {
	provider, model, err := sessionLeaseProvider("claude", "anthropic/claude-opus-5")
	if err != nil || provider != accounts.ProviderClaude || model != "claude-opus-5" {
		t.Fatalf("got (%q, %q, %v), want (claude, claude-opus-5, nil)", provider, model, err)
	}
	if _, _, err := sessionLeaseProvider("claude", "openai/gpt-5"); err == nil {
		t.Fatal("a mismatched model provider must still be rejected")
	}

	provider, model, err = sessionLeaseProvider("openrouter", "anthropic/claude-opus-5")
	if err != nil {
		t.Fatalf("a vendor-prefixed model must be accepted: %v", err)
	}
	if provider != accounts.Provider("openrouter") || model != "anthropic/claude-opus-5" {
		t.Fatalf("got (%q, %q), want the vendor prefix preserved", provider, model)
	}
	provider, model, err = sessionLeaseProvider("", "openrouter/vendor-model")
	if err != nil || provider != accounts.Provider("openrouter") || model != "openrouter/vendor-model" {
		t.Fatalf("inferred provider got (%q, %q, %v), want the full vendor-prefixed model", provider, model, err)
	}
}

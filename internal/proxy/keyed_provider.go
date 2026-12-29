package proxy

import (
	"cmp"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
)

// ValidateCredentialUpstreams rejects configurations that could send a
// selected account credential over cleartext. HTTP remains available on
// loopback for local development and tests; every remote upstream must use
// HTTPS.
func (s Server) ValidateCredentialUpstreams() error {
	all := providers.Set{"Upstream": s.Upstream, "CodexUpstream": s.CodexUpstream, "APIUpstream": s.APIUpstream, "ClaudeUpstream": s.ClaudeUpstream}
	maps.Copy(all, s.ProviderUpstreams)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		if err := providers.Safe(name, all[name]); err != nil {
			return err
		}
	}
	return nil
}

// isKeyedProvider reports whether a provider is one of the table's.
func isKeyedProvider(provider accounts.Provider) bool {
	_, _, ok := providers.Find(provider)
	return ok
}

// APIKeyProviderForName resolves a provider named on the CLI or in an API
// payload. It is named by its door, so a plan with two keeps them apart.
func APIKeyProviderForName(name string) (accounts.Provider, bool) {
	_, door, ok := providers.Find(name)
	return accounts.Provider(door.Path), ok
}

func keyedProviderNames() (names []string) {
	for _, p := range providers.All() {
		for _, door := range p.Doors {
			names = append(names, door.Path)
		}
	}
	return names
}

// APIKeyProviderList renders the providers a user may name, for flag help and
// for the error returned when they name something else.
func APIKeyProviderList() string {
	names := append([]string{"codex", "claude"}, keyedProviderNames()...)
	return strings.Join(names[:len(names)-1], ", ") + ", or " + names[len(names)-1]
}

// accountProviderFor resolves which provider's accounts serve a request for
// this provider. Providers that share a subscription across protocol endpoints
// resolve to the one that owns the credential.
func accountProviderFor(provider accounts.Provider) accounts.Provider {
	if owner, _, ok := providers.Find(provider); ok {
		return owner.Name
	}
	return provider
}

// schedulerAccount keeps transport identity separate from quota identity. A
// Qwen Anthropic request must still route through the Anthropic upstream, but
// both protocols spend and load-balance the same Token Plan account pool.
func schedulerAccount(account accounts.Account) accounts.Account {
	account.Provider = accountProviderFor(account.Provider)
	return account
}

// SchedulerAccounts returns a copy whose providers are normalized to the
// credential owner used by quota scores and exhaustion state.
func SchedulerAccounts(accountsIn []accounts.Account) []accounts.Account {
	out := make([]accounts.Account, len(accountsIn))
	for i, account := range accountsIn {
		out[i] = schedulerAccount(account)
	}
	return out
}

// pickRoutingAccount is this daemon's own pick over candidates. It is the ONE
// placement ranking with no peers (PATCHES §31 D7): this daemon's own pick and a
// deciding daemon's cross-pool pick are the same function.
func pickRoutingAccount(scheduler selectacct.Scheduler, candidates []accounts.Account) (accounts.Account, error) {
	placement, err := placeHere(scheduler, candidates)
	if err != nil {
		return accounts.Account{}, err
	}
	return placement.Account, nil
}

func schedulerAccountProvider(provider accounts.Provider) accounts.Provider {
	return accountProviderFor(provider)
}

// providerUpstreamUsesDefaultAuthority reports whether a provider is asked at its own address, and not at a
// gateway that somebody put before it.
func providerUpstreamUsesDefaultAuthority(provider accounts.Provider, rawUpstream string) bool {
	_, door, ok := providers.Find(provider)
	upstream, err := url.Parse(strings.TrimSpace(rawUpstream))
	if !ok || err != nil || upstream.Hostname() == "" {
		return false
	}
	own, err := url.Parse(door.Key)
	return err == nil && strings.EqualFold(upstream.Scheme, own.Scheme) &&
		strings.EqualFold(upstream.Hostname(), own.Hostname()) &&
		effectiveURLPort(upstream) == effectiveURLPort(own)
}

func effectiveURLPort(value *url.URL) string {
	if port := value.Port(); port != "" {
		return port
	}
	return map[string]string{"https": "443", "http": "80"}[strings.ToLower(value.Scheme)]
}

// ProviderHealthURL returns the URL that proves a key still works. The caller
// must supply the actual configured upstream: silently falling back to a vendor
// default can disclose a gateway-specific credential to an unrelated host.
func ProviderHealthURL(provider accounts.Provider, upstream string) string {
	owner, _, ok := providers.Find(provider)
	parsed, err := url.Parse(strings.TrimSpace(upstream))
	if !ok || err != nil || parsed.Scheme == "" || parsed.Host == "" || owner.KeyPage == providers.NotAsked {
		return ""
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + cmp.Or(owner.KeyPage, "/models")
	parsed.RawPath = ""
	parsed.Fragment = ""
	return parsed.String()
}

// ProviderEndpoints lists every path prefix served by one provider's
// credential, so a subscription reachable over two protocols reads as one
// account rather than two.
func ProviderEndpoints(provider accounts.Provider) []string {
	owner, _, _ := providers.Find(provider)
	paths := make([]string, 0, 2)
	for _, door := range owner.Doors {
		paths = append(paths, "/"+door.Path)
	}
	sort.Strings(paths)
	return paths
}

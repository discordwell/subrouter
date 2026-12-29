package proxy

import (
	"context"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/session"
)

func oauthAccounts(all []accounts.Account) []accounts.Account {
	filtered := make([]accounts.Account, 0, len(all))
	for _, account := range all {
		if account.AuthMode == accounts.AuthModeOAuth {
			filtered = append(filtered, account)
		}
	}
	return filtered
}

func providerForAgent(agentType string) accounts.Provider {
	switch session.NormalizeAgentType(agentType) {
	case "claude":
		return accounts.ProviderClaude
	default:
		return accounts.ProviderCodex
	}
}

func providerForRequest(agentType, path string) accounts.Provider {
	if provider, ok := providerForPath(path); ok {
		return provider
	}
	return providerForAgent(agentType)
}

func agentTypeForProviderSession(agentType string, provider accounts.Provider) string {
	if isKeyedProvider(provider) {
		return string(provider)
	}
	return agentType
}

func providerForPath(path string) (accounts.Provider, bool) {
	_, door, ok := providers.Behind(path)
	return accounts.Provider(door.Path), ok
}

// mayServe is the accounts of provider that a turn may go to which names none. A key that costs money is among them only where
// somebody has said so, and then it stands after every plan and every credit (budget.Paid).
func (s Server) mayServe(ctx context.Context, provider accounts.Provider) []accounts.Account {
	all := filterAccountsForProvider(s.accountListContext(ctx), provider)
	if s.pays(provider) {
		return all
	}
	return slices.DeleteFunc(all, providers.PaidKey)
}

// pays is whether a turn of provider may cost money by use. Whoever has a key and no plan of it has nothing else to serve with.
func (s Server) pays(provider accounts.Provider) bool {
	return config.InForce().Pays(func() bool { return s.hasPlan(provider) })
}

// hasPlan is whether a machine has a plan of provider. A box that has not said yet what it has may have one, and money that is spent
// does not come back.
func (s Server) hasPlan(provider accounts.Provider) bool {
	isPlan := func(account accounts.Account) bool { return !providers.PaidKey(account) }
	if slices.ContainsFunc(filterAccountsForProvider(s.accountList(), provider), isPlan) {
		return true
	}
	return slices.ContainsFunc(s.peers(), func(p *RemotePool) bool {
		page := p.cachedUsage()
		return page.At.IsZero() || slices.ContainsFunc(page.Rows, func(row AccountUsageStatus) bool {
			return accountProviderFor(row.Provider) == accountProviderFor(provider) && row.AuthMode != accounts.AuthModeAPIKey
		})
	})
}

func filterAccountsForProvider(all []accounts.Account, provider accounts.Provider) []accounts.Account {
	// A provider that shares a subscription with another selects that
	// provider's accounts, so one stored credential serves both. The selected
	// account is stamped with the requested provider, because everything
	// downstream — upstream selection, path rewriting, auth — must follow the
	// endpoint the client asked for, not the one that owns the credential.
	// Leaving the owner's provider on it routes an Anthropic-protocol request
	// through the OpenAI upstream and its path rules, which 404s.
	// Providers that share a subscription form one credential group, named by
	// the provider that owns it. Matching on the group rather than the exact
	// name means one stored key serves every protocol endpoint, and a key added
	// against the endpoint a user actually calls is not silently orphaned.
	credentialProvider := accountProviderFor(provider)
	filtered := make([]accounts.Account, 0, len(all))
	legacy := make([]accounts.Account, 0)
	for _, account := range all {
		if account.Provider != "" && accountProviderFor(account.Provider) == credentialProvider {
			account.Provider = provider
			filtered = append(filtered, account)
			continue
		}
		if account.Provider == "" {
			legacy = append(legacy, account)
		}
	}
	if len(filtered) > 0 {
		return filtered
	}
	// Built-in Codex and Claude routing historically accepted provider-less
	// static accounts. Keyed pools must never inherit them.
	// Stamp the requested built-in provider before returning: downstream paths
	// such as WebSocket failure classification cannot reinterpret an empty value.
	if isKeyedProvider(provider) {
		return nil
	}
	for i := range legacy {
		legacy[i].Provider = provider
	}
	return legacy
}

func accountProviderOrCodex(account accounts.Account) accounts.Provider {
	if account.Provider == "" {
		return accounts.ProviderCodex
	}
	return account.Provider
}

func (s Server) accountList() []accounts.Account {
	return s.accountListContext(context.Background())
}

func (s Server) accountListContext(ctx context.Context) []accounts.Account {
	accounts, _ := s.accountListSnapshotContext(ctx)
	return accounts
}

func (s Server) accountListSnapshotContext(ctx context.Context) ([]accounts.Account, uint64) {
	out := append([]accounts.Account(nil), s.Accounts...)
	if s.AccountRef != nil {
		reloaded, _, err := s.AccountRef.reloadIfDiskGenerationChanged(ctx)
		if err != nil && s.Logger != nil {
			s.Logger.Warn("account state generation reload failed", "error", err)
		}
		if reloaded {
			// reloadIfDiskGenerationChanged releases the cross-process lock
			// before returning; cache invalidation must not invert that lock
			// against a concurrent usage refresh.
			s.AccountRef.InvalidateUsageStatusCache()
		}
		loaded, generation := s.AccountRef.Snapshot()
		if reloaded && s.SchedulerRef != nil {
			s.SchedulerRef.AdvanceAccountGenerationWithAccounts(generation, SchedulerAccounts(loaded))
		}
		out = append(out, loaded...)
		return out, generation
	}
	return out, 0
}

func findAccount(haystack []accounts.Account, id string) (accounts.Account, bool) {
	if i := accountIndex(haystack, strings.TrimSpace(id), nil); i >= 0 {
		return haystack[i], true
	}
	return accounts.Account{}, false
}

// accountIndex returns the index of the account that id selects among those
// keep accepts (nil keeps all), or -1. An exact ID match wins over a label or
// API-key-name match anywhere in the list: an owner-keyed Codex record
// ("codex-owner-<hash>") is labeled with its bare login email, which is also
// the ID of a legacy record for that email, so a first-match scan could
// return or overwrite the owner-keyed record when the legacy one was meant.
func accountIndex(haystack []accounts.Account, id string, keep func(accounts.Account) bool) int {
	if id == "" {
		return -1
	}
	fallback := -1
	for i, account := range haystack {
		if keep != nil && !keep(account) {
			continue
		}
		if strings.EqualFold(account.ID, id) {
			return i
		}
		if fallback < 0 && accountMatches(account, id) {
			fallback = i
		}
	}
	return fallback
}

// sameProvider reports whether two providers refer to the same upstream,
// treating the empty provider as Codex (its historical default). Account-list
// mutations must compare provider too: a Codex account and a Claude account
// routinely share the same ID (a Codex email equals a Claude profile name), so
// matching by ID alone let one provider's refresh overwrite the other's entry,
// dropping the Codex account from selection entirely.
func sameProvider(a, b accounts.Provider) bool {
	if a == "" {
		a = accounts.ProviderCodex
	}
	if b == "" {
		b = accounts.ProviderCodex
	}
	return a == b
}

func sameCredentialProvider(a, b accounts.Provider) bool {
	if a == "" {
		a = accounts.ProviderCodex
	}
	if b == "" {
		b = accounts.ProviderCodex
	}
	return schedulerAccountProvider(a) == schedulerAccountProvider(b)
}

func accountMatches(account accounts.Account, id string) bool {
	if id == "" {
		return false
	}
	if strings.EqualFold(account.ID, id) || strings.EqualFold(account.Label, id) {
		return true
	}
	if account.AuthMode == accounts.AuthModeAPIKey && strings.EqualFold(strings.TrimPrefix(account.ID, "apikey:"), id) {
		return true
	}
	return false
}

package proxy

import (
	"net/http"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

const codexModelCatalogSessionID = "internal:codex-model-catalog"

// Codex sticky keys keep only the text before the first ':'
// (session.BaseSessionID), so a pinned catalog session must not share the
// "internal:" prefix, and the account ID's own ':' is replaced, or every
// pinned catalog would collapse into the shared catalog session.
const codexPinnedModelCatalogSessionPrefix = "internal-codex-model-catalog-pin."

func codexPinnedModelCatalogSessionID(accountID string) string {
	return codexPinnedModelCatalogSessionPrefix + strings.ReplaceAll(accountID, ":", "_")
}

// Codex asks its provider for richer runtime metadata using client_version.
// The OpenAI API-key /models response has a different schema, so this request
// must use the ChatGPT OAuth upstream even when response traffic is pinned to
// an API-key account.
func codexModelCatalogRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet || strings.TrimSpace(r.URL.Query().Get("client_version")) == "" {
		return false
	}
	return r.URL.Path == "/models" || r.URL.Path == "/v1/models"
}

// codexDefaultCatalogClientVersion stands in for the client_version query
// parameter when a caller lists Codex models without one. Codex itself always
// sends it; curl, health monitors and OpenAI SDK clients do not.
const codexDefaultCatalogClientVersion = "0.162.0"

// ensureCodexCatalogClientVersion adds client_version to a model list bound
// for the ChatGPT Codex backend. chatgpt.com/backend-api/codex/models requires
// it and answers 400 "client_version Field required" without it, while the
// OpenAI API /v1/models that an API-key account reaches takes no such
// parameter, so only OAuth-bound requests are changed. A caller's own value is
// kept.
func ensureCodexCatalogClientVersion(r *http.Request, account accounts.Account) {
	if r == nil || r.URL == nil || r.Method != http.MethodGet || account.AuthMode != accounts.AuthModeOAuth || r.URL.Path != "/models" {
		return
	}
	query := r.URL.Query()
	if strings.TrimSpace(query.Get("client_version")) != "" {
		return
	}
	query.Set("client_version", codexDefaultCatalogClientVersion)
	r.URL.RawQuery = query.Encode()
}

// codexCatalogCallerAccount maps an unpinned catalog request to the pool
// account whose ChatGPT workspace the caller is signed in to. Codex sends its
// own login's ChatGPT-Account-ID (the workspace ID), and a plain client
// (openai_base_url) cannot add a pin header, so without this a Pro 500 user
// sees only the tiers of an arbitrary pool account. A workspace ID that
// several logins share is ambiguous and is ignored, unless exactly one of the
// records is owner-keyed. Pinning by header is already open to every caller,
// so this grants nothing new.
func (s Server) codexCatalogCallerAccount(r *http.Request) (accounts.Account, bool) {
	callerAccountID := strings.TrimSpace(r.Header.Get("ChatGPT-Account-ID"))
	if callerAccountID == "" {
		return accounts.Account{}, false
	}
	var all, owners []accounts.Account
	for _, account := range oauthAccounts(filterAccountsForProvider(s.accountListContext(r.Context()), accounts.ProviderCodex)) {
		if account.AccountID == callerAccountID {
			all = append(all, account)
			if strings.HasPrefix(account.ID, "codex-owner-") {
				owners = append(owners, account)
			}
		}
	}
	// A legacy record can survive next to its owner-keyed replacement for the
	// same login; the owner-keyed record is the canonical one.
	switch {
	case len(all) == 1:
		return all[0], true
	case len(owners) == 1:
		return owners[0], true
	}
	return accounts.Account{}, false
}

// Entitlements differ per subscription (only some plans list the Ultrafast
// tier), so a caller pinned to an OAuth account gets that account's catalog
// under its own catalog session. The pin resolves among OAuth records only, so
// an API-key pin that shares a label with an OAuth record uses that record;
// any other API-key pin is dropped and the shared catalog session picks an
// OAuth account. A pinned refresh failure is final, like pinned /responses
// traffic, and Codex falls back to its bundled catalog. The second result is
// the pinned OAuth account ID, or empty.
func (s Server) codexModelCatalogRoutingRequest(r *http.Request) (*http.Request, string) {
	if forced, present, err := session.ExtractAccountIDWithPresence(r); err == nil && present && forced != "" {
		available := oauthAccounts(filterAccountsForProvider(s.accountListContext(r.Context()), accounts.ProviderCodex))
		if account, ok := findAccount(available, forced); ok {
			request := r.Clone(r.Context())
			request.Header = r.Header.Clone()
			request.Header.Del("X-Subrouter-Model")
			request.Header.Del("X-Model")
			return request, account.ID
		}
	}
	if account, ok := s.codexCatalogCallerAccount(r); ok {
		request := r.Clone(r.Context())
		request.Header = r.Header.Clone()
		// The target header too: the catalog is never placed, so a peer's
		// targeted forward must not pin it (PATCHES §31).
		for _, header := range []string{"X-Subrouter-Account-ID", "X-Subrouter-Account", "X-Subrouter-Target-Account", "X-Subrouter-Model", "X-Model"} {
			request.Header.Del(header)
		}
		// A preference, not a pin: an exhausted caller account or a failed
		// refresh falls back to the pool instead of failing the catalog.
		request.Header.Set("X-Subrouter-Preferred-Account-ID", account.ID)
		return request, account.ID
	}
	request := r.Clone(r.Context())
	request.Header = r.Header.Clone()
	for _, header := range []string{
		"X-Subrouter-Account-ID",
		"X-Subrouter-Account",
		"X-Subrouter-Target-Account",
		"X-Subrouter-Model",
		"X-Model",
	} {
		request.Header.Del(header)
	}
	return request, ""
}

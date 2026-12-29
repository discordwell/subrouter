package proxy

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/internal/relay"
)

// stripClientAcceptEncoding removes the client's Accept-Encoding from an
// outbound HTTP request. Go's transport then offers gzip itself and decodes
// the response transparently, so every body inspector sees plain bytes and the
// client gets an identity body. Forwarding Claude Code's "gzip, deflate, br,
// zstd" let the provider compress, and the one inspector a session's pin
// depends on -- the streamed terminal-event check that commits a provisional
// move (newSessionCommitSSEReadCloser) -- never found message_stop in the
// compressed bytes: a session evicted from a spent account re-picked on every
// turn and never moved (PATCHES §25). Upstream's 55ead07 (#439) makes the same
// cut, for its overload peek and token usage. WebSocket upgrades keep their
// headers; frames are not HTTP-encoded.
func stripClientAcceptEncoding(headers http.Header) {
	headers.Del("Accept-Encoding")
}

func stripOutboundForwardingHeaders(headers http.Header) {
	headers.Del("Forwarded")
	headers.Del("X-Forwarded-For")
	headers.Del("X-Forwarded-Host")
	headers.Del("X-Forwarded-Proto")
	headers.Del("X-Forwarded-Ssl")
	headers.Del("X-Real-IP")
}

// Response headers naming where a request was actually served.
//
// These exist because the session store answers a different question: it
// records the account LOCAL selection chose, which for a delegated request is
// a placeholder the request never touched. Stamping the answer on the response
// makes it true per request rather than inferred, and it survives one forward
// hop -- the peer stamps its own account, we relabel the pool as remote.
const (
	subrouterAccountHeader = relay.AccountHeader
	subrouterPoolHeader    = relay.PoolHeader
	subrouterPeerHeader    = relay.PeerHeader
)

func joinURLPath(basePath, requestPath string) string {
	if basePath == "" || basePath == "/" {
		if requestPath == "" {
			return "/"
		}
		return requestPath
	}
	if requestPath == "" || requestPath == "/" {
		return basePath
	}
	return strings.TrimRight(basePath, "/") + "/" + strings.TrimLeft(requestPath, "/")
}

const claudeOAuthBetaHeader = "oauth-2025-04-20"

func setAccountAuthHeaders(headers http.Header, account accounts.Account, model string) {
	headers.Set("Authorization", account.AuthorizationHeader())
	headers.Del("ChatGPT-Account-ID")
	if p, _, ok := providers.Find(account.Provider); ok {
		p.Authorize(headers, account, model)
		return
	}
	switch account.Provider {
	case accounts.ProviderClaude:
		if account.AuthMode == accounts.AuthModeAPIKey {
			headers.Del("Authorization")
			headers.Set("X-Api-Key", account.Token)
			removeCommaHeaderValue(headers, "Anthropic-Beta", claudeOAuthBetaHeader)
			return
		}
		headers.Del("X-Api-Key")
		ensureCommaHeaderValue(headers, "Anthropic-Beta", claudeOAuthBetaHeader)
	case accounts.ProviderCodex, "":
		if account.AccountID != "" {
			headers.Set("ChatGPT-Account-ID", account.AccountID)
		}
	}
}

func removeCommaHeaderValue(headers http.Header, key, value string) {
	values := headers.Values(key)
	if len(values) == 0 {
		return
	}
	kept := make([]string, 0, len(values))
	for _, existing := range values {
		for _, part := range strings.Split(existing, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" || strings.EqualFold(trimmed, value) {
				continue
			}
			kept = append(kept, trimmed)
		}
	}
	if len(kept) == 0 {
		headers.Del(key)
		return
	}
	headers.Set(key, strings.Join(kept, ","))
}

// ensureCommaHeaderValue appends a token without dropping repeated header
// values. Claude Code's auto-mode beta is an evolving capability marker, so a
// gateway must preserve every incoming value before adding its OAuth marker.
func ensureCommaHeaderValue(headers http.Header, key, value string) {
	values := headers.Values(key)
	if len(values) == 0 {
		headers.Set(key, value)
		return
	}
	for _, existing := range values {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), value) {
				return
			}
		}
	}
	parts := make([]string, 0, len(values)+1)
	for _, existing := range values {
		for _, part := range strings.Split(existing, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	parts = append(parts, value)
	headers.Set(key, strings.Join(parts, ","))
}

func (s Server) upstreamForRequest(path string, account accounts.Account) *url.URL {
	if s.Upstream != nil {
		return s.Upstream
	}
	if account.Provider == accounts.ProviderClaude {
		return s.ClaudeUpstream
	}
	if _, door, ok := providers.Find(account.Provider); ok {
		return door.Address(s.ProviderUpstreams, account.AuthMode == accounts.AuthModeOAuth)
	}
	if account.AuthMode == accounts.AuthModeAPIKey {
		return s.APIUpstream
	}
	if codexLivePath(path) {
		return s.APIUpstream
	}
	if chatGPTBackendPath(path) {
		return chatGPTBackendUpstream(s.CodexUpstream)
	}
	return s.CodexUpstream
}

func (s Server) pathForUpstream(path string, account accounts.Account) string {
	if s.Upstream != nil {
		return path
	}
	if path == "" {
		path = "/"
	}
	if account.Provider == accounts.ProviderClaude {
		return path
	}
	if _, door, ok := providers.Find(account.Provider); ok {
		return door.Behind(path, door.Address(s.ProviderUpstreams, account.AuthMode == accounts.AuthModeOAuth))
	}
	if account.AuthMode == accounts.AuthModeOAuth {
		if codexLivePath(path) {
			return path
		}
		if stripped, ok := stripChatGPTBackendPath(path); ok {
			return stripped
		}
	}
	if account.AuthMode == accounts.AuthModeAPIKey {
		if path == "/v1" || strings.HasPrefix(path, "/v1/") {
			return path
		}
		return "/v1" + path
	}
	if path == "/v1" {
		return "/"
	}
	if strings.HasPrefix(path, "/v1/") {
		return strings.TrimPrefix(path, "/v1")
	}
	return path
}

func chatGPTBackendUpstream(codexUpstream *url.URL) *url.URL {
	upstream := cloneURL(codexUpstream)
	if upstream == nil {
		return nil
	}
	path := strings.TrimRight(upstream.Path, "/")
	if strings.HasSuffix(path, "/backend-api/codex") {
		upstream.Path = strings.TrimSuffix(path, "/codex")
	}
	return upstream
}

func stripChatGPTBackendPath(path string) (string, bool) {
	const prefix = "/backend-api"
	if path == prefix {
		return "/", true
	}
	if strings.HasPrefix(path, prefix+"/") {
		return strings.TrimPrefix(path, prefix), true
	}
	return path, false
}

func cloneURL(value *url.URL) *url.URL {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

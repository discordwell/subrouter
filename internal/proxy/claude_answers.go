package proxy

import (
	"net/http"
	"sort"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

func (t usageLimitRetryTransport) headerConfirmedClaudeQuota429(response *http.Response) bool {
	return t.provider == accounts.ProviderClaude && response != nil && response.StatusCode == http.StatusTooManyRequests &&
		claudeResponseRejectedForPool(response.Header, t.poolModel)
}

// claudeOverloadStatus reports whether the upstream response is an
// Anthropic-side server failure (529 overloaded_error or another 5xx) worth
// retrying on the SAME account: it is not account-specific, so rotating
// accounts cannot help and would only burn the failover budget.
func claudeOverloadStatus(code int) bool {
	return code >= 500 && code <= 599
}

// claudeAccountUnusableStatus reports whether an upstream status means the
// selected Claude account cannot serve this request and subrouter should fail
// over to another account. 429 is quota exhaustion; 401 is a dead or expired
// OAuth token (Anthropic returns authentication_error); 403 is an org-level
// permission_error ("OAuth authentication is currently not allowed for this
// organization" — Anthropic disabling Claude Code subscription access for one
// account's org, observed live 2026-07-04). All are account-specific, so
// replaying the same request on a different account is the correct response
// instead of surfacing the failure to the client; before 403 was included, a
// sticky session pinned to an org-disabled account black-holed every request
// while the rest of the pool was healthy.
func claudeAccountUnusableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusUnauthorized || code == http.StatusForbidden
}

// claudeModelPoolWindowPrefixes are the unified-header window prefixes that
// meter a single model family rather than the whole account. 7d_oi is the
// hidden Fable/OAuth-apps weekly bucket.
var claudeModelPoolWindowPrefixes = []string{"7d_oi"}

// claudeRejectionIsModelPoolScoped reports whether a rejected response is
// attributable only to a model-scoped window: some pool window says rejected
// and no account-wide window does. Responses without per-window statuses are
// treated as account-wide (conservative). Before this, a wave of Fable traffic
// marked every account used up, and Opus and Sonnet had none left.
func claudeRejectionIsModelPoolScoped(header http.Header) bool {
	windowStatus := func(prefix string) string {
		return strings.ToLower(strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-"+prefix+"-status")))
	}
	poolRejected := false
	for _, prefix := range claudeModelPoolWindowPrefixes {
		if windowStatus(prefix) == "rejected" {
			poolRejected = true
			break
		}
	}
	if !poolRejected {
		return false
	}
	for _, prefix := range []string{"5h", "7d"} {
		if windowStatus(prefix) == "rejected" {
			return false
		}
	}
	return true
}

// claudeRejectionIsExplicitlyAccountWide distinguishes an authoritative
// account-window rejection from a bare unified rejection. Bare rejections are
// held to the request's model pool because Anthropic omits individual window
// statuses on some Fable/Opus responses. Credential and organization failures
// are intrinsically account-wide.
func claudeRejectionIsExplicitlyAccountWide(status int, header http.Header) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return true
	}
	for _, prefix := range []string{"5h", "7d"} {
		windowStatus := strings.ToLower(strings.TrimSpace(claudeHeaderGet(
			header, "anthropic-ratelimit-unified-"+prefix+"-status",
		)))
		if windowStatus == "rejected" {
			return true
		}
	}
	return false
}

// claudeUnifiedStatus returns the lowercased anthropic-ratelimit-unified-status
// header ("allowed" | "allowed_warning" | "rejected"), or "" when absent.
func claudeUnifiedStatus(header http.Header) string {
	return strings.ToLower(strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-status")))
}

// claudeResponseRejected reports whether Anthropic flagged the account as out of
// quota for this response, even if it answered 200 via overage.
func claudeResponseRejected(header http.Header) bool {
	if claudeUnifiedStatus(header) == "rejected" {
		return true
	}
	// Anthropic sometimes omits the aggregate status on a 429 while still
	// reporting an authoritative rejected account window. Treat those headers
	// as quota evidence too, so the controller can stop retrying a cooked pool.
	for _, prefix := range []string{"5h", "7d", "7d_oi"} {
		if strings.EqualFold(strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-"+prefix+"-status")), "rejected") {
			return true
		}
	}
	return false
}

// claudeQuotaWindowPrefixForPool maps the requested Claude model family to
// exactly one optional weekly quota window. Versioned models, aliases and
// extended-context names are normalized by the existing pool classifier.
func claudeQuotaWindowPrefixForPool(poolModel string) string {
	switch claudePoolModel(poolModel) {
	case agentclaude.FableFeature:
		return "7d_oi"
	case agentclaude.OpusFeature:
		return "7d_opus"
	case agentclaude.SonnetFeature:
		return "7d_sonnet"
	default:
		return ""
	}
}

// claudeResponseRejectedForPool never treats a *different model family's*
// rejected weekly bucket as failure of this request. In contrast, the
// account-wide windows and aggregate rejection always apply to the request.
// Provider status 429 is handled separately by claudeAccountUnusableStatus.
func claudeResponseRejectedForPool(header http.Header, poolModel string) bool {
	if claudeUnifiedStatus(header) == "rejected" {
		return true
	}
	for _, prefix := range []string{"5h", "7d"} {
		if strings.EqualFold(strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-"+prefix+"-status")), "rejected") {
			return true
		}
	}
	prefix := claudeQuotaWindowPrefixForPool(poolModel)
	return prefix != "" && strings.EqualFold(strings.TrimSpace(claudeHeaderGet(header, "anthropic-ratelimit-unified-"+prefix+"-status")), "rejected")
}

// claudeAccountExhaustedByResponseForPool reports whether an upstream response means the
// account is genuinely out of subscription quota and should be dropped from the
// routing scheduler (not merely failed over for this one request). The
// authoritative quota signal is the anthropic-ratelimit-unified-status header:
// "rejected" marks the account exhausted regardless of HTTP status, because
// Anthropic answers a depleted account with 200 via paid overage while still
// reporting rejected.
//
// A bare 429 with no unified-status header is NOT treated as exhaustion.
// Observed in production: healthy accounts (80-100% quota) return a headerless
// rate_limit_error 429 under short-window request bursts, and poisoning their
// routing score on that is wrong. Such a 429 still fails over
// (claudeAccountUnusableStatus is status-based), but genuine quota exhaustion is
// detected by the rejected header and the periodic usage-score refresh, not by a
// bare 429. A 401 is always a dead/expired token. A 403 is about the request
// unless its body names the organization (persistentAuthorizationDenialJSON),
// which the callers ask.
//
// A model-specific 429 quarantines the affected model pool until its actual
// reset, without exhausting unrelated Claude model families.
func claudeAccountExhaustedByResponseForPool(status int, header http.Header, poolModel string) bool {
	return status == http.StatusUnauthorized || claudeResponseRejectedForPool(header, poolModel)
}

func claudeHeaderGet(header http.Header, key string) string {
	if header == nil {
		return ""
	}
	return header.Get(key)
}

// claudeRateLimitHeaderFields extracts the upstream rate-limit headers Anthropic
// returns on a 429/401 (retry-after plus the anthropic-ratelimit-unified-*
// family) as flat key/value slog fields, so the genuine reset/remaining signal
// is captured in logs instead of being silently dropped.
func claudeRateLimitHeaderFields(header http.Header) []any {
	if header == nil {
		return nil
	}
	type kv struct{ key, value string }
	pairs := make([]kv, 0, len(header))
	for key, values := range header {
		lower := strings.ToLower(key)
		if lower == "retry-after" || strings.HasPrefix(lower, "anthropic-ratelimit") {
			pairs = append(pairs, kv{key: lower, value: strings.Join(values, ",")})
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].key < pairs[j].key })
	fields := make([]any, 0, len(pairs)*2)
	for _, pair := range pairs {
		fields = append(fields, pair.key, pair.value)
	}
	return fields
}

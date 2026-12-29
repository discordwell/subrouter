package proxy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/discordwell/subrouter/internal/accounts"
)

// logClaudeFailoverExhausted emits the single authoritative signal that a Claude
// rate-limit (or 401) is being returned to the client because failover gave up.
// "no alternate account" and a silent maxAttempts exhaustion are both failures
// from the client's view, but only the former was logged before, so a request
// that burned through maxAttempts while untried accounts still had quota failed
// invisibly. Monitoring keys on this one string; tried_accounts vs the account
// pool tells whether quota may have remained elsewhere.
func (t usageLimitRetryTransport) logClaudeFailoverExhausted(response *http.Response, accountID, reason string, attempt, maxAttempts, triedCount int) {
	if t.logger == nil || t.provider != accounts.ProviderClaude {
		return
	}
	status := 0
	if response != nil {
		status = response.StatusCode
	}
	t.logger.Warn("claude rate-limit returned to client after failover exhausted",
		"agent", t.agent,
		"session", t.session,
		"final_account", accountID,
		"reason", reason,
		"status", status,
		"attempts", attempt,
		"max_attempts", maxAttempts,
		"tried_accounts", triedCount,
		"method", t.method,
		"path", t.path,
		"upstream", t.upstream)
}

// logClaudeUnusableResponse logs the upstream rate-limit headers and a bounded
// body prefix for a Claude 429/401, then restores the body so a final-attempt
// response can still be returned to the client intact.
func (t usageLimitRetryTransport) logClaudeUnusableResponse(response *http.Response, accountID string) {
	if t.logger == nil || response == nil {
		return
	}
	t.logger.Warn("claude account unusable upstream response",
		append([]any{
			"agent", t.agent,
			"session", t.session,
			"account", accountID,
			"method", t.method,
			"path", t.path,
			"upstream", t.upstream,
			"status", response.StatusCode,
		}, claudeRateLimitHeaderFields(response.Header)...)...)
	// Keep response bodies out of logs. The classifier records only a safe
	// refusal class elsewhere, while the headers above retain reset evidence.
}

func (t usageLimitRetryTransport) logCodexUnusableResponse(response *http.Response, accountID string) {
	if t.logger == nil || response == nil {
		return
	}
	fields := []any{
		"agent", t.agent,
		"session", t.session,
		"account", accountID,
		"method", t.method,
		"path", t.path,
		"upstream", t.upstream,
		"pool_model", t.poolModel,
		"status", response.StatusCode,
		"retry_after", response.Header.Get("Retry-After"),
	}
	fields = append(fields, codexRateLimitHeaderFields(response.Header)...)
	fields = append(fields, codexErrorBodyFields(peekResponseBodyPrefix(response))...)
	t.logger.Warn("codex account unusable upstream response", fields...)
}

// noteOnCredits logs the first answer of each kind that an account gives once it goes on with its credits, without its body and
// without what its headers say: what OpenAI answers there is assumed (accounts.CreditsInfo.Left), and this is how it gets known.
func (s Server) noteOnCredits(account accounts.Account, way string, status int, header http.Header, body func() []byte) {
	if s.Logger == nil || s.AccountRef == nil || !s.scheduler().OnCredits(schedulerAccountProvider(account.Provider), account.ID) {
		return
	}
	var event map[string]any
	if body != nil {
		_ = json.Unmarshal(body(), &event)
	}
	code, _ := codexFailureCodeAndMessage(event)
	code = cmp.Or(code, codexFailureErrorType(event))
	if _, logged := s.AccountRef.creditAnswers.LoadOrStore(fmt.Sprint(way, status, code), true); logged {
		return
	}
	s.Logger.Info("the first answer of this kind from an account that goes on with its credits",
		"account", account.ID, "way", way, "status", status, "code", code, "limit", codexUsageLimitDetailsFromMap(event).RateLimitReachedType,
		"headers", strings.Join(slices.Sorted(maps.Keys(header)), " "))
}

// codexRateLimitHeaderFields returns the x-codex-* rate-limit headers, which
// carry only usage percentages, window lengths, reset times, and limit names.
func codexRateLimitHeaderFields(header http.Header) []any {
	var keys []string
	for key := range header {
		if strings.HasPrefix(strings.ToLower(key), "x-codex-") {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	fields := make([]any, 0, len(keys)*2)
	for _, key := range keys {
		fields = append(fields, strings.ToLower(key), truncateLogValue(header.Get(key)))
	}
	return fields
}

// codexErrorBodyFields extracts the error code and message from a Codex error
// envelope. Codex uses {"error":{"type"|"code","message",...}} for quota
// errors and {"detail":"..."} for request refusals.
func codexErrorBodyFields(body []byte) []any {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return []any{"error_body", "non_json"}
	}
	code, message := codexFailureCodeAndMessage(payload)
	if nested, ok := payload["error"].(map[string]any); ok && code == "" {
		code = strings.ToLower(strings.TrimSpace(stringField(nested, "type")))
	}
	if message == "" {
		message = strings.TrimSpace(stringField(payload, "detail"))
	}
	fields := []any{"error_code", truncateLogValue(code), "error_message", truncateLogValue(strings.Join(strings.Fields(message), " "))}
	if nested, ok := payload["error"].(map[string]any); ok {
		for _, key := range []string{"resets_in_seconds", "resets_at", "plan_type", "rate_limit_reached_type"} {
			// Scalars only: an object or array here is not a field this log
			// knows, and could carry anything.
			switch value := nested[key].(type) {
			case string:
				fields = append(fields, key, truncateLogValue(value))
			case float64, bool:
				fields = append(fields, key, value)
			}
		}
	}
	return fields
}

// codexErrorLogMaxBytes bounds a string taken from an upstream error body into
// a log line. Real refusal messages are a sentence or two; a gateway that
// answers with a whole HTML page or an echoed payload must not flood the log.
const codexErrorLogMaxBytes = 512

func truncateLogValue(value string) string {
	if len(value) <= codexErrorLogMaxBytes {
		return value
	}
	cut := codexErrorLogMaxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}

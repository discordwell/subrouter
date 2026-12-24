package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// codexFailureClass says who can fix a failed Codex turn, which decides where
// the proxy routes it.
type codexFailureClass int

const (
	// codexFailureNone: not a turn failure; forward it.
	codexFailureNone codexFailureClass = iota
	// codexFailureClient: the request's own fault (too long, flagged,
	// malformed). Every provider refuses it the same way, so it is forwarded
	// untouched.
	codexFailureClient
	// codexFailureQuota: this account is out. Mark it exhausted and reroute
	// so the next attempt lands on another account or the fallback.
	codexFailureQuota
	// codexFailureServer: the provider's fault, including every code this
	// proxy has never seen. Codex treats an unrecognized failure as the end
	// of the turn (or retries it into the same broken pool), so the default
	// for an unknown code is to absorb it and let the fallback try. If the
	// fallback cannot serve it, the original error still reaches the client.
	codexFailureServer
)

// codexTurnFailureClass classifies a Codex turn-failure event. Only
// failure-shaped payloads classify: a response.failed or error event, or one
// carrying an error object with a code. Everything else is codexFailureNone.
//
// The classifier below is upstream manaflow-ai/subrouter's #373 (e2cdd06,
// unchanged at c9303d3), ported as written (PATCHES section 27). It widens
// the old one for EVERY caller, not only the capacity failover: the
// websocket quota filter and server-class reroute, the usage-limit expiry,
// and the Azure/egress sniffs. An error object's type now stands in for a
// missing code (so {"error":{"type":"usage_limit_reached"}} is quota and
// {"error":{"type":"server_overloaded"}} is server), every invalid_* code and
// the invalid_request_error type are the client's (no longer rerouted), and a
// bare error object with only a message is failure-shaped. Codex CLI renders
// all of these the same way, so treating them alike is the point.
func codexTurnFailureClass(body []byte) codexFailureClass {
	class, _ := codexTurnFailure(body)
	return class
}

// codexTurnFailure classifies a failure payload and reports whether it names
// model capacity explicitly. The capacity flag is only ever set on a
// codexFailureServer class.
func codexTurnFailure(body []byte) (codexFailureClass, bool) {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return codexFailureNone, false
	}
	eventType := strings.ToLower(strings.TrimSpace(stringField(event, "type")))
	code, message := codexFailureCodeAndMessage(event)
	errorType := codexFailureErrorType(event)
	if code == "" {
		// OpenAI error objects often carry the identifier as the error type
		// (usage_limit_reached, invalid_request_error, server_overloaded).
		code = errorType
	}
	failureShaped := eventType == "response.failed" || eventType == "error" || code != "" ||
		(message != "" && codexFailureHasErrorObject(event))
	if !failureShaped {
		return codexFailureNone, false
	}
	switch code {
	// The request's own fault: same refusal from every provider.
	case "context_length_exceeded", "invalid_prompt", "bio_policy", "cyber_policy",
		"unknown_parameter", "unsupported_parameter", "unsupported_value",
		"invalid_encrypted_content", "invalid_request_error", "invalid_image",
		"invalid_base64", "image_parse_error":
		return codexFailureClient, false
	// This account is out; another one (or the fallback) can still serve.
	case "usage_limit_reached", "insufficient_quota", "usage_not_included",
		"quota_exceeded", "rate_limit_exceeded":
		return codexFailureQuota, false
	}
	if strings.HasPrefix(code, "invalid_") || errorType == "invalid_request_error" {
		return codexFailureClient, false
	}
	lower := strings.ToLower(message)
	if strings.Contains(lower, "context window") ||
		strings.Contains(lower, "context length") ||
		strings.Contains(lower, "maximum context") {
		return codexFailureClient, false
	}
	if usageLimitMessage(message) {
		return codexFailureQuota, false
	}
	return codexFailureServer, codexCapacityCode(code) || codexCapacityCode(errorType) || codexCapacityMessage(lower)
}

// codexCapacityCode is the set of codes Codex CLI renders as "Selected model
// is at capacity. Please try a different model."
func codexCapacityCode(code string) bool {
	switch code {
	case "server_is_overloaded", "server_overloaded", "slow_down", "overloaded_error":
		return true
	}
	return false
}

func codexCapacityMessage(lower string) bool {
	return strings.Contains(lower, "model is at capacity") ||
		strings.Contains(lower, "temporarily overloaded") ||
		strings.Contains(lower, "server is overloaded")
}

// codexFailureErrorType returns the type of the error object, at the top
// level's error or under response.error. The top-level type is the event type
// and is deliberately not read here.
func codexFailureErrorType(event map[string]any) string {
	if nested, ok := event["error"].(map[string]any); ok {
		if value := strings.ToLower(strings.TrimSpace(stringField(nested, "type"))); value != "" {
			return value
		}
	}
	if response, ok := event["response"].(map[string]any); ok {
		return codexFailureErrorType(response)
	}
	return ""
}

func codexFailureHasErrorObject(event map[string]any) bool {
	if _, ok := event["error"].(map[string]any); ok {
		return true
	}
	if response, ok := event["response"].(map[string]any); ok {
		return codexFailureHasErrorObject(response)
	}
	return false
}

// codexFailureCodeAndMessage digs the error code and message out of a failure
// event, whichever level they sit at: top level, under error, or under
// response.error.
func codexFailureCodeAndMessage(event map[string]any) (string, string) {
	code := strings.ToLower(strings.TrimSpace(stringField(event, "code")))
	message := strings.TrimSpace(stringField(event, "message"))
	for _, key := range []string{"error", "response"} {
		nested, ok := event[key].(map[string]any)
		if !ok {
			continue
		}
		nestedCode, nestedMessage := codexFailureCodeAndMessage(nested)
		if code == "" {
			code = nestedCode
		}
		if message == "" {
			message = nestedMessage
		}
	}
	return code, message
}

func usageLimitJSON(body []byte) bool {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return false
	}
	return usageLimitMap(event)
}

func credentialUnauthorizedJSON(body []byte) bool {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return false
	}
	return credentialUnauthorizedMap(event)
}

// persistentAuthorizationDenialJSON recognizes provider responses that say an
// OAuth credential is no longer permitted for its organization. This is
// account state, not a transient 403 or an expired access token.
func persistentAuthorizationDenialJSON(body []byte) bool {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return false
	}
	return persistentAuthorizationDenialMap(event)
}

func persistentAuthorizationDenialMap(event map[string]any) bool {
	for _, key := range []string{"type", "code", "error_code"} {
		value := strings.ToLower(strings.TrimSpace(stringField(event, key)))
		if value == "oauth_not_allowed_for_organization" || value == "oauth_not_allowed_for_org" {
			return true
		}
	}
	message := strings.ToLower(strings.TrimSpace(stringField(event, "message")))
	if strings.Contains(message, "oauth") && strings.Contains(message, "not allowed") && strings.Contains(message, "organization") {
		return true
	}
	for _, key := range []string{"error", "details", "response"} {
		if nested, ok := event[key].(map[string]any); ok && persistentAuthorizationDenialMap(nested) {
			return true
		}
	}
	return false
}

func responsePersistentAuthorizationDenial(response *http.Response) (bool, error) {
	if response == nil || response.StatusCode != http.StatusForbidden || response.Body == nil {
		return false, nil
	}
	body := response.Body
	prefix, err := io.ReadAll(io.LimitReader(body, usageLimitInspectMaxBytes+1))
	if err != nil {
		response.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(prefix), body), Closer: body}
		return false, err
	}
	if int64(len(prefix)) > usageLimitInspectMaxBytes {
		response.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(prefix), body), Closer: body}
		return false, nil
	}
	closeErr := body.Close()
	response.Body = io.NopCloser(bytes.NewReader(prefix))
	if closeErr != nil {
		return false, closeErr
	}
	return persistentAuthorizationDenialJSON(prefix), nil
}

func credentialUnauthorizedMap(event map[string]any) bool {
	for _, key := range []string{"type", "code"} {
		switch strings.ToLower(strings.TrimSpace(stringField(event, key))) {
		case "authentication_error",
			"unauthorized",
			"invalid_token",
			"invalid_api_key",
			"token_expired",
			"invalid_grant":
			return true
		}
	}
	message := strings.ToLower(strings.TrimSpace(stringField(event, "message")))
	if strings.Contains(message, "invalid authentication") ||
		strings.Contains(message, "invalid access token") ||
		strings.Contains(message, "token has expired") {
		return true
	}
	if nested, ok := event["error"].(map[string]any); ok {
		return credentialUnauthorizedMap(nested)
	}
	return false
}

func usageLimitMap(event map[string]any) bool {
	if usageLimitCode(stringField(event, "type")) || usageLimitCode(stringField(event, "code")) {
		return true
	}
	if usageLimitMessage(stringField(event, "message")) {
		return true
	}
	switch value := event["error"].(type) {
	case map[string]any:
		return usageLimitMap(value)
	case string:
		return usageLimitMessage(value)
	default:
		return false
	}
}

func usageLimitCode(value string) bool {
	return strings.EqualFold(value, "usage_limit_reached") || strings.EqualFold(value, "workspace_usage_limit_reached")
}

// codexAccountRefusalJSON reports a Codex failure payload whose code says the
// ACCOUNT cannot serve, whatever the moment: its plan does not include Codex
// (usage_not_included), or it has no quota left (insufficient_quota,
// quota_exceeded). codexTurnFailure files these with usage_limit_reached as
// codexFailureQuota; rate_limit_exceeded, filed there too, is left out on
// purpose -- over HTTP it is a request rate, the burst 429 that keeps its
// account (PATCHES §35). The code is read from code or error.type, at any
// level codexFailureCodeAndMessage looks.
func codexAccountRefusalJSON(body []byte) bool {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return false
	}
	code, _ := codexFailureCodeAndMessage(event)
	for _, value := range []string{code, codexFailureErrorType(event)} {
		switch value {
		case "usage_not_included", "insufficient_quota", "quota_exceeded":
			return true
		}
	}
	return false
}

func usageLimitMessage(value string) bool {
	lower := strings.ToLower(value)
	return (strings.Contains(lower, "usage limit") || strings.Contains(lower, "spend cap")) &&
		(strings.Contains(lower, "reached") || strings.Contains(lower, "hit") || strings.Contains(lower, "exceeded"))
}

func codexChatGPTModelUnsupportedJSON(body []byte) bool {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return false
	}
	return codexChatGPTModelUnsupportedMap(event)
}

func codexChatGPTModelUnsupportedMap(event map[string]any) bool {
	message := strings.ToLower(stringField(event, "message"))
	if strings.Contains(message, "model is not supported when using codex with a chatgpt account") ||
		(strings.Contains(message, "model") &&
			strings.Contains(message, "not supported") &&
			strings.Contains(message, "codex") &&
			strings.Contains(message, "chatgpt account")) {
		return true
	}
	if nested, ok := event["error"].(map[string]any); ok {
		return codexChatGPTModelUnsupportedMap(nested)
	}
	return false
}

func responseUsageLimit(response *http.Response) (bool, error) {
	if response == nil || response.Body == nil || !responseStatusCanExhaust(response.StatusCode) {
		return false, nil
	}
	body := response.Body
	prefix, err := io.ReadAll(io.LimitReader(body, usageLimitInspectMaxBytes+1))
	if err != nil {
		response.Body = prefixReadCloser{
			Reader: io.MultiReader(bytes.NewReader(prefix), body),
			Closer: body,
		}
		return false, err
	}
	if int64(len(prefix)) > usageLimitInspectMaxBytes {
		response.Body = prefixReadCloser{
			Reader: io.MultiReader(bytes.NewReader(prefix), body),
			Closer: body,
		}
		return false, nil
	}
	closeErr := body.Close()
	response.Body = io.NopCloser(bytes.NewReader(prefix))
	if closeErr != nil {
		return false, closeErr
	}
	return usageLimitJSON(prefix), nil
}

func responseCodexChatGPTModelUnsupported(response *http.Response) (bool, error) {
	if response == nil || response.Body == nil || response.StatusCode != http.StatusBadRequest {
		return false, nil
	}
	body := response.Body
	prefix, err := io.ReadAll(io.LimitReader(body, usageLimitInspectMaxBytes+1))
	if err != nil {
		response.Body = prefixReadCloser{
			Reader: io.MultiReader(bytes.NewReader(prefix), body),
			Closer: body,
		}
		return false, err
	}
	if int64(len(prefix)) > usageLimitInspectMaxBytes {
		response.Body = prefixReadCloser{
			Reader: io.MultiReader(bytes.NewReader(prefix), body),
			Closer: body,
		}
		return false, nil
	}
	closeErr := body.Close()
	response.Body = io.NopCloser(bytes.NewReader(prefix))
	if closeErr != nil {
		return false, closeErr
	}
	return codexChatGPTModelUnsupportedJSON(prefix), nil
}

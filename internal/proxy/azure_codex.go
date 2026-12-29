package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// AzureCodexEndpoint is one Azure OpenAI resource that can serve Codex
// Responses traffic. BaseURL is the v1 surface documented for Codex CLI
// (https://<resource>.openai.azure.com/openai/v1), which takes the same request
// body as api.openai.com with model set to the deployment name.
type AzureCodexEndpoint struct {
	// Name labels the endpoint in logs (usually the region or resource name).
	Name string
	// BaseURL is the Azure OpenAI v1 base, e.g.
	// https://my-resource.openai.azure.com/openai/v1.
	BaseURL *url.URL
	// APIKey authenticates the call. Sent as both api-key and Authorization
	// bearer because the v1 surface accepts either.
	APIKey string
	// Deployments maps a requested model to the Azure deployment name. A model
	// with no entry uses its own name, which is how Foundry deployments are
	// named by default.
	Deployments map[string]string
}

// AzureCodexConfig is the Codex fallback route. It serves a Codex Responses
// request from Azure OpenAI after the subscription pool has failed, and pins
// the session to Azure afterwards so the follow-up turns keep hitting the same
// prompt cache instead of flapping between two providers.
type AzureCodexConfig struct {
	Endpoints []AzureCodexEndpoint
	// Models limits which requested models the fallback serves. Empty serves
	// every model. An entry matches the model exactly (case-insensitive), or
	// as a prefix when it ends with "*" ("gpt-5.6*"). The gate exists because
	// the fallback is metered and Azure trails the ChatGPT catalog: without
	// it, a default deployment quietly answers a request for one model with a
	// different one.
	Models []string
	// Transport is the outbound RoundTripper. Nil uses the server transport.
	Transport http.RoundTripper
	// PinStorePath persists which sessions are pinned to Azure. Without it the
	// pins live only in memory, so a restart sends a thread that has been
	// answered by Azure back to OpenAI carrying reasoning OpenAI cannot read.
	PinStorePath string
	// CostLogPath is the JSONL file each served request is priced into. Empty
	// disables cost accounting. Azure is metered, unlike the subscription pool,
	// so a fallback that silently spends money needs the same per-request
	// record the Bedrock gateway keeps.
	CostLogPath string
}

func (c *AzureCodexConfig) configured() bool {
	if c == nil {
		return false
	}
	for _, endpoint := range c.Endpoints {
		if endpoint.BaseURL != nil && endpoint.APIKey != "" {
			return true
		}
	}
	return false
}

// Serves reports whether the fallback serves a requested model. An
// empty allow list keeps the historical behaviour of serving everything.
func (c *AzureCodexConfig) Serves(model string) bool {
	if c == nil {
		return false
	}
	if len(c.Models) == 0 {
		return true
	}
	for _, allowed := range c.Models {
		if prefix, wildcard := strings.CutSuffix(allowed, "*"); wildcard {
			if len(model) >= len(prefix) && strings.EqualFold(model[:len(prefix)], prefix) {
				return true
			}
			continue
		}
		if strings.EqualFold(model, allowed) {
			return true
		}
	}
	return false
}

// deployment resolves the Azure deployment name for a requested model: an exact
// mapping, then the "*" default, then the model's own name. The default matters
// because Azure lags the ChatGPT model list, so a Codex release the fallback has
// never heard of would otherwise 404 on the one path meant to rescue it.
func (e AzureCodexEndpoint) deployment(model string) string {
	if mapped, ok := e.Deployments[model]; ok && mapped != "" {
		return mapped
	}
	if fallback, ok := e.Deployments[AzureCodexDefaultDeploymentKey]; ok && fallback != "" {
		return fallback
	}
	return model
}

// AzureCodexDefaultDeploymentKey maps every unlisted model onto one deployment.
const AzureCodexDefaultDeploymentKey = "*"

// azureCodexForceHeader makes a request skip the pool and go straight to Azure.
// It is how `sr az codex` and `sr az test` exercise the fallback without
// waiting for the pool to fail.
const azureCodexForceHeader = "X-Subrouter-Azure"

// azureCodexForced reports whether the caller demanded an exclusive API-key route.
func azureCodexForced(r *http.Request) bool {
	return forcedCodexProvider(r) != ""
}

func forceHeader(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "force", "1", "true", "yes", "only":
		return true
	}
	return false
}

// The existing endpoint URL shape distinguishes Azure deployments from the
// OpenAI-compatible /v1 API endpoints in the shared fallback configuration.
func (e AzureCodexEndpoint) provider() string {
	if e.BaseURL == nil {
		return ""
	}
	if strings.TrimRight(e.BaseURL.Path, "/") == "/v1" {
		return "openai"
	}
	return "azure"
}

func forcedCodexProvider(r *http.Request) string {
	azure := forceHeader(r.Header.Get(azureCodexForceHeader))
	openai := forceHeader(r.Header.Get("X-Subrouter-OpenAI"))
	if azure && openai {
		return "conflict"
	}
	if openai {
		return "openai"
	}
	if azure {
		return "azure"
	}
	return ""
}

const (
	// azureCodexPoolRetryBudget is how many retries the Codex pool gets before
	// the request is handed to Azure. Attempt 1 plus this many retries, across
	// account failover (429/usage limit) and transport-level retries (5xx,
	// connection failures) together, so a request cannot spend 5 retries per
	// layer.
	azureCodexPoolRetryBudget = replayablePostMaxAttempts - 1
	// azureCodexStickyTTL is how long a session stays pinned to Azure after a
	// successful fallback, refreshed on every request. It matches the 30-minute
	// minimum lifetime Azure gives a cached prompt prefix: pinning for less
	// would send the next turn back to the pool with a cold cache on both
	// sides, pinning for much longer would keep a session off the subscription
	// pool long after the incident that pushed it to Azure.
	azureCodexStickyTTL = 30 * time.Minute
)

// azureCodexRequest reports whether this Codex request can be served by Azure.
// Only the Responses endpoint qualifies: /responses/compact is a ChatGPT
// backend endpoint with no Azure equivalent, and everything else on the Codex
// surface (catalog, alpha/search) is ChatGPT-specific.
func azureCodexRequest(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	_, ok := azureCodexPath(path)
	return ok
}

// azureCodexPath maps a Codex request path onto the Azure v1 surface.
func azureCodexPath(path string) (string, bool) {
	switch path {
	case "/responses", "/v1/responses", "/backend-api/codex/responses":
		return "/responses", true
	default:
		return "", false
	}
}

// azureCodexEndpointIndex spreads sessions across configured endpoints while
// keeping one session on one endpoint, since a prompt cache lives inside a
// single Azure deployment.
func azureCodexEndpointIndex(sessionKey string, count int) int {
	if count <= 1 || sessionKey == "" {
		return 0
	}
	sum := sha256.Sum256([]byte(sessionKey))
	return int(sum[0]) % count
}

// azureCodexCacheKey keeps the prompt_cache_key the client already sent, and
// otherwise derives a stable one from the session so every turn of the same
// conversation routes to the same cached prefix. The session id is hashed
// rather than forwarded: it is internal routing state, not something to hand to
// a third-party provider.
func azureCodexCacheKey(existing, sessionKey string) string {
	if existing != "" {
		return existing
	}
	if sessionKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionKey))
	return "sr-" + hex.EncodeToString(sum[:8])
}

// azureCodexChatGPTOnlyFields are fields Codex sends to the ChatGPT backend
// that the Responses API rejects outright ("Unknown parameter: 'session_id'").
// Every Codex turn carries session_id, so without this the fallback answers a
// pool outage with a 400 from a second provider.
var azureCodexChatGPTOnlyFields = []string{"session_id", "conversation_id", "thread_id"}

// azureCodexPayload rewrites a Codex Responses body for Azure: model becomes the
// deployment name, prompt_cache_key is filled in when the client did not send
// one, and ChatGPT-backend-only fields are dropped. Everything else is
// untouched, because the Azure v1 surface takes the same Responses payload
// Codex already sends to api.openai.com.
func azureCodexPayload(body []byte, deployment, cacheKey string) (map[string]json.RawMessage, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode responses body: %w", err)
	}
	if payload == nil {
		return nil, errors.New("empty responses body")
	}
	encodedModel, err := json.Marshal(deployment)
	if err != nil {
		return nil, err
	}
	payload["model"] = encodedModel
	if key := azureCodexCacheKey(azureCodexStringField(payload, "prompt_cache_key"), cacheKey); key != "" {
		encodedKey, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		payload["prompt_cache_key"] = encodedKey
	}
	for _, field := range azureCodexChatGPTOnlyFields {
		delete(payload, field)
	}
	return payload, nil
}

// azureCodexRejectedField reads the field an Azure 400 names as the problem.
// Codex ships ahead of the model versions Azure hosts, so a live Codex body
// carries fields and values a slightly older model refuses ("Unknown parameter:
// 'session_id'", "'all_turns' is not supported with gpt-5.3-codex"). The error
// names exactly which field to drop, so retrying without it beats failing the
// one request the pool already refused, and beats guessing the full list in
// advance. Dropping the field restores the provider's default for it.
func azureCodexRejectedField(body []byte) string {
	var payload struct {
		Error struct {
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	switch payload.Error.Code {
	case "unknown_parameter", "unsupported_parameter", "unsupported_value":
	default:
		return ""
	}
	param := strings.TrimSpace(payload.Error.Param)
	if param == "" {
		return ""
	}
	// A path that ends at an array element names a whole turn, and removing one
	// would change what the model is asked.
	if strings.HasSuffix(param, "]") {
		return ""
	}
	// Inside an element, a settings key ("input[39].namespace") can go, but the
	// keys that carry the turn itself cannot: dropping those would silently
	// send a different conversation.
	if strings.Contains(param, "[") && azureCodexProtectedItemField(param[strings.LastIndex(param, ".")+1:]) {
		return ""
	}
	return param
}

// azureCodexProtectedItemField reports whether a key inside an input item
// carries the turn's meaning or identity rather than a setting on it.
func azureCodexProtectedItemField(field string) bool {
	switch field {
	case "content", "text", "role", "type", "id", "call_id", "arguments",
		"output", "input", "summary", "result", "name":
		return true
	}
	return false
}

// azureCodexDropField removes a dotted field path from a decoded body,
// including a path that steps through an array element such as
// "input[39].namespace". It reports false when the path does not exist or does
// not run through plain objects, which is the caller's signal to stop retrying.
func azureCodexDropField(payload map[string]json.RawMessage, path string) bool {
	name, rest, nested := strings.Cut(path, ".")
	name, index, indexed := azureCodexSplitIndex(name)
	raw, ok := payload[name]
	if !ok {
		return false
	}
	if indexed {
		if !nested {
			// The path names the element itself, which is content.
			return false
		}
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil || index < 0 || index >= len(items) {
			return false
		}
		var element map[string]json.RawMessage
		if json.Unmarshal(items[index], &element) != nil || element == nil {
			return false
		}
		if !azureCodexDropField(element, rest) {
			return false
		}
		encodedElement, err := json.Marshal(element)
		if err != nil {
			return false
		}
		items[index] = encodedElement
		encoded, err := json.Marshal(items)
		if err != nil {
			return false
		}
		payload[name] = encoded
		return true
	}
	if !nested {
		delete(payload, name)
		return true
	}
	var child map[string]json.RawMessage
	if json.Unmarshal(raw, &child) != nil || child == nil {
		return false
	}
	if !azureCodexDropField(child, rest) {
		return false
	}
	encoded, err := json.Marshal(child)
	if err != nil {
		return false
	}
	payload[name] = encoded
	return true
}

func azureCodexStringField(payload map[string]json.RawMessage, field string) string {
	raw, ok := payload[field]
	if !ok {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

// azureCodexModel reads the model from a Responses body. The routing model
// header can be missing on a raw request, and the deployment lookup needs the
// model the client actually asked for.
func azureCodexModel(body []byte) string {
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	return azureCodexStringField(payload, "model")
}

// azureCodexResponse sends one Codex Responses body to Azure. It starts at the
// preferred endpoint (the session's pin, or its hashed home) and walks the
// remaining endpoints only when one fails outright, so a healthy session never
// migrates off the endpoint holding its cache. The returned index is the
// endpoint that answered.
func (s Server) azureCodexResponse(
	req *http.Request,
	body []byte,
	sessionKey string,
	preferred int,
	reason string,
) (*http.Response, int, bool) {
	if !s.AzureCodex.configured() {
		return nil, 0, false
	}
	path, ok := azureCodexPath(req.URL.Path)
	if !ok {
		return nil, 0, false
	}
	endpoints := s.AzureCodex.Endpoints
	// Codex may compress the request body (zstd). Azure takes plain JSON, and
	// the body has to be parsed anyway to rewrite the model, so decode once
	// here and send the decoded form.
	decoded, err := decodedJSONRequestBody(body, req.Header.Get("Content-Encoding"), s.azureCodexMaxBodyBytes())
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("azure codex fallback cannot decode the request body", "error", err)
		}
		return nil, 0, false
	}
	model := azureCodexModel(decoded)
	if model == "" {
		return nil, 0, false
	}
	if !s.AzureCodex.Serves(model) {
		if s.Logger != nil {
			s.Logger.Info("azure codex fallback does not serve this model", "model", model, "reason", reason)
		}
		return nil, 0, false
	}
	if preferred < 0 || preferred >= len(endpoints) {
		preferred = azureCodexEndpointIndex(sessionKey, len(endpoints))
	}
	for offset := range endpoints {
		index := (preferred + offset) % len(endpoints)
		endpoint := endpoints[index]
		if provider := forcedCodexProvider(req); provider != "" && endpoint.provider() != provider {
			continue
		}
		if endpoint.BaseURL == nil || endpoint.APIKey == "" {
			continue
		}
		response, err := s.azureCodexEndpointResponse(req, endpoint, path, decoded, sessionKey, model)
		if err != nil {
			if req.Context().Err() != nil {
				return nil, 0, false
			}
			if s.Logger != nil {
				s.Logger.Error("azure codex fallback request failed", "endpoint", endpoint.Name, "model", model, "error", err)
			}
			continue
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			response.Body = newAzureCodexCostBody(response.Body, s.AzureCodex.CostLogPath, azureCodexCostRecord{
				Endpoint:   endpoint.Name,
				Model:      model,
				Deployment: endpoint.deployment(model),
				Reason:     reason,
				Status:     response.StatusCode,
			}, nil)
			return response, index, true
		}
		if s.Logger != nil {
			s.Logger.Warn("azure codex fallback endpoint returned an error",
				"endpoint", endpoint.Name,
				"model", model,
				"status", response.StatusCode,
				// Azure names a wrong deployment or parameter only here.
				"body", truncateLogValue(strings.TrimSpace(string(peekResponseBodyPrefix(response)))))
		}
		_ = response.Body.Close()
	}
	return nil, 0, false
}

// azureCodexEndpointResponse builds and sends the Azure request. Client headers
// are not forwarded: they carry ChatGPT session and account identity that means
// nothing to Azure, and the OAuth Authorization header must never leave for a
// third-party host.
func (s Server) azureCodexEndpointResponse(
	req *http.Request,
	endpoint AzureCodexEndpoint,
	path string,
	body []byte,
	sessionKey string,
	model string,
) (*http.Response, error) {
	deployment := endpoint.deployment(model)
	payload, err := azureCodexPayload(body, deployment, sessionKey)
	if err != nil {
		return nil, err
	}
	// Fields this deployment has already refused are dropped before the first
	// attempt, so a long session does not re-upload its whole conversation to
	// rediscover the same rejection every turn.
	memoryKey := azureCodexFieldMemoryKey(endpoint.Name, deployment)
	for _, field := range s.azureCodexRejects.known(memoryKey) {
		if field == azureCodexSealedReasoningMemoryField {
			azureCodexStripEncryptedReasoning(payload)
			continue
		}
		azureCodexDropField(payload, field)
	}
	target := *endpoint.BaseURL
	target.Path = strings.TrimRight(endpoint.BaseURL.Path, "/") + path
	transport := s.AzureCodex.Transport
	if transport == nil {
		transport = s.Transport
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	for attempt := 0; ; attempt++ {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		outReq, err := http.NewRequestWithContext(req.Context(), http.MethodPost, target.String(), bytes.NewReader(encoded))
		if err != nil {
			return nil, err
		}
		outReq.Header.Set("Content-Type", "application/json")
		if accept := req.Header.Get("Accept"); accept != "" {
			outReq.Header.Set("Accept", accept)
		}
		outReq.Header.Set("Api-Key", endpoint.APIKey)
		outReq.Header.Set("Authorization", "Bearer "+endpoint.APIKey)
		outReq.Host = target.Host
		outReq.ContentLength = int64(len(encoded))

		response, err := s.azureCodexRoundTrip(req.Context(), transport, outReq, encoded, endpoint.Name)
		if err != nil || response.StatusCode != http.StatusBadRequest || attempt >= azureCodexUnknownParamRetries {
			return response, err
		}
		// Azure names the field it does not know. Drop that one field and send
		// the request again rather than failing the request the pool already
		// refused.
		errorBody := peekResponseBodyPrefix(response)
		if azureCodexEncryptedContentRejected(errorBody) {
			if !azureCodexStripEncryptedReasoning(payload) {
				return response, nil
			}
			_ = response.Body.Close()
			s.azureCodexRejects.remember(memoryKey, azureCodexSealedReasoningMemoryField)
			if s.Logger != nil {
				s.Logger.Warn("azure codex cannot decrypt reasoning from another provider; retrying without it",
					"endpoint", endpoint.Name, "model", model, "deployment", deployment)
			}
			continue
		}
		rejected := azureCodexRejectedField(errorBody)
		if rejected == "" || !azureCodexDropField(payload, rejected) {
			return response, nil
		}
		_ = response.Body.Close()
		s.azureCodexRejects.remember(memoryKey, rejected)
		if s.Logger != nil {
			s.Logger.Warn("azure codex rejected a field; retrying without it",
				"endpoint", endpoint.Name, "model", model, "deployment", deployment, "field", rejected)
		}
	}
}

// azureCodexSealedReasoningMemoryField marks, in the same memory that holds
// rejected field names, that this deployment could not read sealed reasoning.
// It is not a request field, so it is spelled in a way no field can collide
// with: every later turn of a mixed-provider conversation carries the same
// unreadable blobs, and rediscovering that per turn costs a full upload.
const azureCodexSealedReasoningMemoryField = "reasoning.encrypted_content()"

// azureCodexTransportRetries bounds how many times one Azure request is resent
// after the connection dies. A reset mid-handshake is ordinary on a long-lived
// TLS path, and by this point the pool has already refused the request, so
// giving up on the first reset turns a recoverable blip into a failed turn.
const azureCodexTransportRetries = 2

// azureCodexTransportRetryDelay is the pause between those attempts. Short: the
// client is waiting, and the retry budget upstream is already spent.
const azureCodexTransportRetryDelay = 250 * time.Millisecond

// azureCodexRoundTrip sends one attempt, resending it when the connection
// fails. The body is already buffered, so a resend costs nothing but the
// round trip. A request the server answered, with any status, is returned as
// is: only a dead connection is retried here.
func (s Server) azureCodexRoundTrip(
	ctx context.Context,
	transport http.RoundTripper,
	req *http.Request,
	body []byte,
	endpointName string,
) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt <= azureCodexTransportRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(azureCodexTransportRetryDelay):
			}
			retryReq := req.Clone(ctx)
			retryReq.Body = io.NopCloser(bytes.NewReader(body))
			retryReq.ContentLength = int64(len(body))
			req = retryReq
		}
		response, err := transport.RoundTrip(req)
		if err == nil {
			return response, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		lastErr = err
		if s.Logger != nil {
			s.Logger.Warn("azure codex connection failed; resending",
				"endpoint", endpointName, "attempt", attempt+1, "error", err)
		}
	}
	return nil, lastErr
}

// azureCodexUnknownParamRetries bounds how many unknown fields are stripped
// before the rejection is returned as-is. Small: a body that needs more than a
// few is not a drifting field name, it is the wrong endpoint.
const azureCodexUnknownParamRetries = 3

// azureCodexMaxBodyBytes bounds a decoded request body.
//
// It is deliberately NOT MaxBodyBytes, which defaults to 1 MiB and exists to
// bound how much of a body is *peeked at* for a session id. The fallback has to
// send the whole request, and the bytes are already buffered under the replay
// limit, so that is the honest bound. Using the peek limit here silently
// refused the fallback for any compressed Codex request past a megabyte, which
// is every session long enough to exhaust a quota: the requests that need the
// fallback most were the ones it declined.
func (s Server) azureCodexMaxBodyBytes() int64 {
	limit := int64(replayablePostMaxBodyBytes)
	if s.MaxBodyBytes > limit {
		limit = s.MaxBodyBytes
	}
	return limit
}

// serveAzureCodex answers a Codex request from Azure and pins the session on
// success. It returns false without consuming the request body when Azure could
// not answer, so the caller continues down its normal path.
func (s Server) serveAzureCodex(
	w http.ResponseWriter,
	r *http.Request,
	sessionKey string,
	preferred int,
	reason string,
	pin bool,
) bool {
	kept, err := keepBody(r)
	if err != nil {
		return false
	}
	body, err := kept.Bytes()
	if err != nil {
		return false
	}
	response, endpoint, ok := s.azureCodexResponse(r, body, sessionKey, preferred, reason)
	if !ok {
		s.azureCodexSessions.unpin(sessionKey)
		return false
	}
	// A forced request does not pin: forcing is per request, and the pin exists
	// to keep an involuntary fallback on the cache it just created.
	if pin {
		s.azureCodexSessions.pin(sessionKey, endpoint)
	}
	if s.Logger != nil {
		s.Logger.Warn("serving codex via azure fallback",
			"reason", reason,
			"session", sessionKey,
			"endpoint", s.AzureCodex.Endpoints[endpoint].Name,
			"status", response.StatusCode)
	}
	s.relayAnswer(w, r, response, nil)
	return true
}

// azureCodexFallbackTransport hands a Codex request to Azure once the pool has
// spent its retry budget and still failed. It wraps the whole retry stack, so
// by the time it sees a failure the account failover and transport retries
// below it are already finished.
type azureCodexFallbackTransport struct {
	base       http.RoundTripper
	server     *Server
	sessionKey string
	// accountID and poolModel let a quota failure that arrives inside a 200
	// stream mark the account exhausted, the way a 429 status would have.
	accountID string
	poolModel string
	// attempt is the request's shared state; see replayablePostRetryTransport.
	// Its buffered body feeds the Azure call: the pool's retry layers have
	// already consumed the reader by this point.
	attempt *upstreamAttempt
}

// azureCodexWebSocketDivert pins a Codex websocket session to Azure when an
// upstream capacity error would otherwise end the turn. The websocket relay
// cannot splice a second provider into a live socket, so the pin plus a 1012
// close hands the session back to the client, whose reconnect is refused with
// 426 and lands on the HTTP transport, where the sticky lookup serves it from
// Azure. Returns false when the fallback is not configured or does not serve
// the session's model, in which case the event is forwarded unchanged.
func (s Server) azureCodexWebSocketDivert(agentType, sessionID, model string) bool {
	if !s.AzureCodex.configured() {
		return false
	}
	if model == "" || !s.AzureCodex.Serves(model) {
		return false
	}
	key := azureCodexSessionKeyFor(agentType, sessionID)
	if key == "" {
		return false
	}
	s.azureCodexSessions.pin(key, azureCodexEndpointIndex(key, len(s.AzureCodex.Endpoints)))
	if s.Logger != nil {
		s.Logger.Warn("codex websocket turn hit a capacity error; pinning session to the azure fallback",
			"agent", agentType, "session", sessionID, "model", model)
	}
	return true
}

func (t azureCodexFallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if t.attempt == nil {
		t.attempt = standaloneUpstreamAttempt(req, t.server, accounts.Account{ID: t.accountID, Provider: accounts.ProviderCodex}, nil)
	}
	response, err := t.attempt.send(base, req, t.attempt.current())
	if req.Context().Err() != nil {
		return response, err
	}
	reason := "transport_error"
	if err == nil {
		if !azureCodexPoolFailed(response.StatusCode) {
			class, replaced := azureCodexStreamFailure(response)
			response = replaced
			switch class {
			case codexFailureQuota:
				// The stream form of a 429: mark the account so the next pick
				// avoids it, then let the fallback finish this turn. The retry
				// transport beneath us may have routed the response through a
				// different account than the request's initial pick.
				accountID := t.accountID
				if routed, ok := routedResponseAccount(response); ok && routed.ID != "" {
					accountID = routed.ID
				}
				t.server.markAccountExhausted(accounts.ProviderCodex, accountID, t.poolModel)
				reason = "pool_stream_quota"
			case codexFailureServer:
				reason = "pool_stream_failed"
			default:
				// A 400 or 2xx JSON body can still name model capacity
				// (upstream #373).
				capacity, replaced := codexCapacityBody(response)
				response = replaced
				if !capacity {
					return response, nil
				}
				reason = "pool_capacity_body"
			}
		} else {
			reason = fmt.Sprintf("pool_status_%d", response.StatusCode)
		}
	}
	body, ok := t.attempt.body(req.Context())
	if !ok {
		return response, err
	}
	preferred := -1
	if pinned, found := t.server.azureCodexSessions.lookup(t.sessionKey); found {
		preferred = pinned
	}
	fallback, endpoint, served := t.server.azureCodexResponse(req, body, t.sessionKey, preferred, reason)
	if !served {
		return response, err
	}
	t.server.recoveryCounters.add("handoff_503", time.Now())
	t.server.azureCodexSessions.pin(t.sessionKey, endpoint)
	if t.server.Logger != nil {
		t.server.Logger.Warn("serving codex via azure fallback",
			"reason", reason,
			"session", t.sessionKey,
			"endpoint", t.server.AzureCodex.Endpoints[endpoint].Name,
			"status", fallback.StatusCode)
	}
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	return tagRoutedResponseAccount(fallback, accounts.Account{Provider: accounts.ProviderCodex}), nil
}

// azureCodexPoolFailed reports whether a pool response is a failure worth
// paying Azure for. Quota (429), broken credentials (401/403), and upstream
// faults (408/5xx) qualify; a 4xx caused by the request itself does not,
// because Azure would reject it the same way for money.
func azureCodexPoolFailed(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden,
		http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}
	return status >= 500
}

// endpointNames lists the usable endpoints for the health payload.
func (c *AzureCodexConfig) endpointNames() []string {
	if !c.configured() {
		return nil
	}
	names := make([]string, 0, len(c.Endpoints))
	for _, endpoint := range c.Endpoints {
		if endpoint.BaseURL == nil || endpoint.APIKey == "" {
			continue
		}
		names = append(names, endpoint.Name)
	}
	return names
}

// azureCodexForceUnavailableMessage explains why a forced request cannot run,
// naming the specific blocker rather than a generic 503. Each of these is a
// different fix: configure the endpoint, drop the session lease, or stop using
// team credential storage.
func azureCodexForceUnavailableMessage(s Server, leased bool, r *http.Request) string {
	if forcedCodexProvider(r) == "openai" {
		switch {
		case !s.AzureCodex.configured():
			return "openai codex route is not configured; add an OpenAI /v1 endpoint and API key to SUBROUTER_AZURE_CODEX_CONFIG_FILE on the server"
		case leased:
			return "openai codex route cannot serve a session-leased request, which is bound to one pool account"
		case s.CredentialBroker != nil:
			return "openai codex route is disabled under team credential storage"
		default:
			return "openai codex route is unavailable for this request"
		}
	}
	switch {
	case !s.AzureCodex.configured():
		return "azure codex route is not configured; set SUBROUTER_AZURE_CODEX_ENDPOINT and SUBROUTER_AZURE_CODEX_API_KEY on the server"
	case leased:
		return "azure codex route cannot serve a session-leased request, which is bound to one pool account"
	case s.CredentialBroker != nil:
		return "azure codex route is disabled under team credential storage; run 'sr storage local'"
	case !azureCodexRequest(r.Method, r.URL.Path):
		return "azure codex route serves only POST /responses"
	default:
		return "azure codex route is unavailable for this request"
	}
}

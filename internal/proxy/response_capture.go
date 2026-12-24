package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/transcript"
)

// streamCancelAttribution reports which side ended a response stream. A read
// error is only meaningful once you know whether the downstream client hung up
// or the cancellation came from inside the proxy: both surface as
// "context canceled" on the upstream body, but only the second is our bug.
func streamCancelAttribution(clientCtx context.Context, err error) (string, error) {
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return "upstream", nil
	}
	if clientCtx == nil {
		return "unknown", nil
	}
	if clientErr := clientCtx.Err(); clientErr != nil {
		return "client", clientErr
	}
	// The upstream read was canceled while the client was still connected, so
	// something on our side dropped a live stream.
	return "proxy", nil
}

// requestFailureLevel is the level of an upstream request that failed with err
// while clientCtx was the client's context. Warn when the client hung up first
// -- an interrupted turn, or Codex abandoning its /api/hello and /wham probes,
// which was most of the daemon's Error lines -- because nothing on this side
// failed or can be fixed. Error for everything else (PATCHES §39).
func requestFailureLevel(clientCtx context.Context, err error) slog.Level {
	if canceledBy, _ := streamCancelAttribution(clientCtx, err); canceledBy == "client" {
		return slog.LevelWarn
	}
	return slog.LevelError
}

func (s Server) captureResponseBodyForRequest(response *http.Response, clientCtx context.Context, requestID, agentType, sessionID string, account accounts.Account, poolModel, compatibilityModel, path string) {
	accountID := account.ID
	provider := account.Provider
	if provider == "" {
		provider = accounts.ProviderCodex
	}
	_, keyedProvider := keyedProviderFor(provider)
	inspectKimiUnauthorized := s.SchedulerRef != nil && provider == accounts.ProviderKimi &&
		accountID != "" && response.StatusCode == http.StatusUnauthorized && response.Body != nil
	if keyedProvider && accountID != "" && response.StatusCode == http.StatusUnauthorized && !inspectKimiUnauthorized {
		// Non-replayable requests cannot rotate accounts safely, but the rejected
		// credential must still leave the routing pool immediately. Scope the mark
		// to the exact response credential so a concurrent repair is not poisoned.
		// Kimi also uses 401 for plan/model capability errors, so its body must be
		// inspected before deciding whether the credential itself is bad.
		s.markAccountExhaustedCredentialForAccount(account)
	}
	// Anthropic signals subscription exhaustion with a plain 429 and a dead or
	// expired OAuth token with a plain 401, neither with a codex-style
	// usage-limit body to inspect. Both mean this account can't serve the
	// request, so drop it from selection and let failover pick another.
	// A 429/401 is unusable by status; a 200 carrying
	// anthropic-ratelimit-unified-status=rejected is also unusable, because the
	// account is depleted (served via overage) and Claude Code hard-blocks the
	// user on that header even though the request "succeeded".
	if provider == accounts.ProviderClaude && accountID != "" && response.StatusCode >= 200 && response.StatusCode < 300 {
		s.noteClaudeProxySuccess(account)
	}
	claudeUnusable := provider == accounts.ProviderClaude && accountID != "" &&
		(claudeAccountUnusableStatus(response.StatusCode) || claudeResponseRejectedForPool(response.Header, poolModel))
	inspectClaudeCredit := provider == accounts.ProviderClaude && accountID != "" &&
		claudeCreditExhaustedStatus(response.StatusCode) && s.claudeAuthMode(account) == accounts.AuthModeAPIKey
	// A Claude control-plane answer is not inference evidence
	// (control_plane.go): an endpoint the identity may not read, or a rate
	// limit on it, says nothing about the account's inference, so it sets no
	// scheduler mark. Before, each refused call renewed a mark that kept the
	// identity out of inference for as long as clients kept asking. A death
	// Anthropic names in so many words is a fact about the credential and is
	// still recorded (noteClaudeCredentialResponse).
	claudeControlPlane := provider == accounts.ProviderClaude && controlPlanePath(path)
	if claudeUnusable {
		// Only poison the routing score when the account is genuinely out of
		// quota (401, a 429 the upstream marks "rejected", or any response with
		// the rejected header). A transient "allowed"/"allowed_warning" 429 still
		// fails over for this request but must not mark a healthy account exhausted.
		if !claudeControlPlane && claudeAccountExhaustedByResponseForPool(response.StatusCode, response.Header, poolModel) {
			s.markAccountExhaustedFromResponseForAccount(account, poolModel, response.StatusCode, response.Header)
		}
		// A wall the retry transport did not see: a pin, a turn a peer
		// targeted here, a request that cannot be replayed (PATCHES §93.1).
		if !claudeControlPlane && autoResetOn() && !autoResetWallsSeen(response) {
			if wall, ok := autoResetWallOf(account, response, time.Now()); ok {
				s.autoResetAtTheWall(wall, fmt.Sprintf("answered %d", response.StatusCode))
			}
		}
		// Surface the genuine upstream rate-limit signal (headers now, body
		// prefix below). Anthropic conveys subscription exhaustion only via the
		// status plus these headers and an opaque JSON body, none of which were
		// logged before, so the actual 429 message was invisible in the wild.
		if s.Logger != nil {
			s.Logger.Warn("claude account unusable upstream response",
				append([]any{
					"agent", agentType,
					"session", sessionID,
					"account", accountID,
					"path", path,
					"status", response.StatusCode,
				}, claudeRateLimitHeaderFields(response.Header)...)...)
		}
	}
	// Upstream server errors (529 overloaded_error, 5xx) are an Anthropic-side
	// capacity problem, not account-specific, so subrouter passes them through
	// (the client retries with backoff and eventually surfaces them). They were
	// invisible before; log them so overload periods are observable. Do NOT mark
	// the account exhausted or fail over: rerouting cannot fix an API-wide
	// capacity issue and just amplifies load on the overloaded endpoint.
	if provider == accounts.ProviderClaude && response.StatusCode >= 500 && s.Logger != nil {
		s.Logger.Warn("claude upstream server error",
			append([]any{
				"agent", agentType,
				"session", sessionID,
				"account", accountID,
				"path", path,
				"status", response.StatusCode,
			}, claudeRateLimitHeaderFields(response.Header)...)...)
	}
	inspectUsageLimit := s.SchedulerRef != nil && accountID != "" && responseStatusCanExhaust(response.StatusCode) && !claudeControlPlane
	inspectCredentialFailure := s.SchedulerRef != nil && keyedProvider && accountID != "" &&
		(response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusForbidden)
	inspectModelCompatibility := s.SchedulerRef != nil && accountID != "" && compatibilityModel != "" &&
		provider == accounts.ProviderCodex && response.StatusCode == http.StatusBadRequest
	if response.Body == nil || (s.Transcripts == nil && s.Logger == nil && !inspectUsageLimit && !inspectCredentialFailure && !inspectModelCompatibility && !inspectKimiUnauthorized && !claudeUnusable && !inspectClaudeCredit) {
		return
	}
	payload := map[string]any{"status": response.StatusCode}
	if s.Transcripts != nil && s.Transcripts.SegmentMode() {
		// Which account and provider actually answered, after any failover
		// or fallback, and the response headers (Bedrock and Azure fallbacks
		// are visible there).
		if requestID != "" {
			payload["request_id"] = requestID
		}
		payload["account"] = accountID
		payload["provider"] = string(provider)
		payload["response_headers"] = transcript.RedactedHeaders(response.Header)
	}
	responseCtx := context.Background()
	if response.Request != nil {
		responseCtx = response.Request.Context()
	}
	var inspect func([]byte)
	if inspectUsageLimit || inspectCredentialFailure || inspectModelCompatibility || inspectKimiUnauthorized || claudeUnusable || inspectClaudeCredit {
		loggedBody := false
		inspect = func(body []byte) {
			decoded := body
			if claudeUnusable {
				decoded = decodedUpstreamBody(body, response.Header)
			}
			if claudeUnusable && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
				s.noteClaudeCredentialResponse(account, response.StatusCode, response.Header, decoded, sessionID, path)
			}
			if claudeUnusable && !claudeControlPlane && response.StatusCode == http.StatusForbidden && persistentAuthorizationDenialJSON(decoded) {
				s.markPersistentAuthorizationDenial(account)
			}
			if inspectClaudeCredit && claudeCreditExhaustedMessage(body) {
				s.markClaudeCreditExhausted(accountID)
			}
			if inspectKimiUnauthorized {
				if kimiModelCapabilityErrorJSON(body) {
					if compatibilityModel != "" {
						if err := s.rerouteModelIncompatibilityForReconnect(responseCtx, provider, agentType, sessionID, "", accountID, compatibilityModel); err != nil && s.Logger != nil {
							s.Logger.Error("http model reroute could not persist next account", "agent", agentType, "session", sessionID, "account", accountID, "model", compatibilityModel, "error", err)
						}
					}
				} else {
					s.markAccountExhaustedCredentialForAccount(account)
				}
			}
			if inspectCredentialFailure && credentialUnauthorizedJSON(body) {
				s.markAccountExhaustedCredentialForAccount(account)
			}
			if inspectUsageLimit && usageLimitJSON(body) {
				// Use the response's headers so a header-derived reset expiry set
				// above is recomputed identically, not overwritten with the short
				// default TTL. A Codex body that names its own reset or a
				// workspace-level reason decides the hold-out instead.
				s.markAccountExhaustedFromResponseBodyForAccount(account, poolModel, response.StatusCode, response.Header, body)
				if accountProviderOrCodex(account) == accounts.ProviderCodex && autoResetOn() && !autoResetWallsSeen(response) {
					if meter, ok := codexAutoResetWallMeter(body, time.Now()); ok {
						s.autoResetAtTheWall(autoResetWall{account: account, meter: meter}, fmt.Sprintf("answered %d", response.StatusCode))
					}
				}
			}
			if inspectModelCompatibility && codexChatGPTModelUnsupportedJSON(body) {
				if err := s.rerouteModelIncompatibilityForReconnect(responseCtx, provider, agentType, sessionID, "", accountID, compatibilityModel); err != nil && s.Logger != nil {
					s.Logger.Error("http model reroute could not persist next account", "agent", agentType, "session", sessionID, "account", accountID, "model", compatibilityModel, "error", err)
				}
			}
			// Only log the body for the original hard rate-limit statuses
			// (429/401), whose body is a known rate-limit/auth error envelope. A
			// rejected-header response on any other status (a 200 overage
			// completion, or an unrelated 4xx/5xx) must not have its body logged.
			if claudeUnusable && claudeAccountUnusableStatus(response.StatusCode) && !loggedBody && s.Logger != nil {
				loggedBody = true
				// Only the error envelope's type, bounded message, and request
				// id are logged, from the decoded body; never the raw bytes.
				envelope := agentclaude.ParseErrorEnvelope(decoded)
				if response.StatusCode == http.StatusTooManyRequests {
					// A rate-limit message is not account evidence; the headers
					// above carry its reset.
					envelope.Message = ""
				}
				if envelope.RequestID == "" {
					envelope.RequestID = agentclaude.BoundedToken(response.Header.Get("request-id"))
				}
				s.Logger.Warn("claude account unusable upstream body",
					"agent", agentType,
					"session", sessionID,
					"account", accountID,
					"path", path,
					"status", response.StatusCode,
					"content_encoding", response.Header.Get("Content-Encoding"),
					"error_type", envelope.Type,
					"error_message", envelope.Message,
					"request_id", envelope.RequestID,
					"persistent_authorization_denial", response.StatusCode == http.StatusForbidden && persistentAuthorizationDenialJSON(decoded),
					"credential_denial", response.StatusCode == http.StatusUnauthorized && credentialUnauthorizedJSON(decoded))
			}
		}
	}
	streamStarted := time.Now()
	// The catalog session still needs its body inspected for quota signals, so
	// it reaches here; it just must not be written down. Nor is a response the
	// client-boundary transcript records as the client reads it (PATCHES §71).
	bodyRecorder := s.Transcripts
	if !transcriptWorthRecording(sessionID) || clientExchangeFrom(clientCtx) != nil {
		bodyRecorder = nil
	}
	response.Body = newStreamingTranscriptReadCloser(streamingTranscriptConfig{
		ReadCloser: response.Body,
		Recorder:   bodyRecorder,
		AgentType:  agentType,
		SessionID:  sessionID,
		EventType:  "http_body",
		Direction:  "upstream_to_client",
		StreamID:   nextTranscriptStreamID(),
		Payload:    payload,
		Started:    streamStarted,
		InspectMax: usageLimitInspectMaxBytes,
		OnInspect:  inspect,
		onReadError: func(err error, bytesRead int) {
			canceledBy, clientErr := streamCancelAttribution(clientCtx, err)
			s.StreamDrops.Observe(canceledBy, time.Now())
			if s.Logger == nil {
				return
			}
			// A client hanging up and retrying is expected and happens ~1000
			// times a day; it is counted, not written, so the log stays
			// bounded. Everything else is rare and actionable, so it keeps a
			// full line.
			if canceledBy == "client" {
				s.Logger.Debug("proxy response stream ended by client", "agent", agentType, "session", sessionID, "account", accountID, "path", path, "bytes", bytesRead, "stream_age_ms", time.Since(streamStarted).Milliseconds())
				return
			}
			s.Logger.Error("proxy response stream read failed", "agent", agentType, "session", sessionID, "account", accountID, "path", path, "status", response.StatusCode, "bytes", bytesRead, "error", err, "canceled_by", canceledBy, "client_ctx_err", clientErr, "stream_age_ms", time.Since(streamStarted).Milliseconds())
		},
	})
}

const usageLimitInspectMaxBytes = 1 << 20

type streamingTranscriptConfig struct {
	ReadCloser  io.ReadCloser
	Recorder    *transcript.Recorder
	AgentType   string
	SessionID   string
	EventType   string
	Direction   string
	StreamID    string
	Payload     map[string]any
	Started     time.Time
	InspectMax  int64
	OnInspect   func([]byte)
	onReadError func(error, int)
}

func newStreamingTranscriptReadCloser(config streamingTranscriptConfig) io.ReadCloser {
	return &streamingTranscriptReadCloser{
		ReadCloser:  config.ReadCloser,
		recorder:    config.Recorder,
		agentType:   config.AgentType,
		sessionID:   config.SessionID,
		eventType:   config.EventType,
		direction:   config.Direction,
		streamID:    config.StreamID,
		payload:     config.Payload,
		started:     config.Started,
		inspectMax:  config.InspectMax,
		onInspect:   config.OnInspect,
		onReadError: config.onReadError,
		hasher:      sha256.New(),
	}
}

type streamingTranscriptReadCloser struct {
	io.ReadCloser
	recorder    *transcript.Recorder
	agentType   string
	sessionID   string
	eventType   string
	direction   string
	streamID    string
	payload     map[string]any
	started     time.Time
	inspect     []byte
	inspectMax  int64
	onInspect   func([]byte)
	hasher      hash.Hash
	bytesRead   int
	chunks      int
	onReadError func(error, int)
	closeOnce   sync.Once
	readErrOnce sync.Once
}

func (r *streamingTranscriptReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.bytesRead += n
	}
	if n > 0 {
		r.recordChunk(p[:n])
	}
	if err != nil && err != io.EOF && r.onReadError != nil {
		r.readErrOnce.Do(func() {
			r.onReadError(err, r.bytesRead)
		})
	}
	return n, err
}

func (r *streamingTranscriptReadCloser) recordChunk(body []byte) {
	_, _ = r.hasher.Write(body)
	r.captureInspectBytes(body)
	if r.recorder == nil || !r.recorder.Enabled() {
		return
	}
	offset := int64(r.bytesRead - len(body))
	for len(body) > 0 {
		chunk := body
		if len(chunk) > transcriptHTTPChunkBytes {
			chunk = body[:transcriptHTTPChunkBytes]
		}
		r.recorder.RecordPayloadChunk(r.agentType, r.sessionID, r.eventType, r.direction, r.streamID, r.chunks, offset, chunk, r.payload)
		r.chunks++
		offset += int64(len(chunk))
		body = body[len(chunk):]
	}
}

func (r *streamingTranscriptReadCloser) captureInspectBytes(body []byte) {
	if r.onInspect == nil || r.inspectMax <= 0 || int64(len(r.inspect)) >= r.inspectMax {
		return
	}
	remaining := int(r.inspectMax) - len(r.inspect)
	if remaining > len(body) {
		remaining = len(body)
	}
	r.inspect = append(r.inspect, body[:remaining]...)
}

func (r *streamingTranscriptReadCloser) Close() error {
	err := r.ReadCloser.Close()
	r.closeOnce.Do(func() {
		sum := hex.EncodeToString(r.hasher.Sum(nil))
		if r.recorder != nil && r.recorder.Enabled() {
			if !r.started.IsZero() && r.recorder.SegmentMode() {
				summary := make(map[string]any, len(r.payload)+1)
				for key, value := range r.payload {
					summary[key] = value
				}
				summary["duration_ms"] = time.Since(r.started).Milliseconds()
				r.payload = summary
			}
			r.recorder.RecordPayloadSummary(r.agentType, r.sessionID, r.eventType, r.direction, r.streamID, int64(r.bytesRead), sum, r.chunks, r.payload)
		}
		if r.onInspect != nil {
			r.onInspect(r.inspect)
		}
	})
	return err
}

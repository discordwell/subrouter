package proxy

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/gorilla/websocket"
)

func websocketMessageType(messageType int) string {
	switch messageType {
	case websocket.TextMessage:
		return "text"
	case websocket.BinaryMessage:
		return "binary"
	case websocket.CloseMessage:
		return "close"
	case websocket.PingMessage:
		return "ping"
	case websocket.PongMessage:
		return "pong"
	default:
		return "unknown"
	}
}

// transcriptWorthRecording reports whether a session's traffic belongs in a
// transcript.
//
// The synthetic catalog session is not a conversation: every Codex client polls
// /models continuously, all of it lands under one session id, and each poll
// records the request meta plus the whole catalog body. On the team server that
// single file reached 30 GB in two days, dwarfed every real transcript,
// saturated the upload, and filled the disk. Nothing about it is useful for
// debugging an agent.
func transcriptWorthRecording(sessionID string) bool {
	return sessionID != codexModelCatalogSessionID && !strings.HasPrefix(sessionID, codexPinnedModelCatalogSessionPrefix)
}

func (s Server) recordHTTPMeta(r *http.Request, requestID, clientName, agentType, sessionID, userEmail string, account accounts.Account, upstream *url.URL) {
	if s.Transcripts == nil || !transcriptWorthRecording(sessionID) {
		return
	}
	metadata := map[string]any{
		"transport":  "http",
		"request_id": requestID,
		"account":    account.ID,
		"provider":   string(account.Provider),
		"method":     r.Method,
		"path":       r.URL.Path,
		"upstream":   redactedTranscriptURL(upstream),
		"headers":    transcript.RedactedHeaders(r.Header),
	}
	addTranscriptClient(metadata, clientName, userEmail)
	s.Transcripts.RecordRequestMeta(agentType, sessionID, r.RemoteAddr, metadata)
}

func (s Server) recordWebSocketMeta(r *http.Request, requestID string, upstreamURL *url.URL, headers http.Header, agentType, sessionID, userEmail string, account accounts.Account, upstream *url.URL) {
	if s.Transcripts == nil || !transcriptWorthRecording(sessionID) {
		return
	}
	metadata := map[string]any{
		"transport":    "websocket",
		"request_id":   requestID,
		"provider":     string(account.Provider),
		"account":      account.ID,
		"method":       r.Method,
		"path":         r.URL.Path,
		"upstream":     redactedTranscriptURL(upstream),
		"upstream_url": redactedTranscriptURL(upstreamURL),
		"headers":      transcript.RedactedHeaders(headers),
	}
	addTranscriptClient(metadata, transcriptClientName(r), userEmail)
	s.Transcripts.RecordRequestMeta(agentType, sessionID, r.RemoteAddr, metadata)
}

// transcriptURL retains enough location data to identify an upstream without
// persisting credentials or opaque tokens supplied in its query string. The
// copy is deliberate: the live request keeps its query for forwarding.
func redactedTranscriptURL(upstream *url.URL) string {
	if upstream == nil {
		return ""
	}
	redacted := *upstream
	redacted.RawQuery = ""
	redacted.ForceQuery = false
	redacted.Fragment = ""
	return redacted.Redacted()
}

func (s Server) captureRequestBody(r *http.Request, requestID, agentType, sessionID string) {
	if s.Transcripts == nil || r.Body == nil || !transcriptWorthRecording(sessionID) {
		return
	}
	if s.Transcripts.SegmentMode() {
		r.Body = newRequestBodyCapture(r.Body, s.Transcripts, requestID, agentType, sessionID, r.Header.Get("Content-Encoding"))
		return
	}
	r.Body = newStreamingTranscriptReadCloser(streamingTranscriptConfig{
		ReadCloser: r.Body,
		Recorder:   s.Transcripts,
		AgentType:  agentType,
		SessionID:  sessionID,
		EventType:  "http_body",
		Direction:  "client_to_upstream",
		StreamID:   nextTranscriptStreamID(),
		Payload:    map[string]any{"request_id": requestID},
	})
}

func (s Server) recordReplayableRequestBody(r *http.Request, requestID, agentType, sessionID string) {
	if s.Transcripts == nil || r.GetBody == nil || !s.Transcripts.Enabled() || !transcriptWorthRecording(sessionID) {
		return
	}
	body, ok := replayedBody(r.Context(), r.GetBody)
	if !ok {
		return
	}
	captured, err := body.Bytes()
	if err != nil {
		return
	}
	s.Transcripts.RecordRequestBody(agentType, sessionID, "http_body", "client_to_upstream", nextTranscriptStreamID(), captured, r.Header.Get("Content-Encoding"), map[string]any{"request_id": requestID})
}

const transcriptHTTPChunkBytes = 64 * 1024

var transcriptStreamCounter atomic.Uint64

func nextTranscriptStreamID() string {
	return fmt.Sprintf("body-%s-%d", transcriptProcessToken, transcriptStreamCounter.Add(1))
}

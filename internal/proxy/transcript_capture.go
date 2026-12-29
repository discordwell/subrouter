package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
)

// transcriptProcessToken makes request and stream ids unique across worker
// processes, which share one spool and one archive.
var transcriptProcessToken = func() string {
	var token [4]byte
	_, _ = rand.Read(token[:])
	return hex.EncodeToString(token[:])
}()

var transcriptRequestCounter atomic.Uint64

// nextTranscriptRequestID names one client request (or one websocket
// connection) so its metadata, request body and response can be joined.
func nextTranscriptRequestID() string {
	return fmt.Sprintf("req-%s-%d", transcriptProcessToken, transcriptRequestCounter.Add(1))
}

type transcriptRequestIDKey struct{}

func withTranscriptRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, transcriptRequestIDKey{}, requestID)
}

func transcriptRequestIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(transcriptRequestIDKey{}).(string)
	return id
}

// transcriptClientName is the client name the caller declared, if any. The
// machine itself is named from the connection by the transcript writer.
func transcriptClientName(r *http.Request) string {
	if r == nil {
		return ""
	}
	return NormalizeClientName(r.Header.Get(ClientNameHeader))
}

func addTranscriptClient(metadata map[string]any, clientName, userEmail string) {
	if clientName != "" {
		metadata["client_name"] = clientName
	}
	if hash := userEmailHash(userEmail); hash != "" {
		metadata["user_hash"] = hash
	}
}

// requestBodyMaxWhole bounds how much of a request body is held: until its
// session is known, and to be stored whole in a container. A larger body is
// recorded as chunks.
const requestBodyMaxWhole = 64 << 20

// handleTranscriptStats reports segment-mode drops, upload progress and spool
// size, so a full spool or a failing upload is visible without the logs.
func (s Server) handleTranscriptStats(w http.ResponseWriter, _ *http.Request) {
	stats, ok := s.Transcripts.SegmentStats()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"segment_mode": ok, "stats": stats, "dropped_events": s.Transcripts.DroppedEvents()})
}

// servedBy runs a route that answers the client itself instead of through the
// pool's reverse proxy (Bedrock-primary, the Fable fallback, the Azure Codex
// fallback), and tells the transcript when it did.
func servedBy(w http.ResponseWriter, r *http.Request, route string, serve func(http.ResponseWriter, *http.Request) bool) bool {
	served := true
	defer func() { // also when the answer breaks off, which panics
		if served {
			noteExchangeServed(r.Context(), exchangeServed{route: route})
		}
	}()
	served = serve(w, r)
	return served
}

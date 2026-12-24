package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"sync"

	"github.com/discordwell/subrouter/internal/transcript"
)

const (
	// maxWebSocketMessageBytes caps one websocket message. Codex realtime
	// sessions embed base64 screenshots in request messages, so image-heavy
	// turns legitimately run to tens of MiB; 64 MiB covers those while still
	// bounding per-message memory.
	maxWebSocketMessageBytes = 64 << 20
	webSocketCopyChunkBytes  = 32 << 10
	// webSocketForwardBudgetBytes bounds outstanding copy chunks across all
	// connections. Chunks are 32 KiB regardless of message size, so the
	// forward budget does not scale with the message cap.
	webSocketForwardBudgetBytes = 32 << 20
	// webSocketInspectMessageBytes keeps every legal message fully
	// inspectable (transcript capture plus failure-class sniffing), so it
	// follows the message cap.
	webSocketInspectMessageBytes = maxWebSocketMessageBytes
	// webSocketInspectBudgetBytes bounds captured message bytes outstanding
	// across all connections; 4× the message cap lets one full-size message
	// capture while other connections keep inspecting.
	webSocketInspectBudgetBytes = 4 * maxWebSocketMessageBytes
	// webSocketEventHeadBytes is how much of a message too large to inspect
	// is kept anyway, outside the budget, to tell which event it was: the
	// quota filter's lookahead.
	webSocketEventHeadBytes = 4 << 10
)

var (
	webSocketForwardBuffers = newWebSocketCopyBufferPool(
		newWebSocketByteBudget(webSocketForwardBudgetBytes),
		webSocketCopyChunkBytes,
	)
	webSocketInspectBudget = newWebSocketByteBudget(webSocketInspectBudgetBytes)
)

type webSocketByteBudget struct {
	mu      sync.Mutex
	limit   int64
	used    int64
	changed chan struct{}
}

func newWebSocketByteBudget(limit int64) *webSocketByteBudget {
	return &webSocketByteBudget{limit: limit, changed: make(chan struct{})}
}

func (b *webSocketByteBudget) reserve(ctx context.Context, bytes int64) (func(), error) {
	if bytes < 0 || bytes > b.limit {
		return nil, fmt.Errorf("websocket buffer reservation %d exceeds budget %d", bytes, b.limit)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.mu.Lock()
		if b.used+bytes <= b.limit {
			b.used += bytes
			b.mu.Unlock()
			var once sync.Once
			return func() { once.Do(func() { b.release(bytes) }) }, nil
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

type webSocketCopyBufferPool struct {
	budget   *webSocketByteBudget
	size     int
	allocate func(int) []byte
}

func newWebSocketCopyBufferPool(budget *webSocketByteBudget, size int) *webSocketCopyBufferPool {
	return &webSocketCopyBufferPool{budget: budget, size: size}
}

func (p *webSocketCopyBufferPool) acquire(ctx context.Context) ([]byte, func(), error) {
	release, err := p.budget.reserve(ctx, int64(p.size))
	if err != nil {
		return nil, nil, err
	}
	allocate := p.allocate
	if allocate == nil {
		allocate = func(size int) []byte { return make([]byte, size) }
	}
	return allocate(p.size), release, nil
}

func (b *webSocketByteBudget) tryReserve(bytes int64) bool {
	if bytes < 0 || bytes > b.limit {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+bytes > b.limit {
		return false
	}
	b.used += bytes
	return true
}

func (b *webSocketByteBudget) release(bytes int64) {
	b.mu.Lock()
	b.used -= bytes
	close(b.changed)
	b.changed = make(chan struct{})
	b.mu.Unlock()
}

type webSocketMessageObserver struct {
	recorder    *transcript.Recorder
	agentType   string
	sessionID   string
	direction   string
	messageType int
	streamID    string
	requestID   string
	hasher      hash.Hash
	capture     []byte
	reserved    int64
	bytesRead   int64
	chunks      int
	chunked     bool
	// head is the first webSocketEventHeadBytes of a chunked message.
	head []byte
}

func newWebSocketMessageObserver(recorder *transcript.Recorder, agentType, sessionID, direction string, messageType int) *webSocketMessageObserver {
	return &webSocketMessageObserver{
		recorder: recorder, agentType: agentType, sessionID: sessionID, direction: direction,
		messageType: messageType, streamID: nextTranscriptStreamID(), hasher: sha256.New(),
	}
}

func (o *webSocketMessageObserver) observe(body []byte) {
	_, _ = o.hasher.Write(body)
	if !o.chunked && len(o.capture)+len(body) <= webSocketInspectMessageBytes && webSocketInspectBudget.tryReserve(int64(len(body))) {
		o.capture = append(o.capture, body...)
		o.reserved += int64(len(body))
		o.bytesRead += int64(len(body))
		return
	}
	if !o.chunked {
		o.chunked = true
		o.keepHead(o.capture)
		o.recordChunks(o.capture, 0)
		if o.reserved > 0 {
			webSocketInspectBudget.release(o.reserved)
		}
		o.reserved = 0
		o.capture = nil
	}
	o.keepHead(body)
	o.recordChunks(body, o.bytesRead)
	o.bytesRead += int64(len(body))
}

func (o *webSocketMessageObserver) keepHead(body []byte) {
	if room := webSocketEventHeadBytes - len(o.head); room > 0 {
		o.head = append(o.head, body[:min(room, len(body))]...)
	}
}

// uninspectedHead is the head of a message finish returns no body for, and
// nil for one it does.
func (o *webSocketMessageObserver) uninspectedHead() []byte {
	if !o.chunked {
		return nil
	}
	return o.head
}

func (o *webSocketMessageObserver) recordChunks(body []byte, offset int64) {
	if o.recorder == nil || !o.recorder.Enabled() {
		return
	}
	payload := o.transcriptPayload()
	for len(body) > 0 {
		chunk := body
		if len(chunk) > transcriptHTTPChunkBytes {
			chunk = body[:transcriptHTTPChunkBytes]
		}
		o.recorder.RecordPayloadChunk(o.agentType, o.sessionID, "websocket_message", o.direction, o.streamID, o.chunks, offset, chunk, payload)
		o.chunks++
		offset += int64(len(chunk))
		body = body[len(chunk):]
	}
}

func (o *webSocketMessageObserver) finish() ([]byte, func()) {
	payload := o.transcriptPayload()
	if o.chunked {
		if o.recorder != nil && o.recorder.Enabled() {
			o.recorder.RecordPayloadSummary(o.agentType, o.sessionID, "websocket_message", o.direction, o.streamID, o.bytesRead, hex.EncodeToString(o.hasher.Sum(nil)), o.chunks, payload)
		}
		return nil, func() {}
	}
	if o.recorder != nil && o.recorder.Enabled() {
		o.recorder.RecordPayload(o.agentType, o.sessionID, "websocket_message", o.direction, o.capture, payload)
	}
	var once sync.Once
	return o.capture, func() {
		once.Do(func() {
			if o.reserved > 0 {
				webSocketInspectBudget.release(o.reserved)
			}
			o.reserved = 0
			o.capture = nil
		})
	}
}

func (o *webSocketMessageObserver) transcriptPayload() map[string]any {
	payload := map[string]any{"opcode": websocketMessageType(o.messageType), "stream_id": o.streamID}
	if o.requestID != "" {
		payload["request_id"] = o.requestID
	}
	return payload
}

func (o *webSocketMessageObserver) abort() {
	if o.reserved > 0 {
		webSocketInspectBudget.release(o.reserved)
		o.reserved = 0
	}
	o.capture = nil
}

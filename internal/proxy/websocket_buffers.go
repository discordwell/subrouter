package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"sync/atomic"

	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/gorilla/websocket"
)

const (
	// maxWebSocketMessageBytes caps one websocket message. Codex realtime
	// sessions embed base64 screenshots in request messages, so image-heavy
	// turns legitimately run to tens of MiB; 64 MiB covers those while still
	// bounding per-message memory.
	maxWebSocketMessageBytes = 64 << 20
	// webSocketOwnBytes is the buffer that a direction of a socket may keep for
	// itself. What a message holds beyond it comes out of webSocketBudget.
	webSocketOwnBytes = 32 << 10
	// webSocketEventHeadBytes is how much of a message that is not held whole is
	// looked at, to tell which event it is.
	webSocketEventHeadBytes = 4 << 10
)

// webSocketBudget bounds what the large messages of all sockets hold at once. 4× the
// message cap lets one full-size message pass while other connections go on.
var webSocketBudget = webSocketByteBudget{limit: 4 * maxWebSocketMessageBytes}

type webSocketByteBudget struct {
	limit int64
	used  atomic.Int64
}

func (b *webSocketByteBudget) take(bytes int64) bool {
	if b.used.Add(bytes) > b.limit {
		b.used.Add(-bytes)
		return false
	}
	return true
}

func (b *webSocketByteBudget) free(bytes int64) { b.used.Add(-bytes) }

// webSocketSide carries the messages of one direction of a socket. It has each one whole
// before any of it goes on, so that it can still be held back.
type webSocketSide struct {
	recorder                  *transcript.Recorder
	agent, session, direction string
	requestID                 string
	buffer                    []byte // of the message before, for the next one
}

func (s Server) webSocketSide(ctx context.Context, agentType, sessionID, direction string) *webSocketSide {
	return &webSocketSide{recorder: s.Transcripts, agent: agentType, session: sessionID, direction: direction, requestID: transcriptRequestIDFrom(ctx)}
}

// webSocketMessage is a message on its way. body is nil for one that the budget has no room
// for: it goes on as it comes, and head is its first bytes.
type webSocketMessage struct {
	kind       int
	body, head []byte
	taken      int64 // from the budget
	kept       bool
}

// keep has the body outlive its passing. Whoever keeps it calls free when done with it.
func (m *webSocketMessage) keep() (body []byte, free func()) {
	m.kept = true
	taken := m.taken
	return m.body, func() { webSocketBudget.free(taken) }
}

// carry passes the next message of src on. hear is told of it first, and an error of hear
// holds it back. to runs a write on the connection that the message goes to.
func (w *webSocketSide) carry(src *websocket.Conn, hear func(*webSocketMessage) error, to func(write func(*websocket.Conn) error) error) error {
	kind, reader, err := src.NextReader()
	if err != nil {
		return err
	}
	m := &webSocketMessage{kind: kind}
	defer func() {
		if !m.kept {
			webSocketBudget.free(m.taken)
		}
	}()
	begun, whole, err := w.read(reader, m)
	if err != nil {
		return err
	}
	if !whole {
		return w.pass(m, begun, reader, hear, to)
	}
	m.body = begun
	if w.recorder.Enabled() {
		w.recorder.RecordPayload(w.agent, w.session, "websocket_message", w.direction, m.body, w.payload(kind, nextTranscriptStreamID()))
	}
	err = hear(m)
	if w.buffer = nil; !m.kept && cap(m.body) <= webSocketOwnBytes {
		w.buffer = m.body[:0]
	}
	if err != nil {
		return err
	}
	return to(func(dst *websocket.Conn) error { return dst.WriteMessage(kind, m.body) })
}

// read reads a message into memory, up to where the budget has no room for more of it.
func (w *webSocketSide) read(reader io.Reader, m *webSocketMessage) (begun []byte, whole bool, err error) {
	begun = w.buffer
	for {
		if len(begun) == cap(begun) {
			size := max(2*cap(begun), 4<<10)
			if more := int64(size-webSocketOwnBytes) - m.taken; more > 0 {
				if !webSocketBudget.take(more) {
					return begun, false, nil
				}
				m.taken += more
			}
			begun = append(make([]byte, 0, size), begun...)
		}
		n, err := reader.Read(begun[len(begun):cap(begun)])
		begun = begun[:len(begun)+n]
		if err == io.EOF {
			return begun, true, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
}

// pass is carry for a message that is not held whole.
func (w *webSocketSide) pass(m *webSocketMessage, begun []byte, rest io.Reader, hear func(*webSocketMessage) error, to func(write func(*websocket.Conn) error) error) error {
	m.head = begun[:min(len(begun), webSocketEventHeadBytes)]
	if err := hear(m); err != nil {
		_, _ = io.Copy(io.Discard, rest) // one end that still sends hears a broken connection, and not why its socket closes
		return err
	}
	return to(func(dst *websocket.Conn) error {
		writer, err := dst.NextWriter(m.kind)
		if err != nil {
			return err
		}
		log := &webSocketPieces{side: w, stream: nextTranscriptStreamID(), kind: m.kind, hash: sha256.New()}
		out := io.Writer(writer)
		if w.recorder.Enabled() {
			out = io.MultiWriter(writer, log)
		}
		if _, err := out.Write(begun); err != nil {
			return err
		}
		if _, err := io.CopyBuffer(out, rest, make([]byte, webSocketOwnBytes)); err != nil {
			return err // the writer stays open, so the other end never takes the part for the whole
		}
		log.ends()
		return writer.Close()
	})
}

func (w *webSocketSide) payload(kind int, stream string) map[string]any {
	payload := map[string]any{"opcode": websocketMessageType(kind), "stream_id": stream}
	if w.requestID != "" {
		payload["request_id"] = w.requestID
	}
	return payload
}

// webSocketPieces writes a message into the transcript as it passes.
type webSocketPieces struct {
	side   *webSocketSide
	stream string
	kind   int
	hash   hash.Hash
	count  int
	bytes  int64
}

func (l *webSocketPieces) Write(piece []byte) (int, error) {
	_, _ = l.hash.Write(piece)
	for rest := piece; len(rest) > 0; l.count++ {
		part := rest[:min(len(rest), transcriptHTTPChunkBytes)]
		l.side.recorder.RecordPayloadChunk(l.side.agent, l.side.session, "websocket_message", l.side.direction, l.stream, l.count, l.bytes, part, l.side.payload(l.kind, l.stream))
		l.bytes, rest = l.bytes+int64(len(part)), rest[len(part):]
	}
	return len(piece), nil
}

func (l *webSocketPieces) ends() {
	if l.side.recorder.Enabled() {
		l.side.recorder.RecordPayloadSummary(l.side.agent, l.side.session, "websocket_message", l.side.direction, l.stream, l.bytes, hex.EncodeToString(l.hash.Sum(nil)), l.count, l.side.payload(l.kind, l.stream))
	}
}

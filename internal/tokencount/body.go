package tokencount

import (
	"bytes"
	"strings"
)

const (
	lineTailBytes = 32 << 10
	// lineKeepBytes is how much of an ordinary SSE line is kept; a longer one keeps only this
	// head and its tail. It is also the buffer a Body keeps between lines.
	lineKeepBytes = 64 << 10
	// wholeMaxBytes bounds how much of a last SSE event (or a JSON body) is kept whole and
	// decoded as JSON. A Codex response.completed echoes the whole response (output items with
	// encrypted reasoning, tool calls, instructions, tools), so on long turns it runs to hundreds
	// of KiB, and nothing fixes where its usage stands. Past this bound the event falls back to
	// its head and tail.
	wholeMaxBytes = 4 << 20
)

// Body reads the body of an answer as it streams past, in bounded memory.
//
// Write runs before the bytes reach the client, so it only decodes lines
// that fit lineKeepBytes. A last event larger than that is decoded in
// Finish, at the end of the body.
type Body struct {
	sse bool
	// sniff is set while the body kind is still open: the Content-Type was
	// absent or neither JSON nor an event stream (chatgpt.com sends Codex
	// streams with no Content-Type), so the first non-whitespace byte
	// decides.
	sniff   bool
	head    []byte
	tail    []byte
	lineLen int
	// decided and whole record, once a line outgrows the keep size, whether
	// it is a last event to keep whole. Past the head, a whole line's
	// bytes are copied into pieces, so it costs its own size rather than a
	// growing buffer's.
	decided   bool
	whole     bool
	pieces    [][]byte
	piecesLen int
	// pending is a large last event waiting for Finish.
	pending []byte
	reader  Reader
}

// NewBody reads a body of this Content-Type, which may be empty.
func NewBody(contentType string) *Body {
	contentType = strings.ToLower(contentType)
	stream := strings.Contains(contentType, "text/event-stream")
	return &Body{sse: stream, sniff: !stream && !strings.Contains(contentType, "json")}
}

func (s *Body) Write(chunk []byte) {
	if s.sniff {
		// Leading whitespace means nothing to either kind.
		chunk = bytes.TrimLeft(chunk, " \t\r\n")
		if len(chunk) == 0 {
			return
		}
		s.sniff = false
		s.sse = chunk[0] != '{' && chunk[0] != '['
	}
	if !s.sse {
		s.appendBytes(chunk)
		return
	}
	for len(chunk) > 0 {
		newline := bytes.IndexByte(chunk, '\n')
		if newline < 0 {
			s.appendBytes(chunk)
			return
		}
		s.appendBytes(chunk[:newline])
		s.finishLine()
		chunk = chunk[newline+1:]
	}
}

func (s *Body) appendBytes(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	s.lineLen += len(chunk)
	limit := lineKeepBytes
	if !s.sse {
		limit = wholeMaxBytes
	}
	if room := limit - len(s.head); room > 0 {
		take := min(room, len(chunk))
		if s.sse && len(s.head)+take > cap(s.head) && len(s.head)+take > 4<<10 {
			// A long line: size the head once instead of doubling up to it.
			s.head = append(make([]byte, 0, limit), s.head...)
		}
		s.head = append(s.head, chunk[:take]...)
		chunk = chunk[take:]
	}
	if len(chunk) == 0 {
		return
	}
	if s.sse && !s.decided {
		// The line outgrew the keep size: its head names the event type.
		s.decided = true
		kind := firstJSONStringField(s.head, "type")
		s.whole = bytes.HasPrefix(s.head, []byte("data:")) && (kind == "message_delta" || endsResponse(kind))
	}
	if s.whole {
		if len(s.head)+s.piecesLen+len(chunk) <= wholeMaxBytes {
			s.pieces = append(s.pieces, bytes.Clone(chunk))
			s.piecesLen += len(chunk)
			return
		}
		// Too large to keep whole: fall back to the head and a tail seeded
		// from the pieces' end.
		s.whole = false
		for _, piece := range s.pieces {
			s.appendTail(piece)
		}
		s.pieces, s.piecesLen = nil, 0
	}
	s.appendTail(chunk)
}

// appendTail keeps a rolling tail of the line's last bytes, seeded from the
// end of the head so it is contiguous. It may grow to twice its size before
// being cut back, so trimming is amortized rather than a copy per chunk.
func (s *Body) appendTail(chunk []byte) {
	if s.tail == nil {
		s.tail = make([]byte, 0, 2*lineTailBytes)
	}
	if len(s.tail) == 0 {
		seed := s.head
		if len(seed) > lineTailBytes {
			seed = seed[len(seed)-lineTailBytes:]
		}
		s.tail = append(s.tail, seed...)
	}
	if len(chunk) > lineTailBytes {
		chunk = chunk[len(chunk)-lineTailBytes:]
		s.tail = s.tail[:0]
	}
	s.tail = append(s.tail, chunk...)
	if len(s.tail) > 2*lineTailBytes {
		s.tail = append(s.tail[:0], s.tail[len(s.tail)-lineTailBytes:]...)
	}
}

func (s *Body) tailBytes() []byte {
	if len(s.tail) > lineTailBytes {
		return s.tail[len(s.tail)-lineTailBytes:]
	}
	return s.tail
}

func (s *Body) finishLine() {
	defer s.resetLine()
	if !bytes.HasPrefix(s.head, []byte("data:")) {
		return
	}
	if s.whole {
		// A large last event, complete: decode it at the end of the
		// body, off the client's path. One copy joins it, since the head
		// buffer is reused for the next line.
		line := make([]byte, 0, len(s.head)+s.piecesLen)
		line = append(line, s.head...)
		for _, piece := range s.pieces {
			line = append(line, piece...)
		}
		payload := bytes.TrimSpace(bytes.TrimRight(line, "\r")[len("data:"):])
		s.flushPending()
		s.pending = payload
		return
	}
	line := bytes.TrimRight(s.head, "\r")
	if s.lineLen > len(s.head) {
		s.reader.truncated(line, bytes.TrimRight(s.tailBytes(), "\r"))
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if len(payload) == 0 || payload[0] != '{' {
		return
	}
	s.reader.Event(payload)
}

func (s *Body) flushPending() {
	if s.pending != nil {
		s.reader.Event(s.pending)
		s.pending = nil
	}
}

func (s *Body) resetLine() {
	if cap(s.head) > 2*lineKeepBytes {
		// Do not pin a large JSON body's buffer.
		s.head = nil
	}
	s.head = s.head[:0]
	s.tail = s.tail[:0]
	s.lineLen = 0
	s.decided, s.whole = false, false
	s.pieces, s.piecesLen = nil, 0
}

// Finish returns the usage seen, draining any unterminated SSE line, a
// pending last event, or the buffered JSON body.
func (s *Body) Finish() Answer {
	if s.sse {
		if s.lineLen > 0 {
			s.finishLine()
		}
		s.flushPending()
		return s.reader.Answer()
	}
	if s.lineLen <= len(s.head) {
		payload := bytes.TrimSpace(s.head)
		if len(payload) > 0 && payload[0] == '{' {
			s.reader.Event(payload)
		}
	} else {
		s.reader.truncated(s.head, s.tailBytes())
	}
	s.resetLine()
	return s.reader.Answer()
}

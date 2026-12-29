package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// claudeSSEOverloadPeekMaxBytes bounds how much of a Claude SSE stream is
// buffered while looking for a pre-content overloaded_error. message_start and
// pings are small; anything past this is treated as a viable stream.
const claudeSSEOverloadPeekMaxBytes = 64 << 10

// claudeSSEOverloadPeekTimeout bounds how long the response headers are held
// back while peeking. On expiry the stream is handed to the client unchanged
// (the peek keeps its bytes and the body resumes after them), so a slow first
// event only loses the retry, never data.
var claudeSSEOverloadPeekTimeout = 3 * time.Second

// What a Claude stream can open with in place of an answer, as the error events name it.
const (
	claudeStreamOverloaded = "overloaded_error"
	claudeStreamDenied     = "permission_error" // for the whole organization
	claudeStreamNoCredit   = "credit_exhausted"
	claudeStreamFailed     = "error" // in any other words, which go to the client as they are
)

// claudeSSEPeek is the result of reading a Claude SSE stream up to its first
// decisive event. The reading goroutine owns the body until done is closed.
type claudeSSEPeek struct {
	done    chan struct{}
	body    io.ReadCloser
	prefix  []byte
	refusal string
}

func (p *claudeSSEPeek) run() {
	defer close(p.done)
	var pending []byte
	buf := make([]byte, 4096)
	for len(p.prefix) < claudeSSEOverloadPeekMaxBytes {
		n, err := p.body.Read(buf)
		if n > 0 {
			p.prefix = append(p.prefix, buf[:n]...)
			pending = append(pending, buf[:n]...)
			for {
				i := bytes.IndexByte(pending, '\n')
				if i < 0 {
					break
				}
				line := bytes.TrimRight(pending[:i], "\r")
				pending = pending[i+1:]
				var decided bool
				if decided, p.refusal = claudeSSELineDecision(line); decided {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// claudeSSELineDecision classifies one SSE line. message_start and ping prove
// nothing; an error event decides the stream (overloaded_error is retryable,
// any other error passes through); every other data event is content or the
// end of the message, after which nothing may be replayed.
func claudeSSELineDecision(line []byte) (decided bool, refusal string) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return false, ""
	}
	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &ev) != nil {
		return false, ""
	}
	switch ev.Type {
	case "message_start", "ping", "":
		return false, ""
	case "error":
		body := bytes.TrimSpace(data)
		switch {
		case ev.Error.Type == "overloaded_error":
			return true, claudeStreamOverloaded
		case persistentAuthorizationDenialJSON(body):
			return true, claudeStreamDenied
		case claudeCreditExhaustedMessage(body):
			return true, claudeStreamNoCredit
		}
		return true, claudeStreamFailed
	}
	return true, ""
}

// claudeStreamRefusal is what a 2xx Claude SSE response says before any content
// in place of an answer, or "". It always leaves response.Body readable from the
// first byte, so any other (or undecided) stream is forwarded exactly as upstream
// sent it.
func claudeStreamRefusal(response *http.Response) string {
	if response == nil || response.Body == nil || response.StatusCode < 200 || response.StatusCode >= 300 ||
		!strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		return ""
	}
	peek := &claudeSSEPeek{done: make(chan struct{}), body: response.Body}
	go peek.run()
	timer := time.NewTimer(claudeSSEOverloadPeekTimeout)
	defer timer.Stop()
	select {
	case <-peek.done:
		response.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(peek.prefix), peek.body), Closer: peek.body}
		return peek.refusal
	case <-timer.C:
		// Hand the stream over undecided. The reader waits for the peek
		// goroutine to finish its in-flight read before replaying its bytes;
		// closing the body unblocks that read.
		response.Body = &claudeSSEDeferredBody{peek: peek}
		return ""
	}
}

// claudeSSEDeferredBody replays an undecided peek once its goroutine is done.
type claudeSSEDeferredBody struct {
	peek   *claudeSSEPeek
	reader io.Reader
}

func (b *claudeSSEDeferredBody) Read(p []byte) (int, error) {
	if b.reader == nil {
		<-b.peek.done
		b.reader = io.MultiReader(bytes.NewReader(b.peek.prefix), b.peek.body)
	}
	return b.reader.Read(p)
}

func (b *claudeSSEDeferredBody) Close() error {
	return b.peek.body.Close()
}

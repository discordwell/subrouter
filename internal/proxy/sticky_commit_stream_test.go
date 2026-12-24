package proxy

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A chat that moves to another account reads its answer event by event: what
// waits for the end of the stream to commit the move holds nothing back.
func TestStickyCommitGzipFlushedStreamIsNotBufferedAndCommits(t *testing.T) {
	events := strings.SplitAfter(stickyCommitStreamSuccess, "\n\n")
	events = events[:len(events)-1] // nothing stands after the last one
	next := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		sse := startGzipSSE(t, w, r)
		defer sse.close()
		for i, event := range events {
			// The first two go out together: the overload peek (#372) holds a
			// Claude stream until its first decisive event.
			if i > 1 {
				select {
				case <-next:
				case <-r.Context().Done():
					return
				}
			}
			sse.event(event)
		}
	}))
	defer upstream.Close()
	store := newSessionStore(t)
	if _, err := store.Put("claude", "session-accept-encoding", "spent", ""); err != nil {
		t.Fatal(err)
	}
	spent, fresh := stickyCommitScores()
	subrouter := httptest.NewServer(stickyCommitClaudeServer(upstream.URL, t, store, &syncBuffer{}, spent, fresh).Handler())
	defer subrouter.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader := bufio.NewReader(claudeCodeRequest(t, ctx, subrouter.URL).Body)
	for i, event := range events {
		if got := readSSEEvent(t, reader); got != event {
			t.Fatalf("event %d = %q want %q", i, got, event)
		}
		if i > 0 && i < len(events)-1 {
			next <- struct{}{} // only now the provider sends the next: a proxy that buffers stands still
		}
	}
	if pin := stickyCommitPin(t, store, "session-accept-encoding"); pin != "fresh" {
		t.Fatalf("pin = %q after the whole answer, want fresh", pin)
	}
}

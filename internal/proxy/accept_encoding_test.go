package proxy

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// Claude Code sends this Accept-Encoding; api.anthropic.com answers br to it.
const claudeCodeAcceptEncoding = "gzip, deflate, br, zstd"

// gzipSSEWriter writes SSE events gzip-compressed, flushing the compressor and
// the connection after each one, the way a compressing CDN streams.
type gzipSSEWriter struct {
	gz      *gzip.Writer
	flusher http.Flusher
}

func startGzipSSE(t *testing.T, w http.ResponseWriter, r *http.Request) *gzipSSEWriter {
	t.Helper()
	// A real upstream only compresses when asked; subrouter must now leave
	// the asking to Go's transport, which offers exactly gzip.
	if got := r.Header.Get("Accept-Encoding"); got != "gzip" {
		t.Errorf("upstream Accept-Encoding = %q, want the transport's own gzip", got)
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(http.StatusOK)
	return &gzipSSEWriter{gz: gzip.NewWriter(w), flusher: w.(http.Flusher)}
}

func (g *gzipSSEWriter) event(body string) {
	_, _ = io.WriteString(g.gz, body)
	_ = g.gz.Flush()
	g.flusher.Flush()
}

func (g *gzipSSEWriter) close() {
	_ = g.gz.Close()
	g.flusher.Flush()
}

func claudeAcceptEncodingServer(t *testing.T, upstream *httptest.Server, recorder *TokenUsageRecorder) *httptest.Server {
	t.Helper()
	upstreamURL, _ := url.Parse(upstream.URL)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	subrouter := httptest.NewServer(Server{
		ClaudeUpstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID: "claude-a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-a",
		}},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "claude-a@example.com", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
		}),
		MaxBodyBytes: 1 << 20,
		TokenUsage:   recorder,
	}.Handler())
	t.Cleanup(subrouter.Close)
	return subrouter
}

// claudeCodeRequest is a streamed /v1/messages POST as Claude Code sends it.
// The client transport does not add or strip encodings, so the test sees the
// exact bytes and headers subrouter returns.
func claudeCodeRequest(t *testing.T, ctx context.Context, subrouterURL string) *http.Response {
	t.Helper()
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, subrouterURL+"/v1/messages?beta=true",
		strings.NewReader(`{"model":"claude-opus-5-5","max_tokens":32000,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept-Encoding", claudeCodeAcceptEncoding)
	request.Header.Set("X-Subrouter-Agent", "claude")
	request.Header.Set("X-Subrouter-Session", "session-accept-encoding")
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("status = %d, body %q", response.StatusCode, body)
	}
	if got := response.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("client Content-Encoding = %q, want an identity body", got)
	}
	return response
}

// readSSEEvent reads one blank-line-terminated SSE event.
func readSSEEvent(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var event strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read event: %v (partial %q)", err, event.String())
		}
		event.WriteString(line)
		if line == "\n" {
			return event.String()
		}
	}
}

// The first byte of a compressed Claude stream must not wait for the overload
// peek's timeout, and each gzip-flushed event must reach the client before
// upstream sends the next one. On main-19bb33b a streamed reply took 3.7s to
// first byte with Claude Code's Accept-Encoding and 0.95s with identity.
func TestProxyStreamsCompressedClaudeSSEEventByEvent(t *testing.T) {
	// Long enough that a peek which cannot parse the stream fails this test
	// by its context deadline instead of passing after the timeout.
	previous := claudeSSEOverloadPeekTimeout
	claudeSSEOverloadPeekTimeout = 30 * time.Second
	t.Cleanup(func() { claudeSSEOverloadPeekTimeout = previous })

	deltas := []string{"one", "two", "three"}
	next := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		sse := startGzipSSE(t, w, r)
		sse.event(claudeSSEMessageStart)
		sse.event("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		for _, delta := range deltas {
			select {
			case <-next:
			case <-r.Context().Done():
				return
			}
			sse.event(fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", delta))
		}
		sse.event(claudeSSETail)
		sse.close()
	}))
	defer upstream.Close()
	subrouter := claudeAcceptEncodingServer(t, upstream, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	response := claudeCodeRequest(t, ctx, subrouter.URL)
	reader := bufio.NewReader(response.Body)
	if first := readSSEEvent(t, reader); !strings.Contains(first, "message_start") {
		t.Fatalf("first event = %q", first)
	}
	if ttfb := time.Since(start); ttfb > 2*time.Second {
		t.Fatalf("time to first event %v, want it unheld by the overload peek", ttfb)
	}
	readSSEEvent(t, reader) // ping
	if got := readSSEEvent(t, reader); !strings.Contains(got, "content_block_start") {
		t.Fatalf("event = %q", got)
	}
	// Upstream sends each delta only after the client has the previous
	// event, so a proxy that buffers would deadlock here until the deadline.
	for _, delta := range deltas {
		next <- struct{}{}
		if got := readSSEEvent(t, reader); !strings.Contains(got, `"text":"`+delta+`"`) {
			t.Fatalf("event = %q, want delta %q", got, delta)
		}
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(rest) != claudeSSETail {
		t.Fatalf("tail = %q", rest)
	}
}

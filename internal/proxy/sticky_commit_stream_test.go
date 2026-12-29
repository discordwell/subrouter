package proxy

import (
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// The owner, 2026-09-28: a chat that leaves a spent account stays with the one that answers it, and one that fails gets no chat. An
// answer is one when it has come to its end, and until then it reaches the client event by event, though something waits for the end:
// the provider here sends an event when the client has read the one before. It compresses for whoever offers that, as Anthropic does.
// For days no chat ever moved, because subrouter passed Claude Code's offer on and could not read the end (28,600 lines a day), and
// the first word came 3.7 seconds late (PATCHES §25). The stories of internal/edge see that too, but not an answer that breaks off.
func TestAChatMovesWithAWholeAnswer(t *testing.T) {
	const begins = claudeSSEMessageStart + claudeSSEContent
	for _, c := range []struct {
		name, kind, answer string
		breaks, leaves     bool // the provider in the middle, or the client
		pin                string
		dropped            StreamDropSnapshot
	}{
		{"a whole stream", "text/event-stream", begins + claudeSSETail, false, false, "fresh", StreamDropSnapshot{}},
		{"one that fails", "text/event-stream", begins + claudeSSEOverloadedEvent, false, false, "spent", StreamDropSnapshot{}},
		{"one without an end", "text/event-stream", begins, false, false, "spent", StreamDropSnapshot{}},
		{"one that breaks off", "text/event-stream", begins, true, false, "spent", StreamDropSnapshot{Upstream: 1}},
		{"one whose client leaves", "text/event-stream", begins + claudeSSETail, false, true, "spent", StreamDropSnapshot{Client: 1}},
		{"a whole message", "application/json", `{"type":"message"}`, false, false, "fresh", StreamDropSnapshot{}},
		{"a message that breaks off", "application/json", `{"type":"mess`, true, false, "spent", StreamDropSnapshot{Upstream: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			events := strings.SplitAfter(strings.TrimSuffix(c.answer, "\n\n"), "\n\n")
			if strings.HasSuffix(c.answer, "\n\n") {
				events[len(events)-1] += "\n\n"
			}
			const first = 2 // what stands before the first word is held back until it is clear that the provider is not overloaded
			read := make(chan bool)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if by := r.Header.Get("Authorization"); by != "Bearer fresh-token" {
					t.Errorf("the turn went out as %q", by)
				}
				w.Header().Set("Content-Type", c.kind)
				w.Header().Set("Content-Encoding", "gzip")
				packed := gzip.NewWriter(w)
				for i, event := range events {
					if i > first {
						select {
						case <-read:
						case <-r.Context().Done():
							return
						}
					}
					_, _ = io.WriteString(packed, event)
					_ = packed.Flush()
					w.(http.Flusher).Flush()
				}
				if c.breaks {
					panic(http.ErrAbortHandler)
				}
				_ = packed.Close()
			}))
			defer upstream.Close()
			store := newSessionStore(t)
			if _, err := store.Put("claude", "chat", "spent", ""); err != nil {
				t.Fatal(err)
			}
			score := func(id string, left float64) selectacct.Score {
				return selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Fresh: true, Headroom: left, ShortHeadroom: 1, WeeklyHeadroom: left, WeeklyRemaining: left,
					WeeklyResetAt: time.Now().Add(36 * time.Hour)}
			}
			drops := &StreamDropStats{}
			front := newProxyTestServer(t, Server{
				ClaudeUpstream: mustParseURL(t, upstream.URL),
				Accounts: []accounts.Account{{ID: "spent", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "spent-token"},
					{ID: "fresh", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fresh-token"}},
				Sessions:     store,
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{score("spent", 0), score("fresh", 0.9)})),
				MaxBodyBytes: 1 << 20,
				StreamDrops:  drops,
				Logger:       slogJSON(&syncBuffer{}),
			}.Handler())

			ctx, leaves := context.WithTimeout(t.Context(), 10*time.Second)
			defer leaves()
			request, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/messages?beta=true", strings.NewReader(`{"model":"claude-opus-5-5","stream":true,"messages":[]}`))
			request.Header = http.Header{"Content-Type": {"application/json"}, "X-Claude-Code-Session-Id": {"chat"}, "Accept-Encoding": {"gzip, deflate, br, zstd"}}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if encoding := response.Header.Get("Content-Encoding"); response.StatusCode != http.StatusOK || encoding != "" {
				t.Fatalf("answered %d, packed as %q", response.StatusCode, encoding)
			}
			body := bufio.NewReader(response.Body)
			for i, event := range events[:len(events)-1] {
				if got := readSSEEvent(t, body); got != event {
					t.Fatalf("the event %d is %q, want %q", i, got, event)
				}
				if i >= first && c.leaves {
					leaves()
					break
				}
				if i >= first {
					read <- true
				}
			}
			_, _ = io.Copy(io.Discard, body) // the chat has moved before the client has the end
			front.Close()
			if chat, _ := store.Get("claude", "chat"); chat.AccountID != c.pin {
				t.Errorf("the chat is on %q, want %q", chat.AccountID, c.pin)
			}
			// An answer that broke off is counted as whose doing it was. One of "proxy" would be a fault of ours.
			if got := drops.Snapshot(); got.Client != c.dropped.Client || got.Upstream != c.dropped.Upstream || got.Proxy+got.Unknown > 0 {
				t.Errorf("counted as broken off: %+v, want %+v", got, c.dropped)
			}
		})
	}
}

// readSSEEvent reads one event of a stream, with the empty line at its end.
func readSSEEvent(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var event strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if event.WriteString(line); err != nil {
			t.Fatalf("read event: %v (partial %q)", err, event.String())
		}
		if line == "\n" {
			return event.String()
		}
	}
}

// claudeAcceptEncodingServer is a daemon with one Claude account.
func claudeAcceptEncodingServer(t *testing.T, upstream *httptest.Server, recorder *TokenUsageRecorder) *httptest.Server {
	t.Helper()
	upstreamURL, _ := url.Parse(upstream.URL)
	return newProxyTestServer(t, Server{
		ClaudeUpstream: upstreamURL,
		Accounts:       []accounts.Account{{ID: "claude-a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-a"}},
		Sessions:       newSessionStore(t),
		Scheduler:      selectacct.NewScheduler([]selectacct.Score{{AccountID: "claude-a@example.com", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1}}),
		MaxBodyBytes:   1 << 20,
		TokenUsage:     recorder,
	}.Handler())
}

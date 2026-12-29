package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// The overload failover's size cap (PATCHES section 27). Upstream
// manaflow-ai/subrouter's codex_overload_size_test.go (c9303d3, #454/#457),
// as written since the 389/373 port: a kept conversation takes the
// failover-off same-account ladder (#389). Fix-up 2's interim -- one budgeted
// quick retry, then the failure handed up -- and its attempt-budget test are
// gone with it. Plus the fork's Azure regression test from fix-up 2.

// codexSizedBody is a Codex turn whose conversation is about tokens input
// tokens long by the proxy's 4-bytes-per-token estimate.
func codexSizedBody(sessionID string, tokens int) string {
	return `{"model":"gpt-6-astra","session_id":"` + sessionID + `","input":[{"type":"message","role":"user","content":"` +
		strings.Repeat("abcd", tokens) + `"}]}`
}

func codexSizedPost(t *testing.T, proxyURL, body, encoding string) (int, string) {
	t.Helper()
	var reader io.Reader = strings.NewReader(body)
	if encoding == "zstd" {
		var buf bytes.Buffer
		encoder, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = encoder.Write([]byte(body))
		_ = encoder.Close()
		reader = &buf
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, proxyURL+"/responses", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	out, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(out)
}

// codexSizeServer is a failover-enabled server whose account 0 sheds the
// first failures requests and whose account 1 always serves.
func codexSizeServer(t *testing.T, failures int, configure func(*CodexOverloadFailoverConfig)) (Server, *httptest.Server, func() []codexCapacityAttempt) {
	t.Helper()
	poolURL, seen := codexCapacityPool(t, func(token, _ string, index int) bool {
		return token == "oauth-token-0" && index < failures
	})
	server := codexOverloadServer(t, poolURL, 2, true)
	server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
	fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
	if configure != nil {
		configure(server.CodexOverloadFailover)
	}
	if _, err := server.Sessions.Put("codex", "session-size", "codex-account-0", ""); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(server.Handler())
	t.Cleanup(proxy.Close)
	return server, proxy, seen
}

// A long conversation stays on its account through capacity failures even
// with the failover on: the same-account ladder waits the shedding out, and
// the account is not marked, so the next turn does not evict it either.
func TestCodexOverloadFailoverLargeConversationStaysOnAccount(t *testing.T) {
	for _, encoding := range []string{"", "zstd"} {
		t.Run("encoding="+encoding, func(t *testing.T) {
			server, proxy, seen := codexSizeServer(t, 4, nil)
			status, body := codexSizedPost(t, proxy.URL, codexSizedBody("session-size", 50_000), encoding)
			if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-0") {
				t.Fatalf("status=%d body=%s, want the session's own account to serve after the wait", status, body)
			}
			if got := strings.Join(tokens(seen()), ","); got != "oauth-token-0,oauth-token-0,oauth-token-0,oauth-token-0,oauth-token-0" {
				t.Fatalf("pool saw %s, want every attempt on account 0", got)
			}
			if assignment, ok := server.Sessions.Get("codex", "session-size"); !ok || assignment.AccountID != "codex-account-0" {
				t.Fatalf("session = %+v, want it kept on account 0", assignment)
			}
			if server.SchedulerRef.CapacityMarks(accounts.ProviderCodex, "gpt-6-astra", "")[selectacct.ScoreKey(accounts.ProviderCodex, "codex-account-0")] > 0 {
				t.Fatal("a kept conversation marked its account at capacity")
			}
		})
	}
}

// The ladder a kept conversation takes is the failover-off one, bounded by
// its own limits rather than the failover's two-attempt shape.
func TestCodexOverloadFailoverLargeConversationExhaustsSameAccountLadder(t *testing.T) {
	_, proxy, seen := codexSizeServer(t, 1000, nil)
	status, body := codexSizedPost(t, proxy.URL, codexSizedBody("session-size", 50_000), "")
	if status != http.StatusOK || !strings.Contains(body, "server_is_overloaded") {
		t.Fatalf("status=%d body=%s, want the capacity failure once the ladder is spent", status, body)
	}
	got := tokens(seen())
	if len(got) != codexTestStayRetries+1 {
		t.Fatalf("pool saw %d attempts, want %d (the same-account ladder)", len(got), codexTestStayRetries+1)
	}
	for _, token := range got {
		if token != "oauth-token-0" {
			t.Fatalf("pool saw %v, want only account 0", got)
		}
	}
}

// Fix-up 2's finding, end to end with an Azure fallback configured: a >32k
// conversation whose account sheds ONE request must be served by that
// account's next attempt, not handed to Azure -- which is paid, re-bills the
// whole prefix, and pins the session for azureCodexStickyTTL, so the NEXT
// turn went to Azure too. The small conversation is the control: it takes
// the failover's quick retry. The large one now takes the stay ladder, which
// a configured fallback caps at ~10s (codexCapacityBudget) -- still ahead of
// Azure. The fork has no Azure configured; this pins the order for the day
// it does.
func TestCodexOverloadFailoverLargeConversationRetriesBeforeAzure(t *testing.T) {
	for _, size := range []struct {
		name   string
		tokens int
	}{{"small", 2_000}, {"large", 50_000}} {
		t.Run(size.name, func(t *testing.T) {
			poolURL, seen := codexCapacityPool(t, func(_, _ string, index int) bool { return index == 0 })
			azureHits := 0
			var azureMu sync.Mutex
			_, azureURL := azureCodexTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				azureMu.Lock()
				azureHits++
				azureMu.Unlock()
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"resp_azure"}`)
			})
			server := azureCodexFallbackServer(t, azureURL, poolURL, 2)
			server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: true}
			fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
			server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
			if _, err := server.Sessions.Put("codex", "session-azure", "codex-account-0", ""); err != nil {
				t.Fatal(err)
			}
			proxy := httptest.NewServer(server.Handler())
			defer proxy.Close()
			body := `{"model":"gpt-5.6-codex","session_id":"session-azure","input":[{"type":"message","role":"user","content":"` +
				strings.Repeat("abcd", size.tokens) + `"}]}`
			for turn := 1; turn <= 2; turn++ {
				before := len(seen())
				status, out := codexSizedPost(t, proxy.URL, body, "")
				if status != http.StatusOK || !strings.Contains(out, "served-from-oauth-token-0") {
					azureMu.Lock()
					hits := azureHits
					azureMu.Unlock()
					t.Fatalf("turn %d: status=%d azure=%d pool saw %v body=%.200s, want account 0 to serve",
						turn, status, hits, tokens(seen()[before:]), out)
				}
			}
			if got := strings.Join(tokens(seen()), ","); got != "oauth-token-0,oauth-token-0,oauth-token-0" {
				t.Fatalf("pool saw %s, want turn 1 shed once and retried on account 0, turn 2 on account 0", got)
			}
			azureMu.Lock()
			defer azureMu.Unlock()
			if azureHits != 0 {
				t.Fatalf("azure served %d requests, want none", azureHits)
			}
			if assignment, ok := server.Sessions.Get("codex", "session-azure"); !ok || assignment.AccountID != "codex-account-0" {
				t.Fatalf("session = %+v, want it kept on account 0", assignment)
			}
		})
	}
}

// docs/codex.md promises a long chat the wait for room on its own account. On a socket it got the refusal at
// once (found by the review of 2026-12-28). A chained turn carries only its new input, so the size is learnt
// from the input tokens that the turn before reported. OpenAI forgets what a refused turn was chained to, so
// that one has to come whole on another socket.
func TestALongCodexChatOnASocketWaitsForRoom(t *testing.T) {
	const full = `{"type":"response.failed","response":{"id":"r%d","error":{"code":"server_is_overloaded","message":"Selected model is at capacity."}}}`
	const long = `{"type":"response.completed","response":{"id":"r%d","usage":{"input_tokens":200000,"output_tokens":5}}}`
	for name, c := range map[string]struct {
		turn string // the second one
		want string
		sent int
	}{
		"whole":   {`{"type":"response.create","model":"gpt-6-astra","input":[]}`, "response.completed", 4},
		"chained": {`{"type":"response.create","model":"gpt-6-astra","previous_response_id":"r1","input":[]}`, "close 1012", 2},
	} {
		t.Run(name, func(t *testing.T) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			var sent atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				for _, answer := range []string{long, full, full, long} {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
					_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, answer, sent.Add(1)))
				}
				_, _, _ = conn.ReadMessage()
			}))
			defer upstream.Close()
			server := codexEgressServer(t, mustParseURL(t, upstream.URL), nil, 2)
			server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: true}
			fastCapacityGaps(server.CodexOverloadFailover, time.Millisecond)
			server.SchedulerRef = selectacct.NewSchedulerRef(server.Scheduler)
			if _, err := server.Sessions.Put("codex", "long", "codex-account-0", ""); err != nil {
				t.Fatal(err)
			}
			conn := dialRegionWebSocket(t, newProxyTestServer(t, server.Handler()).URL, "long")
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			for turn, want := range []string{"response.completed", c.want} {
				if err := conn.WriteMessage(websocket.TextMessage, []byte([]string{`{"type":"response.create","model":"gpt-6-astra","input":[]}`, c.turn}[turn])); err != nil {
					t.Fatal(err)
				}
				if _, body, err := conn.ReadMessage(); !strings.Contains(fmt.Sprint(string(body), err), want) {
					t.Fatalf("turn %d got %q (%v), want %s", turn, body, err, want)
				}
			}
			chat, _ := server.Sessions.Get("codex", "long")
			marked := server.SchedulerRef.CapacityMarks(accounts.ProviderCodex, "gpt-6-astra", "")[selectacct.ScoreKey(accounts.ProviderCodex, "codex-account-0")] > 0
			if int(sent.Load()) != c.sent || chat.AccountID != "codex-account-0" || marked {
				t.Fatalf("sent %d times, want %d. The chat is on %s, marked %v", sent.Load(), c.sent, chat.AccountID, marked)
			}
		})
	}
}

// Capacity marks left on an account by other sessions evict its sticky
// sessions at placement, but not one too large for the failover to move: it
// keeps its account (and its prompt cache) while a small session moves.
// Upstream's test.
func TestCodexCapacityEvictionSkipsLargeStickyConversation(t *testing.T) {
	server, proxy, seen := codexSizeServer(t, 0, nil)
	if _, err := server.Sessions.Put("codex", "session-small", "codex-account-0", ""); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Minute)
	for range selectacct.CapacityStickyEvictFailures {
		server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", until)
	}

	status, body := codexSizedPost(t, proxy.URL, codexSizedBody("session-size", 50_000), "")
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-0") {
		t.Fatalf("large: status=%d body=%s, want it kept on account 0", status, body)
	}
	if assignment, ok := server.Sessions.Get("codex", "session-size"); !ok || assignment.AccountID != "codex-account-0" {
		t.Fatalf("large session = %+v, want it kept on account 0", assignment)
	}

	// The large session's success cleared the marks; mark again so the
	// small session meets the same evicting account.
	for range selectacct.CapacityStickyEvictFailures {
		server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "codex-account-0", "gpt-6-astra", "", "", until)
	}
	status, body = codexSizedPost(t, proxy.URL, codexSizedBody("session-small", 2_000), "")
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("small: status=%d body=%s, want it moved off the evicting account", status, body)
	}
	if got := strings.Join(tokens(seen()), ","); got != "oauth-token-0,oauth-token-1" {
		t.Fatalf("pool saw %s, want the large turn on account 0 and the small one on account 1", got)
	}
}

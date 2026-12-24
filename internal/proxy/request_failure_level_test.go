package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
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

// A request that ended because its client hung up first writes no line. On the
// laptop 2,923 of the 5,042 warnings of 2026-12-23 were such.

// codexProbePath is a Codex probe: GET /api/hello reads as Claude Code's
// connectivity check since upstream #601 (session.ExtractAgentType), so the
// Codex /wham usage probe stands in for it here.
const codexProbePath = "/backend-api/wham/usage"

func requestFailureTestServer(t *testing.T, upstream *httptest.Server, logs *syncBuffer) http.Handler {
	t.Helper()
	codexUpstream, err := url.Parse(upstream.URL + "/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	return Server{
		CodexUpstream: codexUpstream,
		Accounts: []accounts.Account{{
			ID:       "codex-account",
			AuthMode: accounts.AuthModeOAuth,
			Token:    "oauth-token",
		}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.NewJSONHandler(logs, nil)),
	}.Handler()
}

func requestFailedLines(logs *syncBuffer) []map[string]any {
	var out []map[string]any
	for _, raw := range strings.Split(logs.String(), "\n") {
		var line map[string]any
		if json.Unmarshal([]byte(raw), &line) == nil && line["msg"] == "proxy request failed" {
			out = append(out, line)
		}
	}
	return out
}

func TestNoLineSaysThatAClientHungUp(t *testing.T) {
	arrived := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer upstream.Close()
	logs := &syncBuffer{}
	handler := requestFailureTestServer(t, upstream, logs)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, codexProbePath, nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the request never reached the upstream")
	}
	cancel()
	<-done

	lines := requestFailedLines(logs)
	if len(lines) != 0 {
		t.Fatalf("proxy request failed lines %v; want none (the client hung up)\nlogs:\n%s", lines, logs.String())
	}
}

func TestProxyRequestFailedIsWarnWhenTheUpstreamFailed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer upstream.Close()
	logs := &syncBuffer{}
	handler := requestFailureTestServer(t, upstream, logs)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, codexProbePath, nil))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("calibration: status %d, want 502 from the ErrorHandler", recorder.Code)
	}
	lines := requestFailedLines(logs)
	if len(lines) != 1 || lines[0]["level"] != "WARN" {
		t.Fatalf("proxy request failed lines %v; want one WARN (the upstream hung up on a live client)\nlogs:\n%s", lines, logs.String())
	}
}

// The replayable POST transport's last-attempt line follows the same rule.
func TestReplayableExhaustedIsSilentWhenTheClientHungUp(t *testing.T) {
	var logs bytes.Buffer
	transport := replayablePostRetryTransport{base: &http.Transport{}, logger: slog.New(slog.NewTextHandler(&logs, nil)), maxAttempts: 1}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:1", strings.NewReader("body")).WithContext(ctx)
	if response, err := transport.RoundTrip(request); err == nil {
		response.Body.Close()
		t.Fatal("request unexpectedly succeeded")
	}
	if logs.Len() != 0 {
		t.Fatalf("want no line:\n%s", logs.String())
	}
}

package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

func singleTokenUsageRow(t *testing.T, recorder *TokenUsageRecorder, match func(TokenUsageRow) bool) TokenUsageRow {
	t.Helper()
	rows, err := recorder.Rows(recorder.clock().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var found []TokenUsageRow
	for _, row := range rows {
		if match == nil || match(row) {
			found = append(found, row)
		}
	}
	if len(found) != 1 {
		t.Fatalf("rows = %+v, want one match", rows)
	}
	return found[0]
}

// awaitTokenUsageRequests waits, at most 5 s, until recorder has counted n
// requests. The proxy records a turn when it reads the upstream body to its
// end, which can come after the client has read the whole answer.
func awaitTokenUsageRequests(t *testing.T, recorder *TokenUsageRecorder, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, err := recorder.Rows(recorder.clock().Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		var got int64
		for _, row := range rows {
			got += row.Requests
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests recorded after 5 s, want %d", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// testTokenUsageClock is a settable clock injected at construction.
type testTokenUsageClock struct{ now time.Time }

func (c *testTokenUsageClock) Now() time.Time { return c.now }

func newTestTokenUsageRecorder(path string) (*TokenUsageRecorder, *testTokenUsageClock) {
	clock := &testTokenUsageClock{now: time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)}
	return NewTokenUsageRecorder(path, nil, WithTokenUsageClock(clock.Now)), clock
}

func tokenUsageSwitchTotals(t *testing.T, recorder *TokenUsageRecorder) (switches, coldInput, inRequest int64) {
	t.Helper()
	rows, err := recorder.Rows(recorder.clock().Add(-24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		switches += row.AccountSwitches
		coldInput += row.AccountSwitchInputTokens
		inRequest += row.AccountSwitchesInRequest
	}
	return switches, coldInput, inRequest
}

func TestTokenUsageSwitchCountsSessionAccountMoves(t *testing.T) {
	recorder, clock := newTestTokenUsageRecorder("")
	turn := func(account, placed string, input, cached int64) {
		recorder.recordTurn("claude", account, "claude-opus-4-5", "c", tokenUsage{InputTokens: input, CachedInputTokens: cached}, true,
			tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderClaude, "claude", "s1"), sessionModel: "opus", placedAccountID: placed})
	}
	turn("acct-a", "acct-a", 100, 0)   // first turn: nothing to lose
	turn("acct-a", "acct-a", 200, 150) // sticky
	turn("acct-b", "acct-a", 300, 0)   // failover inside the request
	turn("acct-c", "acct-c", 400, 100) // moved at placement; 300 of it cold
	turn("acct-a", "acct-a", 450, 400) // acct-a's cache is still warm
	clock.now = clock.now.Add(2 * time.Hour)
	turn("acct-d", "acct-d", 500, 0) // every cache is past its lifetime
	recorder.recordTurn("claude", "acct-a", "claude-opus-4-5", "c", tokenUsage{InputTokens: 7}, true,
		tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderClaude, "claude", "s2"), sessionModel: "opus"})
	recorder.recordTurn("claude", "acct-a", "claude-opus-4-5", "c", tokenUsage{}, false, tokenUsageTurn{errorStatus: 429})
	if switches, cold, inRequest := tokenUsageSwitchTotals(t, recorder); switches != 2 || cold != 600 || inRequest != 1 {
		t.Fatalf("switches=%d cold=%d in_request=%d, want 2 600 1", switches, cold, inRequest)
	}
}

// Concurrent requests of one session that finish out of order, on the
// accounts a single failover moved between, count that failover once.
func TestTokenUsageSwitchCountsOneFailoverAcrossConcurrentTurns(t *testing.T) {
	recorder, clock := newTestTokenUsageRecorder("")
	// The failover is from a to b. The second turn on a began before it.
	for _, account := range []string{"acct-a", "acct-b", "acct-a", "acct-b", "acct-a"} {
		clock.now = clock.now.Add(time.Second)
		recorder.recordTurn("codex", account, "gpt-5", "c", tokenUsage{InputTokens: 10}, true,
			tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderCodex, "codex", "s1"), sessionModel: "gpt-5"})
	}
	if switches, _, _ := tokenUsageSwitchTotals(t, recorder); switches != 1 {
		t.Fatalf("switches = %d, want 1", switches)
	}
}

// Each model keeps its own prompt cache, so a session's side calls on
// another model and account are not switches, and fallback turns are not
// counted at all.
func TestTokenUsageSwitchIsPerModelAndSkipsFallback(t *testing.T) {
	recorder, _ := newTestTokenUsageRecorder("")
	key := tokenUsageSessionKey(accounts.ProviderClaude, "claude", "s1")
	turn := func(account, model string) {
		recorder.recordTurn("claude", account, model, "c", tokenUsage{InputTokens: 10}, true,
			tokenUsageTurn{sessionKey: key, sessionModel: model})
	}
	for range 3 {
		turn("acct-a", "fable")
		turn(tokenUsageFallbackAccount, "fable")
		turn("acct-b", "haiku")
	}
	if switches, _, _ := tokenUsageSwitchTotals(t, recorder); switches != 0 {
		t.Fatalf("switches = %d, want 0", switches)
	}
	turn("acct-c", "haiku")
	if switches, _, _ := tokenUsageSwitchTotals(t, recorder); switches != 1 {
		t.Fatalf("switches = %d after a haiku move, want 1", switches)
	}
}

// sr status shows how long the slowest turns wait for their first token (p95),
// over what every worker wrote.
func TestTokenUsageLatencyAggregatesAndEstimatesQuantiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token-usage.jsonl")
	work := func(turns int, ttfb time.Duration) {
		worker, _ := newTestTokenUsageRecorder(path)
		for range turns {
			worker.recordTurn("codex", "acct-a", "gpt-5", "c", tokenUsage{InputTokens: 1}, true, tokenUsageTurn{ttfb: ttfb, ttfbOK: true})
		}
		if err := worker.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	work(90, 300*time.Millisecond)
	work(10, 9*time.Second)
	reader, _ := newTestTokenUsageRecorder(path)
	row := singleTokenUsageRow(t, reader, nil)
	usual, _ := TokenUsageLatencyQuantileMs(row.TTFBMsBuckets, row.TTFBMsMax, 0.5)
	slow, _ := TokenUsageLatencyQuantileMs(row.TTFBMsBuckets, row.TTFBMsMax, 0.95)
	if usual < 300 || usual > 1000 || slow < 5000 || slow > 9000 {
		t.Fatalf("p50 %d ms and p95 %d ms of 90 turns at 300 ms and 10 at 9 s", usual, slow)
	}
}

func TestTokenUsageRowsFromOlderLogsStillParse(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token-usage.jsonl")
	old := `{"hour":"2026-09-27T09:00:00Z","provider":"codex","account_id":"acct-a","model":"gpt-5","client":"c","requests":2,"requests_without_usage":0,"input_tokens":10,"cached_input_tokens":4,"cache_write_input_tokens":0,"output_tokens":3,"reasoning_output_tokens":1}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	recorder, _ := newTestTokenUsageRecorder(path)
	rows, err := recorder.Rows(time.Date(2026, 9, 27, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Requests != 2 || rows[0].InputTokens != 10 {
		t.Fatalf("rows = %+v", rows)
	}
	encoded, err := json.Marshal(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded)+"\n" != old {
		t.Fatalf("row without new data changed shape:\n%s\nwant\n%s", encoded, old)
	}
}

// Through the proxy: a session moved to another account counts one switch,
// latency and the stop reason land on the row, and an upstream error counts
// under upstream_errors without counting as a turn.
func TestProxyRecordsSwitchLatencyStopAndErrors(t *testing.T) {
	const sse = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5-codex\",\"status\":\"completed\",\"usage\":{\"input_tokens\":40,\"output_tokens\":6}}}\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("X-Test-Fail") != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad request"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	recorder, _ := newTestTokenUsageRecorder("")
	handler := Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "codex-a", AuthMode: accounts.AuthModeOAuth, Token: "token-a", AccountID: "acct-a"},
			{ID: "codex-b", AuthMode: accounts.AuthModeOAuth, Token: "token-b", AccountID: "acct-b"},
		},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		TokenUsage:   recorder,
	}.Handler()
	subrouter := httptest.NewServer(handler)
	defer subrouter.Close()

	post := func(account string, fail bool) {
		request, _ := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":"hello"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(ClientNameHeader, "leos-mbp")
		request.Header.Set("X-Subrouter-Session", "switch-session")
		request.Header.Set("X-Subrouter-Account-ID", account)
		if fail {
			request.Header.Set("X-Test-Fail", "1")
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	post("codex-a", false)
	post("codex-a", false)
	post("codex-b", false)
	post("codex-b", true)

	// Requests named only by a one-shot Idempotency-Key, or by nothing (the
	// connection hash), stay out of the session memory.
	recorder.mu.Lock()
	tracked := recorder.sessions.len()
	recorder.mu.Unlock()
	for index, account := range []string{"codex-a", "codex-b", "codex-a"} {
		request, _ := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":"hello"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Subrouter-Account-ID", account)
		request.Header.Set(ClientNameHeader, "one-shot")
		if index < 2 {
			request.Header.Set("Idempotency-Key", fmt.Sprintf("once-%d", index))
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	recorder.mu.Lock()
	trackedAfter := recorder.sessions.len()
	recorder.mu.Unlock()
	if trackedAfter != tracked {
		t.Fatalf("one-shot requests added %d session entries", trackedAfter-tracked)
	}

	rowA := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.AccountID == "codex-a" && row.Client == "leos-mbp" })
	oneShot := func(row TokenUsageRow) bool { return row.Client == "one-shot" }
	if row := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return oneShot(row) && row.AccountID == "codex-b" }); row.AccountSwitches != 0 {
		t.Fatalf("one-shot request counted a switch: %+v", row)
	}
	if rowA.Requests != 2 || rowA.AccountSwitches != 0 || rowA.TTFBCount != 2 || rowA.DurationCount != 2 ||
		!reflect.DeepEqual(rowA.StopReasons, map[string]int64{"completed": 2}) {
		t.Fatalf("codex-a row = %+v", rowA)
	}
	rowB := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.AccountID == "codex-b" && row.Client == "leos-mbp" })
	if rowB.Requests != 1 || rowB.AccountSwitches != 1 || rowB.AccountSwitchInputTokens != 40 || rowB.AccountSwitchesInRequest != 0 ||
		!reflect.DeepEqual(rowB.UpstreamErrors, map[string]int64{"400": 1}) {
		t.Fatalf("codex-b row = %+v", rowB)
	}
}

// A WebSocket turn is timed from its response.create to the upstream's first
// message and to its terminal event, and carries its stop reason.
func TestProxyRecordsWebSocketTurnLatencyAndStop(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"hi"}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":11,"output_tokens":3}}}`))
		}
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	recorder, _ := newTestTokenUsageRecorder("")
	handler := Server{
		Upstream:     upstreamURL,
		Accounts:     []accounts.Account{{ID: "codex-a", AuthMode: accounts.AuthModeOAuth, Token: "token-a", AccountID: "acct-a"}},
		Sessions:     store,
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		TokenUsage:   recorder,
	}.Handler()
	subrouter := newProxyTestServer(t, handler)

	wsURL := "ws" + strings.TrimPrefix(subrouter.URL, "http") + "/v1/responses"
	conn, response, err := websocket.DefaultDialer.Dial(wsURL, http.Header{ClientNameHeader: []string{"leos-mbp"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5-codex","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Fatal(err)
		}
	}
	row := singleTokenUsageRow(t, recorder, nil)
	if row.TTFBCount != 1 || row.DurationCount != 1 || row.TTFBMsSum < 20 || row.DurationMsSum < row.TTFBMsSum ||
		!reflect.DeepEqual(row.StopReasons, map[string]int64{"incomplete:max_output_tokens": 1}) {
		t.Fatalf("row = %+v", row)
	}
}

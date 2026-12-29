package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/tokencount"
	"github.com/discordwell/subrouter/selectacct"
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
		recorder.recordTurn("claude", account, "claude-opus-4-5", "c", tokencount.Usage{InputTokens: input, CachedInputTokens: cached}, true,
			tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderClaude, "claude", "s1"), sessionModel: "opus", placedAccountID: placed})
	}
	turn("acct-a", "acct-a", 100, 0)   // first turn: nothing to lose
	turn("acct-a", "acct-a", 200, 150) // sticky
	turn("acct-b", "acct-a", 300, 0)   // failover inside the request
	turn("acct-c", "acct-c", 400, 100) // moved at placement; 300 of it cold
	turn("acct-a", "acct-a", 450, 400) // acct-a's cache is still warm
	clock.now = clock.now.Add(2 * time.Hour)
	turn("acct-d", "acct-d", 500, 0) // every cache is past its lifetime
	recorder.recordTurn("claude", "acct-a", "claude-opus-4-5", "c", tokencount.Usage{InputTokens: 7}, true,
		tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderClaude, "claude", "s2"), sessionModel: "opus"})
	recorder.recordTurn("claude", "acct-a", "claude-opus-4-5", "c", tokencount.Usage{}, false, tokenUsageTurn{errorStatus: 429})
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
		recorder.recordTurn("codex", account, "gpt-5", "c", tokencount.Usage{InputTokens: 10}, true,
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
		recorder.recordTurn("claude", account, model, "c", tokencount.Usage{InputTokens: 10}, true,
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

// box.py measures a box by the time to the first byte of its turns, which it reads out of this
// file with bounds of its own.
func TestABoxIsMeasuredByTheTimesInTheUsageFile(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3 here")
	}
	folder := t.TempDir()
	for ttfb, turns := range map[time.Duration]int{300 * time.Millisecond: 80, 9 * time.Second: 20} {
		worker := NewTokenUsageRecorder(filepath.Join(folder, "token-usage.jsonl"), nil)
		for range turns {
			worker.recordTurn("codex", "acct-a", "gpt-5", "c", tokencount.Usage{InputTokens: 1}, true, tokenUsageTurn{ttfb: ttfb, ttfbOK: true})
		}
		if err := worker.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	measure := exec.Command("python3", "-c", "import json, sys\nsys.path.insert(0, '../../ops/deploy/lightsail')\nimport on_box\non_box.STATE = sys.argv[1]\nprint(json.dumps(on_box.first_byte()))", folder)
	measure.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	out, err := measure.CombinedOutput()
	if err != nil {
		t.Fatalf("on_box.py: %v\n%s", err, out)
	}
	var box struct {
		Half, Ninety float64
		Turns        int
	}
	if err := json.Unmarshal(out, &box); err != nil || box.Turns != 100 || box.Half < 0.25 || box.Half > 0.5 || box.Ninety < 8 || box.Ninety > 16 {
		t.Fatalf("%+v (%v), want half of 100 turns within half a second and nine in ten within 16", box, err)
	}
}

// The file of an older build, up to 30 days of it, is read after an update.
func TestTokenUsageRowsFromOlderLogsStillParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token-usage.jsonl")
	old := `{"hour":"2026-09-27T09:00:00Z","provider":"codex","account_id":"acct-a","model":"gpt-5","client":"c","requests":2,"requests_without_usage":0,"input_tokens":10,"cached_input_tokens":4,"cache_write_input_tokens":0,"output_tokens":3,"reasoning_output_tokens":1}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	recorder, _ := newTestTokenUsageRecorder(path)
	if row := singleTokenUsageRow(t, recorder, nil); row.Requests != 2 || row.InputTokens != 10 || row.CachedInputTokens != 4 || row.OutputTokens != 3 {
		t.Fatalf("row = %+v", row)
	}
}

// Through the proxy: a session moved to another account counts one switch,
// latency and the stop reason land on the row, and an upstream error counts
// under upstream_errors without counting as a turn.
func TestProxyRecordsSwitchLatencyStopAndErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("X-Test-Fail") != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad request"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5-codex\",\"status\":\"completed\",\"usage\":{\"input_tokens\":40,\"output_tokens\":6}}}\n\n")
	}))
	defer upstream.Close()
	recorder, _ := newTestTokenUsageRecorder("")
	subrouter := httptest.NewServer(Server{
		Upstream: mustParseURL(t, upstream.URL),
		Accounts: []accounts.Account{
			{ID: "codex-a", AuthMode: accounts.AuthModeOAuth, Token: "token-a", AccountID: "acct-a"},
			{ID: "codex-b", AuthMode: accounts.AuthModeOAuth, Token: "token-b", AccountID: "acct-b"},
		},
		Sessions:     newSessionStore(t),
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		TokenUsage:   recorder,
	}.Handler())
	defer subrouter.Close()
	post := func(account, fail string) {
		request, _ := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":"hello"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Subrouter-Session", "switch-session")
		request.Header.Set("X-Subrouter-Account-ID", account)
		request.Header.Set("X-Test-Fail", fail)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	post("codex-a", "")
	post("codex-a", "")
	post("codex-b", "1")
	post("codex-b", "")
	awaitTokenUsageRequests(t, recorder, 3)

	a := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.AccountID == "codex-a" })
	if a.Requests != 2 || a.AccountSwitches != 0 || a.TTFBCount != 2 || a.DurationCount != 2 || !maps.Equal(a.StopReasons, map[string]int64{"completed": 2}) {
		t.Fatalf("codex-a row = %+v", a)
	}
	b := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.AccountID == "codex-b" })
	if b.Requests != 1 || b.AccountSwitches != 1 || b.AccountSwitchInputTokens != 40 || !maps.Equal(b.UpstreamErrors, map[string]int64{"400": 1}) {
		t.Fatalf("codex-b row = %+v", b)
	}
}

// A WebSocket turn is timed from its response.create to the upstream's first
// message, which the p95 of sr status shows, and to its terminal event.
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
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":11,"output_tokens":3}}}`))
		}
	}))
	defer upstream.Close()
	recorder, _ := newTestTokenUsageRecorder("")
	subrouter := newProxyTestServer(t, Server{
		Upstream:     mustParseURL(t, upstream.URL),
		Accounts:     []accounts.Account{{ID: "codex-a", AuthMode: accounts.AuthModeOAuth, Token: "token-a", AccountID: "acct-a"}},
		Sessions:     newSessionStore(t),
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		TokenUsage:   recorder,
	}.Handler())
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(subrouter.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer response.Body.Close()
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5-codex","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	awaitTokenUsageRequests(t, recorder, 1)
	if row := singleTokenUsageRow(t, recorder, nil); row.TTFBCount != 1 || row.DurationCount != 1 || row.TTFBMsSum < 20 || row.DurationMsSum < row.TTFBMsSum {
		t.Fatalf("row = %+v", row)
	}
}

// Long messages share one room, and each gives its part back. If it did not, every long answer would go uncounted
// once that room was used up, until the next restart.
func TestLongTurnsOnASocketAreCountedHoweverManyThereWere(t *testing.T) {
	leaveOfWebSocketBudget(t, 8*webSocketOwnBytes)
	var answers []string
	for n := range 8 {
		answers = append(answers, fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","usage":{"input_tokens":11,"output_tokens":3}}%s`, n, longer))
	}
	upstream := httptest.NewServer(onSockets(func(string) []string { return answers }))
	defer upstream.Close()
	recorder, _ := newTestTokenUsageRecorder("")
	client := &pooled{t: t, url: newProxyTestServer(t, Server{CodexUpstream: mustParseURL(t, upstream.URL), Accounts: []accounts.Account{login("a")},
		Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1 << 20, TokenUsage: recorder}.Handler()).URL}
	conn := client.socket("/v1/responses")
	for n, answer := range answers {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.6-sol"`+longer))
		if _, body, err := conn.ReadMessage(); string(body) != answer {
			t.Fatalf("turn %d: the client got %d bytes, %v", n, len(body), err)
		}
	}
	if row := singleTokenUsageRow(t, recorder, nil); row.Requests != 8 || row.InputTokens != 8*11 {
		t.Errorf("%d turns were counted, with %d input tokens, want 8 with 88", row.Requests, row.InputTokens)
	}
}

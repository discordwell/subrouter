package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/ledger"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tailnet"
	"github.com/discordwell/subrouter/internal/tokencount"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/gorilla/websocket"
)

// tokenUsageRows is what a recorder has of the last day.
func tokenUsageRows(t *testing.T, recorder *TokenUsageRecorder) []TokenUsageRow {
	t.Helper()
	rows, err := recorder.Rows(recorder.clock().Add(-24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func singleTokenUsageRow(t *testing.T, recorder *TokenUsageRecorder, match func(TokenUsageRow) bool) TokenUsageRow {
	t.Helper()
	rows := tokenUsageRows(t, recorder)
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
		var got int64
		for _, row := range tokenUsageRows(t, recorder) {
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

// Thirty days are kept, also those that an older build wrote, and nothing is counted twice: not the rows that two daemons wrote for one
// hour, and not a turn that was saved before.
func TestTokenUsageRecorderPersistsAndPrunes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token-usage.jsonl")
	now := time.Date(2026, 9, 26, 10, 30, 0, 0, time.UTC)
	const besides = `"cache_write_5m_input_tokens":2,"cache_write_1h_input_tokens":2,"cache_rebuilds":{"first":2},"cache_rebuild_write_tokens":{"first":2},"account_switches":2,"account_switch_input_tokens":2,` +
		`"account_switches_in_request":2,"ttfb_count":2,"ttfb_ms_sum":2,"ttfb_ms_max":2,"ttfb_ms_buckets":[2],"duration_count":2,"duration_ms_sum":2,"duration_ms_max":2,"duration_ms_buckets":[2],"stop_reasons":{"stop":2},"upstream_errors":{"500":2}`
	line := func(at time.Time, account string) string {
		return `{"hour":"` + at.Truncate(time.Hour).Format(time.RFC3339) + `","provider":"codex","account_id":"` + account + `","model":"gpt-5","client":"a","requests":2,"requests_without_usage":0,` +
			`"input_tokens":10,"cached_input_tokens":4,"cache_write_input_tokens":0,"output_tokens":3,"reasoning_output_tokens":1,` + besides + `}` + "\n"
	}
	earlier := line(now.Add(-time.Hour), "acct-1")
	if err := os.WriteFile(path, []byte(line(now.AddDate(0, 0, -31), "old")+earlier+earlier+"not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := func() *TokenUsageRecorder {
		recorder := NewTokenUsageRecorder("", nil)
		recorder.path, recorder.now = path, func() time.Time { return now }
		return recorder
	}
	first := open()
	if err := first.compact(); err != nil {
		t.Fatal(err)
	}
	first.Record("codex", "acct-1", "gpt-5", "a", tokencount.Usage{InputTokens: 5, OutputTokens: 1}, true)
	for range 2 { // the second time there is nothing new
		if err := first.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := open().Rows(now.AddDate(0, 0, -40))
	if err != nil || len(rows) != 2 || rows[0].Hour != "2026-09-26T09:00:00Z" || rows[0].Requests != 4 || rows[0].InputTokens != 20 || rows[0].CachedInputTokens != 8 || rows[0].OutputTokens != 6 || rows[1].Requests != 1 || rows[1].InputTokens != 5 {
		t.Fatalf("rows = %+v (%v), want four turns of the hour before, one of this hour, and none of a month ago", rows, err)
	}
	var had, has map[string]any
	kept, _ := json.Marshal(rows[0])
	if err := errors.Join(json.Unmarshal([]byte(earlier), &had), json.Unmarshal(kept, &has)); err != nil {
		t.Fatal(err)
	}
	for name := range had {
		if has[name] == nil {
			t.Errorf("after an update %s of the days before is gone: %s", name, kept)
		}
	}
	if body, _ := os.ReadFile(path); strings.Contains(string(body), `"old"`) {
		t.Fatalf("the file still holds a row of 31 days ago:\n%s", body)
	}
}

type fakeTokenUsageWhoIs struct{ name string }

func (f fakeTokenUsageWhoIs) Lookup(context.Context, string) (tailnet.Identity, bool) {
	return tailnet.Identity{NodeName: f.name, LoginName: "someone@example.com"}, true
}

// Who a turn is counted for. PATCHES §166: every turn of a rented machine, which
// comes with an access token, was counted as unknown.
func TestTokenUsageClientPrecedence(t *testing.T) {
	const tailnet, public, loopback = "100.100.1.2:5555", "203.0.113.9:5555", "127.0.0.1:5555"
	recorder := NewTokenUsageRecorder("", fakeTokenUsageWhoIs{name: "leos-mbp.tail1234.ts.net."})
	sandbox := requestCaller{label: "sandbox", role: accesstoken.RoleMembership}
	for _, test := range []struct {
		name, remote, client, email string
		caller                      requestCaller
		want                        string
	}{
		{name: "access token", remote: public, caller: sandbox, want: "sandbox"},
		{name: "access token before the tailnet's name", remote: tailnet, caller: sandbox, want: "sandbox"},
		{name: "header before an access token", remote: public, client: "ci-runner_1.2", caller: sandbox, want: "ci-runner_1.2"},
		{name: "the shared token has no name", remote: public, caller: requestCaller{label: callerStaticProxy}, want: "unknown"},
		{name: "invalid header falls to the hash of the email", remote: loopback, client: "bad name!", email: "Alice@Example.com", want: "user:" + userEmailHash("alice@example.com")},
		{name: "overlong header", remote: loopback, client: strings.Repeat("a", 65), want: "unknown"},
		{name: "tailnet peer", remote: tailnet, want: "leos-mbp"},
		{name: "tailnet ipv6 peer", remote: "[fd7a:115c:a1e0::1]:5555", want: "leos-mbp"},
		{name: "public address", remote: public, want: "unknown"},
	} {
		r := withRequestCaller(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), test.caller)
		r.RemoteAddr = test.remote
		if test.client != "" {
			r.Header.Set(ClientNameHeader, test.client)
		}
		resolve, _ := recorder.tokenUsageClient(r, test.email)
		if got := resolve(); got != test.want {
			t.Errorf("%s: client = %q, want %q", test.name, got, test.want)
		}
	}
}

// README tells teams how to ask: how far back, and with by=client one row for each client over
// all hours. Upstream has another name for that. What is neither is refused.
func TestTokenUsageEndpointReadsItsQuestion(t *testing.T) {
	recorder, clock := newTestTokenUsageRecorder("")
	recorder.Record("codex", "acct-1", "gpt-5", "a", tokencount.Usage{InputTokens: 10}, true)
	clock.now = clock.now.Add(time.Hour)
	recorder.Record("codex", "acct-1", "gpt-5", "a", tokencount.Usage{InputTokens: 7}, true)
	recorder.Record("codex", "acct-1", "gpt-5", "b", tokencount.Usage{InputTokens: 99}, true)
	clock.now = clock.now.Add(30 * time.Hour)
	handler := Server{AdminToken: "admin-secret", TokenUsage: recorder}.Handler()
	for question, want := range map[string]struct {
		status int
		input  []int64
	}{"token-usage": {200, nil}, "token-usage?since=48h": {200, []int64{10, 7, 99}}, "token-usage?since=48h&by=client": {200, []int64{17, 99}},
		"device-usage?since=48h": {200, []int64{17, 99}}, "token-usage?since=nope": {400, nil}, "token-usage?by=hour": {400, nil}} {
		rec := roleRequest(handler, http.MethodGet, "/_subrouter/"+question, tailnetRemote, bearer("admin-secret"))
		var answer struct{ Rows []TokenUsageRow }
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		var input []int64
		for _, row := range answer.Rows {
			input = append(input, row.InputTokens)
			if from, to := row.FirstHour, row.LastHour; row.InputTokens == 17 && (from >= to || row.Hour != "") {
				t.Errorf("%q: a client's row for two hours is from %q to %q, of the hour %q", question, from, to, row.Hour)
			}
		}
		if rec.Code != want.status || !slices.Equal(input, want.input) {
			t.Errorf("%q answers %d with rows of %v tokens, want %+v", question, rec.Code, input, want)
		}
	}
}

// sr stats prices what a move of a Codex chat costs by these counts.
func TestTokenUsageSwitchCountsSessionAccountMoves(t *testing.T) {
	type served struct {
		account, placed, model string
		input, cached          int64
		after                  time.Duration
	}
	for _, test := range []struct {
		name                      string
		turns                     []served
		switches, cold, inRequest int64
	}{
		{"one move inside a request, one at placement", []served{
			{"a", "a", "opus", 100, 0, 0},              // first turn: nothing to lose
			{"a", "a", "opus", 200, 150, 0},            // sticky
			{"b", "a", "opus", 300, 0, 0},              // failover inside the request
			{"c", "c", "opus", 400, 100, 0},            // moved at placement; 300 of it cold
			{"a", "a", "opus", 450, 400, 0},            // a's cache is still warm
			{"d", "d", "opus", 500, 0, 2 * time.Hour}}, // every cache is past its lifetime
			2, 600, 1},
		{"one failover from a to b, and turns on a that began before it end after it", []served{
			{"a", "", "gpt", 10, 0, 0}, {"b", "", "gpt", 10, 0, time.Second}, {"a", "", "gpt", 10, 0, time.Second}, {"b", "", "gpt", 10, 0, time.Second}, {"a", "", "gpt", 10, 0, time.Second}},
			1, 10, 0},
		{"side calls on another model, whose cache is its own", []served{
			{"a", "", "opus", 10, 0, 0}, {"b", "", "haiku", 10, 0, 0}, {"a", "", "opus", 10, 0, 0}, {"b", "", "haiku", 10, 0, 0}}, 0, 0, 0},
		{"turns that the fallback answers", []served{
			{"a", "", "opus", 10, 0, 0}, {tokenUsageFallbackAccount, "", "opus", 10, 0, 0}, {"a", "", "opus", 10, 0, 0}}, 0, 0, 0},
	} {
		recorder, clock := newTestTokenUsageRecorder("")
		for _, turn := range test.turns {
			clock.now = clock.now.Add(turn.after)
			recorder.recordTurn("codex", turn.account, turn.model, "c", tokencount.Usage{InputTokens: turn.input, CachedInputTokens: turn.cached}, true,
				tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderCodex, "codex", "s1"), sessionModel: turn.model, placedAccountID: turn.placed})
		}
		// Neither another session nor a refusal is a move.
		recorder.recordTurn("codex", "z", "opus", "c", tokencount.Usage{InputTokens: 7}, true,
			tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderCodex, "codex", "s2"), sessionModel: "opus"})
		recorder.recordTurn("codex", "z", "opus", "c", tokencount.Usage{}, false, tokenUsageTurn{errorStatus: 429})
		var all TokenUsageRow
		for _, row := range tokenUsageRows(t, recorder) {
			all.AccountSwitches += row.AccountSwitches
			all.AccountSwitchInputTokens += row.AccountSwitchInputTokens
			all.AccountSwitchesInRequest += row.AccountSwitchesInRequest
		}
		if all.AccountSwitches != test.switches || all.AccountSwitchInputTokens != test.cold || all.AccountSwitchesInRequest != test.inRequest {
			t.Errorf("%s: %d moves with %d cold tokens, %d of them inside a request, want %d, %d and %d", test.name, all.AccountSwitches, all.AccountSwitchInputTokens, all.AccountSwitchesInRequest, test.switches, test.cold, test.inRequest)
		}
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

// Through the proxy, by HTTP and on a socket: a chat that is on another account counts one move, how long each turn took and how it ended
// stand on its row, and a failure of the provider is counted as that and not as a turn. A turn on a socket is timed from the message that
// begins it, which the p95 of sr status shows.
func TestProxyRecordsSwitchLatencyStopAndErrors(t *testing.T) {
	const done = `{"type":"response.completed","response":{"model":"gpt-5-codex","status":"completed","usage":{"input_tokens":40,"output_tokens":6}}}`
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"hi"}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(done))
			}
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "fail") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad request"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: "+done+"\n\n")
	}))
	defer upstream.Close()
	recorder, _ := newTestTokenUsageRecorder("")
	subrouter := newProxyTestServer(t, Server{
		Upstream: mustParseURL(t, upstream.URL), Accounts: []accounts.Account{login("a", accounts.ProviderCodex), login("b", accounts.ProviderCodex), login("on-a-socket", accounts.ProviderCodex)},
		Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1 << 20, TokenUsage: recorder,
	}.Handler())
	for _, turn := range [][2]string{{"a", "hello"}, {"a", "hello"}, {"b", "fail"}, {"b", "hello"}} {
		request, _ := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":"`+turn[1]+`"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Subrouter-Session", "chat")
		request.Header.Set("X-Subrouter-Account-ID", turn[0])
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(subrouter.URL, "http")+"/v1/responses", http.Header{"X-Subrouter-Account-Id": {"on-a-socket"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	time.Sleep(150 * time.Millisecond) // nobody has begun a turn yet
	sent := time.Now()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5-codex","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	awaitTokenUsageRequests(t, recorder, 4)
	took := time.Since(sent).Milliseconds() + 1
	of := func(account string) TokenUsageRow {
		return singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.AccountID == account })
	}
	if a := of("a"); a.Requests != 2 || a.AccountSwitches != 0 || a.TTFBCount != 2 || a.DurationCount != 2 || !maps.Equal(a.StopReasons, map[string]int64{"completed": 2}) {
		t.Errorf("two turns on a: %+v", a)
	}
	if b := of("b"); b.Requests != 1 || b.AccountSwitches != 1 || b.AccountSwitchInputTokens != 40 || !maps.Equal(b.UpstreamErrors, map[string]int64{"400": 1}) {
		t.Errorf("a failure and a turn on b: %+v", b)
	}
	if s := of("on-a-socket"); s.TTFBCount != 1 || s.DurationCount != 1 || s.TTFBMsSum < 20 || s.TTFBMsSum > took || s.DurationMsSum < s.TTFBMsSum || s.InputTokens != 40 {
		t.Errorf("a turn on a socket: %+v", s)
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
	chats := newSessionStore(t)
	client := &pooled{t: t, url: newProxyTestServer(t, Server{CodexUpstream: mustParseURL(t, upstream.URL), Accounts: []accounts.Account{codexLogin("a")},
		Sessions: chats, Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1 << 20, TokenUsage: recorder}.Handler()).URL}
	conn := client.socket("/v1/responses", "X-Subrouter-Session", "thread-1")
	for n, answer := range answers {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.6-sol"`+longer))
		if _, body, err := conn.ReadMessage(); string(body) != answer {
			t.Fatalf("turn %d: the client got %d bytes, %v", n, len(body), err)
		}
	}
	if row := singleTokenUsageRow(t, recorder, nil); row.Requests != 8 || row.InputTokens != 8*11 {
		t.Errorf("%d turns were counted, with %d input tokens, want 8 with 88", row.Requests, row.InputTokens)
	}
	if chat := chats.All()[0]; len(chat.Spent) != 1 || chat.Spent[0].InputTokens != 8*11 || chat.Spent[0].OutputTokens != 8*3 {
		t.Errorf("the chat's record says %+v, want 88 tokens in and 24 out", chat.Spent) // `sr sessions` reads it
	}
}

// Why a warm chat's prompt was written again, which sr stats prices (PATCHES §119): the last turn of each row is the one that wrote it.
func TestTokenUsageNamesEachRebuildCause(t *testing.T) {
	const opus, fable, sonnet, minute = "claude-opus-5-5", "claude-fable-5-2", "claude-sonnet-5-5", time.Minute
	type turn struct {
		account, asked, served string
		after, took            time.Duration
		usage                  tokencount.Usage
		agent                  string
		unread                 bool // nobody could read the usage
	}
	usage := func(read, fiveMinutes, hour int64) tokencount.Usage {
		return tokencount.Usage{InputTokens: 5110, CachedInputTokens: read, CacheWriteInputTokens: fiveMinutes + hour, CacheWrite5mInputTokens: fiveMinutes, CacheWrite1hInputTokens: hour, OutputTokens: 50, AnthropicShaped: true}
	}
	warm, again, againShort := usage(5000, 0, 100), usage(100, 0, 5000), usage(100, 5000, 0)
	fast, otherwise := again, again
	fast.Fast, otherwise.AnthropicShaped = true, false
	before := turn{account: "a", asked: opus, served: opus, usage: warm}
	for _, row := range []struct {
		name  string
		first turn // none for a chat that is new
		last  turn
		want  string
	}{
		{"nobody knows the chat", turn{}, turn{account: "a", asked: opus, served: opus, usage: again}, "untracked"},
		{"a new chat", turn{}, turn{account: "a", asked: opus, served: opus, usage: again}, "first"},
		{"a subagent's first turn", before, turn{account: "a", asked: opus, served: opus, after: minute, usage: again, agent: "agent-1"}, "first"},
		{"another account within the hour", before, turn{account: "b", asked: opus, served: opus, after: 50 * minute, usage: again}, "switch"},
		{"another account after the hour", before, turn{account: "b", asked: opus, served: opus, after: 61 * minute, usage: again}, "expired"},
		{"Opus in the place of Fable", turn{account: "a", asked: fable, served: fable, usage: warm}, turn{account: "a", asked: fable, served: opus, after: minute, usage: again}, "substitution"},
		{"Fable is back", turn{account: "a", asked: fable, served: opus, usage: warm}, turn{account: "a", asked: fable, served: fable, after: minute, usage: again}, "substitution"},
		{"the client asks for another model", before, turn{account: "a", asked: sonnet, served: sonnet, after: minute, usage: again}, "model"},
		{"an hour without a turn", before, turn{account: "a", asked: opus, served: opus, after: 61 * minute, usage: again}, "expired"},
		{"six minutes, and the short cache", before, turn{account: "a", asked: opus, served: opus, after: 6 * minute, usage: againShort}, "expired"},
		{"six minutes, and the long cache", before, turn{account: "a", asked: opus, served: opus, after: 6 * minute, usage: again}, "other"},
		{"sent within the hour, and answered after it", before, turn{account: "a", asked: opus, served: opus, after: 70 * minute, took: 15 * minute, usage: again}, "other"},
		{"nothing has changed", before, turn{account: "a", asked: opus, served: opus, after: minute, usage: again}, "other"},
		{"another account and another model", turn{account: "a", asked: fable, served: fable, usage: warm}, turn{account: "b", asked: fable, served: opus, after: minute, usage: again}, "switch"},
		{"another model after two hours", before, turn{account: "a", asked: sonnet, served: sonnet, after: 120 * minute, usage: again}, "model"},
		{"the same model, fast", before, turn{account: "a", asked: opus, served: opus, after: minute, usage: fast}, "other"},
		{"a turn whose usage nobody could read", before, turn{account: "a", asked: opus, served: opus, after: minute, usage: again, unread: true}, ""},
		{"a provider that names its cache otherwise", before, turn{account: "a", asked: opus, served: opus, after: minute, usage: otherwise}, ""},
	} {
		recorder, clock := newTestTokenUsageRecorder("")
		key := tokenUsageSessionKey(accounts.ProviderClaude, "claude", "chat")
		if row.want == "untracked" {
			key = ""
		}
		for _, turn := range []turn{row.first, row.last} {
			if clock.now = clock.now.Add(turn.after); turn.account != "" {
				recorder.recordTurn("claude", turn.account, turn.served, "c", turn.usage, !turn.unread, tokenUsageTurn{sessionKey: key, sessionModel: "opus", agentID: turn.agent, requestedModel: turn.asked, duration: turn.took, durationOK: true})
			}
		}
		causes, written := map[string]int64{}, map[string]int64{}
		for _, r := range tokenUsageRows(t, recorder) {
			for cause, n := range r.CacheRebuilds {
				causes[cause] += n
				written[cause] += r.CacheRebuildWriteTokens[cause]
			}
		}
		want, tokens := map[string]int64{}, map[string]int64{}
		if row.want != "" {
			want[row.want], tokens[row.want] = 1, 5000
		}
		if !maps.Equal(causes, want) || !maps.Equal(written, tokens) {
			t.Errorf("%s: %v with %v tokens, want %v with %v", row.name, causes, written, want, tokens)
		}
	}
}

// Through the proxy: the write split lands on the row, fast mode is its own
// model, and the call site hands the recorder the subagent id and the model the
// client asked for, so a subagent's first turn and a change of model are told
// apart from a warm thread's rebuild.
func TestProxyRecordsClaudeCacheSplitFastModeAndRebuildCauses(t *testing.T) {
	// The upstream answers with the model that was asked for and the usage that
	// the test's own header carries.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var asked struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&asked)
		usage := r.Header.Get("X-Test-Usage")
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\""+asked.Model+"\",\"content\":[],\"usage\":"+usage+"}}\n\n"+
			claudeSSEContent+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":"+usage+"}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer upstream.Close()
	recorder, chats := NewTokenUsageRecorder("", nil), newSessionStore(t)
	subrouter := newProxyTestServer(t, Server{
		ClaudeUpstream: mustParseURL(t, upstream.URL), Sessions: chats, MaxBodyBytes: 1 << 20, TokenUsage: recorder,
		Accounts: []accounts.Account{{ID: "claude-a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-a"}},
	}.Handler())
	for i, turn := range []struct{ model, agent, usage string }{
		{"claude-opus-5-5", "", `{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5000,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":5000},"output_tokens":20}`},
		{"claude-opus-5-5", "agent-1", `{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0},"output_tokens":20,"speed":"fast"}`},
		{"claude-sonnet-5-5", "", `{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5000,"output_tokens":20}`},
		{"claude-of-tomorrow", "", `{"input_tokens":7000,"output_tokens":20}`},
	} {
		request, _ := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/messages",
			strings.NewReader(`{"model":"`+turn.model+`","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Subrouter-Agent", "claude")
		request.Header.Set("X-Subrouter-Session", "session-117")
		request.Header.Set("X-Test-Usage", turn.usage)
		if turn.agent != "" {
			request.Header.Set("X-Claude-Code-Agent-Id", turn.agent)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		awaitTokenUsageRequests(t, recorder, int64(i+1))
	}
	for _, want := range []struct {
		model             string
		written5m, hourly int64
		rebuilds          map[string]int64
	}{
		{"claude-opus-5-5", 0, 5000, map[string]int64{"first": 1}},
		{"claude-opus-5-5:fast", 3000, 0, map[string]int64{"first": 1}},
		{"claude-sonnet-5-5", 0, 0, map[string]int64{"model": 1}},
	} {
		row := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.Model == want.model })
		if row.Requests != 1 || row.CacheWrite5mInputTokens != want.written5m || row.CacheWrite1hInputTokens != want.hourly || !maps.Equal(row.CacheRebuilds, want.rebuilds) {
			t.Errorf("row = %+v, want %+v", row, want)
		}
	}
	// `sr sessions` has it all on the chat, at the prices by which sr stats adds up these rows, and says how much has none.
	price := func(model string, tokens ledger.Tokens) float64 {
		price, _, _ := models.PriceOn(model, time.Now().UTC().Format(time.DateOnly))
		return tokens.Cost(price).Total
	}
	took := price("claude-opus-5-5", ledger.Tokens{New: 10, Read: 100, Write1h: 5000, Output: 20}) + price("claude-opus-5-5:fast", ledger.Tokens{New: 10, Read: 100, Write5m: 3000, Output: 20}) +
		price("claude-sonnet-5-5", ledger.Tokens{New: 10, Read: 100, WriteUnsplit: 5000, Output: 20})
	for _, chat := range chats.All() {
		if chat.SessionID != "session-117" {
			if len(chat.Spent) > 0 {
				t.Errorf("%s has %+v of its own", chat.SessionID, chat.Spent)
			}
		} else if len(chat.Spent) != 1 || chat.Spent[0].InputTokens != 5110+3110+5110+7000 || chat.Spent[0].Unpriced != 7020 || math.Abs(chat.Spent[0].CostUSD-took) > 1e-9 {
			t.Errorf("the chat took %+v, want $%f of it", chat.Spent, took)
		}
	}
}

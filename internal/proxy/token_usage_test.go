package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/tailnet"
)

func scanTokenUsage(contentType, body string, chunk int) (tokenUsage, string, bool) {
	scanner := newTokenUsageScanner(contentType)
	data := []byte(body)
	for len(data) > 0 {
		n := chunk
		if n <= 0 || n > len(data) {
			n = len(data)
		}
		scanner.Write(data[:n])
		data = data[n:]
	}
	return scanner.Finish()
}

// The answers that no story sends. Usage is read off the bytes as they pass, so
// each one is read whole and in small pieces.
func TestTokenUsageScannerParsesProviderShapes(t *testing.T) {
	const sse, plain = "text/event-stream; charset=utf-8", "application/json"
	const written = `"input_tokens":10,"cache_read_input_tokens":2000,"cache_creation_input_tokens":5000`
	const split = `,"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":4700}`
	claude := tokenUsage{InputTokens: 7010, CachedInputTokens: 2000, CacheWriteInputTokens: 5000,
		CacheWrite5mInputTokens: 300, CacheWrite1hInputTokens: 4700, OutputTokens: 90, AnthropicShaped: true}
	claudeStream := func(end string) string {
		return `data: {"type":"message_start","message":{"model":"claude-opus-5-5","usage":{` + written + split + `,"output_tokens":1,"speed":"standard"}}}` + "\n\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{` + end + `,"output_tokens":90}}` + "\n\n" +
			`data: {"type":"message_stop"}` + "\n\n"
	}
	claudeFast := claude
	claudeFast.Fast = true
	for _, test := range []struct {
		name, contentType, body string
		wantModel               string
		want                    tokenUsage
	}{
		{"a last event longer than what is kept of a line (#442)", sse,
			`data: {"type":"response.completed","response":{"model":"gpt-5-codex","output":[{"type":"message","content":[{"type":"output_text","text":"` + strings.Repeat("x", tokenUsageLineKeepBytes+10_000) +
				`"}]}],"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":10},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":2}},"metadata":{}}}` + "\r\n\r\n",
			"gpt-5-codex", tokenUsage{InputTokens: 50, CachedInputTokens: 10, OutputTokens: 7, ReasoningOutputTokens: 2}},
		{"responses json that quotes another usage", plain,
			`{"object":"response","model":"gpt-6.2-sol","output":[{"type":"message","content":[{"type":"output_text","text":"\"usage\":{\"input_tokens\":999}"}]}],"usage":{"input_tokens":900,"input_tokens_details":{"cached_tokens":100,"cache_write_tokens":800},"output_tokens":5}}`,
			"gpt-6.2-sol", tokenUsage{InputTokens: 900, CachedInputTokens: 100, CacheWriteInputTokens: 800, OutputTokens: 5}},
		{"chat completions json", plain,
			`{"object":"chat.completion","model":"kimi-k2","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":6},"completion_tokens_details":{"reasoning_tokens":3}}}`,
			"kimi-k2", tokenUsage{InputTokens: 20, CachedInputTokens: 6, OutputTokens: 8, ReasoningOutputTokens: 3}},
		{"claude, whose end repeats the usage", sse, claudeStream(written + split), "claude-opus-5-5", claude},
		{"claude, whose end repeats it without the split", sse, claudeStream(written), "claude-opus-5-5", claude},
		{"claude json in fast mode", plain,
			`{"type":"message","model":"claude-opus-5-5","content":[],"usage":{` + written + split + `,"output_tokens":90,"speed":"fast"}}`, "claude-opus-5-5", claudeFast},
		{"a stream that breaks off", sse,
			`data: {"type":"response.created","response":{"model":"gpt-5"}}` + "\n\n" + `data: {"type":"response.output`, "gpt-5", tokenUsage{}},
		{"json that breaks off", plain, `{"usage":{"input_tokens":`, "", tokenUsage{}},
	} {
		for _, chunk := range []int{0, 1, 13} {
			usage, model, ok := scanTokenUsage(test.contentType, test.body, chunk)
			if usage != test.want || model != test.wantModel || ok != (test.want != tokenUsage{}) {
				t.Errorf("%s, %d bytes at a time: usage=%+v model=%q ok=%v, want %+v of %q", test.name, chunk, usage, model, ok, test.want, test.wantModel)
			}
		}
	}
}

func fixedClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

// Thirty days are kept, and nothing is counted twice: not the rows that two
// daemons wrote for one hour, and not a turn that was saved before.
func TestTokenUsageRecorderPersistsAndPrunes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token-usage.jsonl")
	now := time.Date(2026, 9, 26, 10, 30, 0, 0, time.UTC)
	line := func(at time.Time, account string) string {
		body, _ := json.Marshal(TokenUsageRow{Hour: at.Truncate(time.Hour).Format(time.RFC3339), Provider: "codex", AccountID: account, Model: "gpt-5", Client: "a", Requests: 2, InputTokens: 10})
		return string(body) + "\n"
	}
	earlier := line(now.Add(-time.Hour), "acct-1")
	if err := os.WriteFile(path, []byte(line(now.AddDate(0, 0, -31), "old")+earlier+earlier+"not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := func() *TokenUsageRecorder {
		recorder := NewTokenUsageRecorder("", nil)
		recorder.path, recorder.now = path, fixedClock(now)
		return recorder
	}
	first := open()
	if err := first.compact(); err != nil {
		t.Fatal(err)
	}
	first.Record("codex", "acct-1", "gpt-5", "a", tokenUsage{InputTokens: 5, OutputTokens: 1}, true)
	for range 2 { // the second time there is nothing new
		if err := first.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := open().Rows(now.AddDate(0, 0, -40))
	if err != nil || len(rows) != 2 || rows[0].Requests != 4 || rows[0].InputTokens != 20 || rows[1].Requests != 1 || rows[1].InputTokens != 5 {
		t.Fatalf("rows = %+v (%v), want four turns of the hour before, one of this hour, and none of a month ago", rows, err)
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

// sr status asks with since: 48 hours reach back past the usual day, and what
// is no time is refused.
func TestTokenUsageEndpointReadsSince(t *testing.T) {
	recorder, clock := newTestTokenUsageRecorder("")
	recorder.Record("codex", "acct-1", "gpt-5", "leos-mbp", tokenUsage{InputTokens: 10}, true)
	clock.now = clock.now.Add(30 * time.Hour)
	handler := Server{AdminToken: "admin-secret", TokenUsage: recorder}.Handler()
	for since, want := range map[string]struct{ status, rows int }{"": {200, 0}, "48h": {200, 1}, "nope": {400, 0}} {
		rec := roleRequest(handler, http.MethodGet, "/_subrouter/token-usage?since="+since, tailnetRemote, bearer("admin-secret"))
		var answer struct{ Rows []TokenUsageRow }
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		if rec.Code != want.status || len(answer.Rows) != want.rows {
			t.Errorf("since=%q answers %d with %d rows, want %+v", since, rec.Code, len(answer.Rows), want)
		}
	}
}

func TestDeviceUsageEndpointAggregatesByClientAndAccount(t *testing.T) {
	recorder := NewTokenUsageRecorder("", nil)
	now := time.Date(2026, 9, 26, 10, 15, 0, 0, time.UTC)
	recorder.now = fixedClock(now)
	recorder.Record("claude", "user@example.com", "claude-opus-5-5", "client-a", tokenUsage{InputTokens: 10, CachedInputTokens: 4, OutputTokens: 2}, true)
	recorder.now = fixedClock(now.Add(time.Hour))
	recorder.Record("claude", "user@example.com", "claude-opus-5-5", "client-a", tokenUsage{InputTokens: 7, OutputTokens: 3}, true)
	recorder.Record("claude", "user@example.com", "claude-opus-5-5", "client-b", tokenUsage{InputTokens: 99}, true)

	handler := Server{AdminToken: "admin-secret", TokenUsage: recorder}.Handler()
	req := httptest.NewRequest(http.MethodGet, "http://subrouter.example/_subrouter/device-usage?since=48h", nil)
	req.RemoteAddr = "203.0.113.5:4444"
	req.Header.Set("Authorization", "Bearer admin-secret")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.Code, resp.Body.String())
	}
	var decoded struct {
		Rows []DeviceUsageRow `json:"rows"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Rows) != 2 {
		t.Fatalf("rows = %+v, want two client rollups", decoded.Rows)
	}
	if decoded.Rows[0].Client != "client-a" || decoded.Rows[0].InputTokens != 17 || decoded.Rows[0].Requests != 2 {
		t.Fatalf("client-a row = %+v", decoded.Rows[0])
	}
	if decoded.Rows[0].FirstHour != "2026-09-26T10:00:00Z" || decoded.Rows[0].LastHour != "2026-09-26T11:00:00Z" {
		t.Fatalf("client-a hours = %+v", decoded.Rows[0])
	}
}

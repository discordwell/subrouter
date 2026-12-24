package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestTokenUsageScannerParsesProviderShapes(t *testing.T) {
	bigText := strings.Repeat("x", tokenUsageLineKeepBytes+10_000)
	responsesCompleted := `{"type":"response.completed","response":{"id":"r1","model":"gpt-5-codex","output":[{"type":"message","content":[{"type":"output_text","text":"hi \"usage\":{\"input_tokens\":999}"}]}],"usage":{"input_tokens":1200,"input_tokens_details":{"cached_tokens":1000},"output_tokens":300,"output_tokens_details":{"reasoning_tokens":120},"total_tokens":1500}}}`
	bigCompleted := `{"type":"response.completed","response":{"id":"r1","model":"gpt-5-codex","output":[{"type":"message","content":[{"type":"output_text","text":"` + bigText + `"}]}],"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":10},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":2}},"metadata":{}}}`
	tests := []struct {
		name        string
		contentType string
		body        string
		want        tokenUsage
		wantModel   string
		wantOK      bool
	}{
		{
			name:        "responses sse",
			contentType: "text/event-stream",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"model\":\"gpt-5-codex\",\"usage\":null}}\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" +
				"event: response.completed\ndata: " + responsesCompleted + "\n\n",
			want:      tokenUsage{InputTokens: 1200, CachedInputTokens: 1000, OutputTokens: 300, ReasoningOutputTokens: 120},
			wantModel: "gpt-5-codex",
			wantOK:    true,
		},
		{
			name:        "responses sse with a completed event larger than the line head",
			contentType: "text/event-stream; charset=utf-8",
			body:        "data: " + bigCompleted + "\r\n\r\n",
			want:        tokenUsage{InputTokens: 50, CachedInputTokens: 10, OutputTokens: 7, ReasoningOutputTokens: 2},
			wantModel:   "gpt-5-codex",
			wantOK:      true,
		},
		{
			name:        "responses json",
			contentType: "application/json",
			body:        `{"object":"response","model":"gpt-5","output":[],"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":1}}}`,
			want:        tokenUsage{InputTokens: 10, CachedInputTokens: 4, OutputTokens: 5, ReasoningOutputTokens: 1},
			wantModel:   "gpt-5",
			wantOK:      true,
		},
		{
			name:        "chat completions json",
			contentType: "application/json",
			body:        `{"object":"chat.completion","model":"kimi-k2","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":6},"completion_tokens_details":{"reasoning_tokens":3}}}`,
			want:        tokenUsage{InputTokens: 20, CachedInputTokens: 6, OutputTokens: 8, ReasoningOutputTokens: 3},
			wantModel:   "kimi-k2",
			wantOK:      true,
		},
		{
			name:        "anthropic stream",
			contentType: "text/event-stream",
			body: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-4-5\",\"usage\":{\"input_tokens\":12,\"cache_read_input_tokens\":3000,\"cache_creation_input_tokens\":200,\"output_tokens\":1}}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"secret prompt text\"}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":450}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			want:      tokenUsage{InputTokens: 3212, CachedInputTokens: 3000, CacheWriteInputTokens: 200, OutputTokens: 450, AnthropicShaped: true},
			wantModel: "claude-opus-4-5",
			wantOK:    true,
		},
		{
			name:        "anthropic json",
			contentType: "application/json",
			body:        `{"id":"msg","type":"message","model":"claude-sonnet-4-5","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":7,"cache_read_input_tokens":100,"cache_creation_input_tokens":0,"output_tokens":9}}`,
			want:        tokenUsage{InputTokens: 107, CachedInputTokens: 100, OutputTokens: 9, AnthropicShaped: true},
			wantModel:   "claude-sonnet-4-5",
			wantOK:      true,
		},
		{
			name:        "truncated sse stream",
			contentType: "text/event-stream",
			body:        "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"model\":\"gpt-5\"}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output",
			wantModel:   "gpt-5",
		},
		{
			name:        "malformed json",
			contentType: "application/json",
			body:        `{"usage":{"input_tokens":`,
		},
		{
			name:        "json without usage",
			contentType: "application/json",
			body:        `{"error":{"message":"nope"}}`,
		},
	}
	for _, test := range tests {
		for _, chunk := range []int{0, 1, 7, 4096} {
			t.Run(fmt.Sprintf("%s/chunk=%d", test.name, chunk), func(t *testing.T) {
				usage, model, ok := scanTokenUsage(test.contentType, test.body, chunk)
				if ok != test.wantOK || usage != test.want || model != test.wantModel {
					t.Fatalf("got usage=%+v model=%q ok=%v, want usage=%+v model=%q ok=%v", usage, model, ok, test.want, test.wantModel, test.wantOK)
				}
			})
		}
	}
}

func fixedClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

func TestTokenUsageRecorderPersistsAndPrunes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token-usage.jsonl")
	now := time.Date(2026, 9, 26, 10, 30, 0, 0, time.UTC)
	stale := TokenUsageRow{Hour: now.Add(-31 * 24 * time.Hour).Truncate(time.Hour).Format(time.RFC3339), Provider: "codex", AccountID: "old", Model: "gpt-4", Client: "x", Requests: 9}
	kept := TokenUsageRow{Hour: "2026-09-26T09:00:00Z", Provider: "codex", AccountID: "acct-1", Model: "gpt-5", Client: "a", Requests: 2, InputTokens: 10}
	var seed strings.Builder
	for _, row := range []TokenUsageRow{stale, kept, kept} {
		line, _ := json.Marshal(row)
		seed.Write(line)
		seed.WriteByte('\n')
	}
	seed.WriteString("not json\n")
	if err := os.WriteFile(path, []byte(seed.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	first := NewTokenUsageRecorder("", nil)
	first.path = path
	first.now = fixedClock(now)
	if err := first.compact(); err != nil {
		t.Fatal(err)
	}
	first.Record("codex", "acct-1", "gpt-5", "a", tokenUsage{InputTokens: 5, OutputTokens: 1}, true)
	// Unflushed usage is visible before it reaches the file.
	rows, err := first.Rows(now.Add(-2 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Requests != 4 || rows[0].InputTokens != 20 || rows[1].Requests != 1 {
		t.Fatalf("rows before flush = %+v", rows)
	}
	if err := first.Flush(); err != nil {
		t.Fatal(err)
	}
	// A second flush with nothing new must not double count.
	if err := first.Flush(); err != nil {
		t.Fatal(err)
	}

	second := NewTokenUsageRecorder("", nil)
	second.path = path
	second.now = fixedClock(now.Add(time.Minute))
	rows, err = second.Rows(now.Add(-40 * 24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("reloaded rows = %+v, want the two recent rows and no stale one", rows)
	}
	if rows[0].Hour != "2026-09-26T09:00:00Z" || rows[0].Requests != 4 || rows[1].Hour != "2026-09-26T10:00:00Z" || rows[1].Requests != 1 || rows[1].InputTokens != 5 {
		t.Fatalf("reloaded rows = %+v", rows)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `"account_id":"old"`) {
		t.Fatalf("stale row survived compaction:\n%s", body)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
}

type fakeTokenUsageWhoIs struct {
	calls atomic.Int32
	name  string
}

func (f *fakeTokenUsageWhoIs) Lookup(_ context.Context, _ string) (tailnet.Identity, bool) {
	f.calls.Add(1)
	if f.name == "" {
		return tailnet.Identity{}, false
	}
	return tailnet.Identity{NodeName: f.name, LoginName: "someone@example.com"}, true
}

func TestTokenUsageClientPrecedence(t *testing.T) {
	whois := &fakeTokenUsageWhoIs{name: "leos-mbp.tail1234.ts.net."}
	recorder := NewTokenUsageRecorder("", whois)
	caller := requestCaller{}
	request := func(remote, client, email string) *http.Request {
		r := withRequestCaller(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), caller)
		r.RemoteAddr = remote
		if client != "" {
			r.Header.Set(ClientNameHeader, client)
		}
		return r
	}
	tests := []struct {
		name         string
		remote       string
		client       string
		email        string
		caller       requestCaller
		want         string
		wantBlocking bool
	}{
		{name: "access token", remote: "203.0.113.9:5555", caller: requestCaller{label: "sandbox", role: accesstoken.RoleMembership}, want: "sandbox"},
		{name: "access token before a lookup", remote: "100.100.1.2:5555", caller: requestCaller{label: "laptop", role: accesstoken.RolePeer}, want: "laptop"},
		{name: "header before an access token", remote: "203.0.113.9:5555", client: "ci-runner", caller: requestCaller{label: "sandbox", role: accesstoken.RoleMembership}, want: "ci-runner"},
		{name: "a caller without a token has no name", remote: "203.0.113.9:5555", caller: requestCaller{label: callerStaticProxy}, want: "unknown"},
		{name: "header wins", remote: "100.100.1.2:5555", client: "ci-runner_1.2", email: "a@example.com", want: "ci-runner_1.2"},
		{name: "invalid header falls to email hash", remote: "127.0.0.1:5555", client: "bad name!", email: "Alice@Example.com", want: "user:" + userEmailHash("alice@example.com")},
		{name: "overlong header ignored", remote: "127.0.0.1:5555", client: strings.Repeat("a", 65), want: "unknown"},
		{name: "tailnet peer", remote: "100.100.1.2:5555", want: "leos-mbp", wantBlocking: true},
		{name: "tailnet ipv6 peer", remote: "[fd7a:115c:a1e0::1]:5555", want: "leos-mbp", wantBlocking: true},
		{name: "loopback without identity", remote: "127.0.0.1:5555", want: "unknown"},
		{name: "public address is not looked up", remote: "203.0.113.9:5555", want: "unknown"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder.clientCache = map[string]tokenUsageClientEntry{}
			caller = test.caller
			resolve, blocking := recorder.tokenUsageClient(request(test.remote, test.client, test.email), test.email)
			if blocking != test.wantBlocking {
				t.Fatalf("blocking = %v, want %v", blocking, test.wantBlocking)
			}
			if got := resolve(); got != test.want {
				t.Fatalf("client = %q, want %q", got, test.want)
			}
		})
	}
	caller = requestCaller{}
	// A resolved tailnet peer is cached, so the next request neither blocks
	// nor spawns another lookup.
	first, _ := recorder.tokenUsageClient(request("[fd7a:115c:a1e0::1]:6000", "", ""), "")
	_ = first()
	calls := whois.calls.Load()
	resolve, blocking := recorder.tokenUsageClient(request("[fd7a:115c:a1e0::1]:6001", "", ""), "")
	if blocking || resolve() != "leos-mbp" || whois.calls.Load() != calls {
		t.Fatalf("cached tailnet lookup: blocking=%v calls=%d->%d", blocking, calls, whois.calls.Load())
	}
}

func TestTokenUsageEndpointRequiresAdminAndKeepsShape(t *testing.T) {
	recorder := NewTokenUsageRecorder("", nil)
	recorder.Record("codex", "acct-1", "gpt-5", "leos-mbp", tokenUsage{InputTokens: 10, CachedInputTokens: 4, OutputTokens: 2, ReasoningOutputTokens: 1}, true)
	handler := Server{AdminToken: "admin-secret", TokenUsage: recorder}.Handler()

	anonymous := httptest.NewRequest(http.MethodGet, "http://subrouter.example/_subrouter/token-usage", nil)
	anonymous.RemoteAddr = "203.0.113.5:4444"
	recorderResponse := httptest.NewRecorder()
	handler.ServeHTTP(recorderResponse, anonymous)
	if recorderResponse.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", recorderResponse.Code)
	}

	admin := httptest.NewRequest(http.MethodGet, "http://subrouter.example/_subrouter/token-usage?since=48h", nil)
	admin.RemoteAddr = "203.0.113.5:4444"
	admin.Header.Set("Authorization", "Bearer admin-secret")
	adminResponse := httptest.NewRecorder()
	handler.ServeHTTP(adminResponse, admin)
	if adminResponse.Code != http.StatusOK {
		t.Fatalf("admin status = %d body=%s", adminResponse.Code, adminResponse.Body.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(adminResponse.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"since", "generated_at", "rows"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("response missing %q: %s", key, adminResponse.Body.String())
		}
	}
	if len(decoded) != 3 {
		t.Fatalf("response keys = %v, want exactly since/generated_at/rows", decoded)
	}
	rows := decoded["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", rows)
	}
	row := rows[0].(map[string]any)
	wantKeys := []string{"hour", "provider", "account_id", "model", "client", "requests", "requests_without_usage", "input_tokens", "cached_input_tokens", "cache_write_input_tokens", "output_tokens", "reasoning_output_tokens"}
	if len(row) != len(wantKeys) {
		t.Fatalf("row keys = %v, want %v", row, wantKeys)
	}
	for _, key := range wantKeys {
		if _, ok := row[key]; !ok {
			t.Fatalf("row missing %q: %v", key, row)
		}
	}
	if row["client"] != "leos-mbp" || row["input_tokens"].(float64) != 10 || row["reasoning_output_tokens"].(float64) != 1 {
		t.Fatalf("row = %v", row)
	}

	bad := httptest.NewRequest(http.MethodGet, "http://subrouter.example/_subrouter/token-usage?since=nope", nil)
	bad.RemoteAddr = "203.0.113.5:4444"
	bad.Header.Set("Authorization", "Bearer admin-secret")
	badResponse := httptest.NewRecorder()
	handler.ServeHTTP(badResponse, bad)
	if badResponse.Code != http.StatusBadRequest {
		t.Fatalf("bad since status = %d, want 400", badResponse.Code)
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

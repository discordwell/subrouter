package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

func TestServeClaudeFableFallbackViaAPIKey(t *testing.T) {
	var captured *http.Request
	var capturedBody string
	rt := bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		captured = req
		b, _ := io.ReadAll(req.Body)
		capturedBody = string(b)
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"type":"message","usage":{"output_tokens":3}}`)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	})
	s := Server{ClaudeFableAPIKey: "sk-ant-fable-key", Transport: rt}

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-fable-5","context_management":{"edits":[]},"max_tokens":8,"messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer oauth-should-be-dropped")
	rec := httptest.NewRecorder()

	if !s.serveClaudeFableFallback(rec, req) {
		t.Fatal("expected fable request to be handled")
	}
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if captured == nil {
		t.Fatal("no upstream request captured")
	}
	if captured.URL.String() != "https://api.anthropic.com/v1/messages" {
		t.Fatalf("upstream URL = %q", captured.URL.String())
	}
	if captured.Header.Get("X-Api-Key") != "sk-ant-fable-key" {
		t.Fatalf("x-api-key = %q, want the fable key", captured.Header.Get("X-Api-Key"))
	}
	if captured.Header.Get("Authorization") != "" {
		t.Fatalf("Authorization should be dropped, got %q", captured.Header.Get("Authorization"))
	}
	if strings.Contains(capturedBody, "context_management") {
		t.Fatalf("context_management not stripped from forwarded body: %s", capturedBody)
	}
}

// Bedrock comes before the paid key, which takes the turn whatever Bedrock fails
// with. Without a key, Bedrock's refusal is the answer.
func TestThePaidRoutesOfFableInTheirOrder(t *testing.T) {
	answer := func(status int) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"type":"message"}`)), Header: http.Header{"Content-Type": {"application/json"}}}
	}
	for _, row := range []struct {
		bedrock int // 0: no connection
		key     string
		want    int
		keyUsed bool
	}{
		{200, "key", 200, false},
		{429, "key", 200, true},
		{503, "key", 200, true},
		{500, "key", 200, true},
		{403, "key", 200, true},
		{0, "key", 200, true},
		{429, "", 429, false},
	} {
		keyUsed := false
		s := fableStreamTestServer(func(*http.Request) (*http.Response, error) {
			if row.bedrock == 0 {
				return nil, errors.New("connection reset by peer")
			}
			return answer(row.bedrock), nil
		})
		s.ClaudeFableAPIKey, s.Transport = row.key, bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
			keyUsed = true
			return answer(200), nil
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{}"))
		resp, ok := s.claudeFableFallbackResponse(req, []byte(`{"model":"claude-fable-5","max_tokens":8,"messages":[]}`))
		if !ok {
			t.Errorf("Bedrock %d, key %q: no answer", row.bedrock, row.key)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != row.want || keyUsed != row.keyUsed {
			t.Errorf("Bedrock %d, key %q: %d, the key was used: %v", row.bedrock, row.key, resp.StatusCode, keyUsed)
		}
	}
}

// The Bedrock fallback serves the Fable version that the client asked for, in one
// piece or as a stream, and the cost log names that model at its own prices.
func TestServeClaudeFableFallbackServesTheRequestedFableModel(t *testing.T) {
	million := bedrockUsage{InputTokens: 1_000_000, OutputTokens: 1_000_000}
	for _, row := range []struct {
		asked, served string
		stream        bool
	}{
		{"claude-fable-5-2[1m]", "us.anthropic.claude-fable-5-2", false},
		{"claude-fable-5-1", "us.anthropic.claude-fable-5-1", false},
		{"us.anthropic.claude-fable-5-2", "us.anthropic.claude-fable-5-2", false},
		{"fable", "us.anthropic.claude-fable-5", false},
		{"claude-fable-5-2[1m]", "us.anthropic.claude-fable-5-2", true},
	} {
		var path string
		s := fableStreamTestServer(func(req *http.Request) (*http.Response, error) {
			path = req.URL.Path
			body, kind := []byte(`{"type":"message","usage":{"input_tokens":1000000,"output_tokens":1000000}}`), "application/json"
			if row.stream {
				kind = "application/vnd.amazon.eventstream"
				body = append(buildEventStreamFrame(t, `{"type":"message_start","message":{"usage":{"input_tokens":1000000}}}`),
					buildEventStreamFrame(t, `{"type":"message_delta","usage":{"output_tokens":1000000}}`)...)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{"Content-Type": {kind}}}, nil
		})
		s.Bedrock.CostLogPath = filepath.Join(t.TempDir(), "bedrock-cost.jsonl")
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":%v,"max_tokens":8,"messages":[]}`, row.asked, row.stream)))
		rec := httptest.NewRecorder()
		if !s.serveClaudeFableFallback(rec, req) || rec.Code != http.StatusOK || row.stream != strings.Contains(rec.Body.String(), "event: message_delta") {
			t.Fatalf("%s: not served (status %d, body %q)", row.asked, rec.Code, rec.Body.String())
		}
		way := map[bool]string{false: "/invoke", true: "/invoke-with-response-stream"}[row.stream]
		if want := "/model/" + row.served + way; path != want {
			t.Errorf("%s: Bedrock was asked at %q, want %q", row.asked, path, want)
		}
		// A stream's record is written after its last byte.
		var record bedrockCostRecord
		for deadline := time.Now().Add(5 * time.Second); record.Model == "" && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			raw, _ := os.ReadFile(s.Bedrock.CostLogPath)
			_ = json.Unmarshal(bytes.TrimSpace(raw), &record)
		}
		if want := million.costUSD(row.served); record.Model != row.served || record.CostUSD != want || want == 0 {
			t.Errorf("%s: the cost log says %q at $%v, want %q at $%v", row.asked, record.Model, record.CostUSD, row.served, want)
		}
	}
}

// A streamed Fable 5.2 request goes to Fable 5.2's streaming endpoint, and
// Bedrock throttling a Fable 5.2 request is logged as Fable 5.2, and the quota
// bump still asks for Fable 5's per-minute quota, the one every Fable id keys
// to.
func TestABedrockThrottleOnFable52NamesItAndBumpsFable5sQuota(t *testing.T) {
	quotas := &mockServiceQuotas{current: 200_000}
	var logs bytes.Buffer
	s := Server{
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		Bedrock: &BedrockConfig{
			Regions: []string{"us-east-1"},
			Sources: []BedrockCredentialSource{{Name: "aw0", Credentials: staticBedrockCreds(), Bumper: newTestBumper(quotas)}},
			Transport: bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Body:       io.NopCloser(strings.NewReader(`{"message":"Too many tokens, please wait before trying again."}`)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			}),
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{}"))
	resp, ok := s.claudeFableFallbackResponse(req, []byte(`{"model":"claude-fable-5-2[1m]","max_tokens":8,"messages":[]}`))
	if !ok || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("ok=%v resp=%v; want Bedrock's 429 as the chain's answer", ok, resp)
	}
	resp.Body.Close()
	if !strings.Contains(logs.String(), "model=us.anthropic.claude-fable-5-2 ") {
		t.Fatalf("logs:\n%s\nwant the throttle logged against us.anthropic.claude-fable-5-2", logs.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		quotas.mu.Lock()
		codes := append([]string(nil), quotas.codes...)
		quotas.mu.Unlock()
		if len(codes) > 0 {
			for _, code := range codes {
				if code != "L-9B258944" {
					t.Fatalf("quota codes = %v, want only Fable 5's L-9B258944", codes)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no quota increase requested for the throttled Fable 5.2 request")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUsageLimitRetryTransportClaudeFableFallsBackAfterPoolExhausted(t *testing.T) {
	server, store := claudeFailoverServer(t)
	if _, err := store.Put("claude", "session-fable", "cooked@example.com", ""); err != nil {
		t.Fatal(err)
	}
	// Every OAuth account is genuinely out of quota.
	stub := &stubRoundTripper{responses: func(req *http.Request) *http.Response {
		h := http.Header{}
		h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`)),
			Header:     h,
		}
	}}
	bedrockRT := bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"type":"message","usage":{"output_tokens":3}}`)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	})
	server.Bedrock = &BedrockConfig{
		Regions:   []string{"us-east-1"},
		Sources:   []BedrockCredentialSource{{Name: "aw0", Credentials: staticBedrockCreds()}},
		Transport: bedrockRT,
	}
	fableBody := []byte(`{"model":"claude-fable-5","max_tokens":8,"messages":[]}`)
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(fableBody))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(fableBody)), nil }
	req.Header.Set("Authorization", "Bearer tok-cooked")
	transport := usageLimitRetryTransport{
		base:        stub,
		server:      &server,
		provider:    accounts.ProviderClaude,
		agent:       "claude",
		session:     "session-fable",
		account:     "cooked@example.com",
		method:      http.MethodPost,
		path:        "/v1/messages",
		maxAttempts: 4,
		fableFallback: func() (*http.Response, bool) {
			return server.claudeFableFallbackResponse(req, fableBody)
		},
	}
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 from bedrock after pool exhausted", response.StatusCode)
	}
	if stub.calls != 2 {
		t.Fatalf("pool attempts = %d, want 2 (both OAuth accounts tried before fallback)", stub.calls)
	}
	body, _ := io.ReadAll(response.Body)
	if !strings.Contains(string(body), `"type":"message"`) {
		t.Fatalf("fallback body = %q, want bedrock message", body)
	}
}

func TestOauthRetryCandidateSkipsAPIKeyAccountsWhenOAuthOnly(t *testing.T) {
	server, _ := claudeFailoverServer(t)
	server.Accounts = append(server.Accounts, accounts.Account{
		ID: "apikey-fallback", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "sk-ant-pool-key",
	})
	tried := map[string]struct{}{
		"cooked@example.com": {},
		"fresh@example.com":  {},
	}
	if _, err := server.oauthRetryCandidate(t.Context(), accounts.ProviderClaude, "claude", "s", "", "", tried, true, false); err == nil {
		t.Fatal("oauthOnly must not hand out the API-key pool account")
	}
	account, err := server.oauthRetryCandidate(t.Context(), accounts.ProviderClaude, "claude", "s", "", "", tried, false, false)
	if err != nil {
		t.Fatalf("non-oauthOnly retry should use the API-key account: %v", err)
	}
	if account.AuthMode != accounts.AuthModeAPIKey {
		t.Fatalf("account = %+v, want the API-key fallback", account)
	}
}

// Bedrock refuses fields and tools that Claude Code sends to Anthropic (a 400,
// "context_management: Extra inputs are not permitted", seen live), and each such
// turn went past it to the paid key. Its cache is asked for an hour.
func TestWhatBedrockIsAskedForAFableTurn(t *testing.T) {
	const search = `{"type":"web_search_20250305","name":"web_search","max_uses":8}`
	const bash, edit = `{"name":"Bash","input_schema":{"type":"object"}}`, `{"type":"text_editor_20250124","name":"str_replace_editor"}`
	for _, row := range []struct {
		fields     string
		has, lacks []string
	}{
		{`"context_management":{"edits":[]}`, []string{"anthropic_version"}, []string{"context_management", "tools"}},
		{`"tools":[` + search + `,` + bash + `,` + edit + `]`, []string{`"Bash"`, "text_editor_20250124"}, []string{"web_search"}},
		{`"tools":[` + search + `]`, nil, []string{"tools"}},
		{`"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}]`, []string{`"ttl":"1h"`}, nil},
	} {
		var asked string
		s := fableStreamTestServer(func(req *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(req.Body)
			asked = string(b)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"type":"message"}`)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})
		resp, err := s.claudeFableBedrockResponse(t.Context(), []byte(`{"model":"claude-fable-5","max_tokens":8,"messages":[],`+row.fields+`}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		for _, want := range row.has {
			if !strings.Contains(asked, want) {
				t.Errorf("%s: Bedrock is asked without %s: %s", row.fields, want, asked)
			}
		}
		for _, unwanted := range row.lacks {
			if strings.Contains(asked, unwanted) {
				t.Errorf("%s: Bedrock is asked with %s: %s", row.fields, unwanted, asked)
			}
		}
	}
}

// bedrockPrimaryServer builds a Server with the Bedrock gateway configured and
// FableBedrockPrimary enabled, whose Bedrock upstream returns the given status
// and body.
func bedrockPrimaryServer(status int, body string) Server {
	rt := bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	})
	return Server{
		MaxBodyBytes:        1 << 20,
		FableBedrockPrimary: true,
		Bedrock:             &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: rt},
	}
}

// With Bedrock first, its answer is the client's. When it refuses, nothing has been
// written and the turn's body is whole for the pool.
func TestServeClaudeFableBedrockPrimary(t *testing.T) {
	const body = `{"model":"claude-fable-5","max_tokens":8,"messages":[]}`
	for status, answer := range map[int]string{200: `{"model":"claude-fable-5"}`, 429: `{"message":"Too many requests"}`} {
		s := bedrockPrimaryServer(status, answer)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		rec := httptest.NewRecorder()
		if served := s.serveClaudeFableBedrockPrimary(rec, req); served != (status == 200) {
			t.Fatalf("Bedrock %d: served = %v", status, served)
		}
		if status == 200 {
			if rec.Code != 200 || rec.Body.String() != answer {
				t.Errorf("the client got %d %q", rec.Code, rec.Body.String())
			}
			continue
		}
		if left, err := io.ReadAll(req.Body); err != nil || string(left) != body || rec.Body.Len() != 0 {
			t.Errorf("after the refusal the body is %q (%v), and the client has %q", left, err, rec.Body.String())
		}
	}
}

func fableStreamTestServer(rt bedrockRoundTripFunc) Server {
	return Server{Bedrock: &BedrockConfig{
		Regions:   []string{"us-east-1"},
		Sources:   []BedrockCredentialSource{{Name: "aw0", Credentials: staticBedrockCreds()}},
		Transport: rt,
	}}
}

var fableStreamTestBody = []byte(`{"model":"claude-fable-5","stream":true,"max_tokens":8,"messages":[]}`)

// A Bedrock stream that breaks off before the client has read anything that it
// shows is sent again, unseen. Thinking and a tool's input are kept back for a
// moment for that. After the first text, or once that moment is over, the client
// gets the error, since a second try would double what it has shown.
func TestABedrockStreamThatShedsBeforeContentIsSentAgain(t *testing.T) {
	const (
		start   = `{"type":"message_start","message":{"usage":{"input_tokens":4}}}`
		thinks  = `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`
		thought = `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`
		writes  = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
		text    = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`
		calls   = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_y","name":"Bash","input":{}}}`
		primes  = `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`
		input   = `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls\"}"}}`
		closes  = `{"type":"content_block_stop","index":0}`
		ends    = `{"type":"message_delta","usage":{"output_tokens":9}}`
		stop    = `{"type":"message_stop"}`
		shed    = `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
		wrong   = `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`
	)
	stream := func(events ...string) (all []byte) {
		for _, event := range events {
			all = append(all, buildEventStreamFrame(t, event)...)
		}
		return all
	}
	good := stream(start, writes, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"second"}}`, stop)
	for _, row := range []struct {
		name   string
		first  []byte
		always bool // Bedrock never gets better
		late   bool // the moment for which it is kept back is over
		tries  int
		status int
		has    []string
	}{
		{"late: the thinking that came is out", stream(start, thinks, thought, shed), false, true, 1, 200, []string{"hmm", "overloaded_error"}},
		{"late, but nothing was thought yet", stream(start, thinks, shed), false, true, 2, 200, []string{"second"}},
		{"at once", stream(shed), false, false, 2, 200, []string{"second"}},
		{"at once, each time", stream(shed), true, false, claudeFableBedrockStreamAttempts, 503, []string{"overloaded_error"}},
		{"a throttle of AWS", buildBedrockExceptionFrame(t, "throttlingException", `{"message":"Too many requests"}`), false, false, 2, 200, []string{"second"}},
		{"after the start", stream(start, shed), false, false, 2, 200, []string{"second"}},
		{"after a block began", stream(start, thinks, shed), false, false, 2, 200, []string{"second"}},
		{"in early thinking", stream(start, thinks, thought, thought, shed), false, false, 2, 200, []string{"second"}},
		{"after an empty first piece", stream(start, calls, primes, shed), false, false, 2, 200, []string{"second"}},
		{"in a tool's input", stream(start, calls, input, shed), false, false, 2, 200, []string{"second"}},
		{"after text", stream(start, writes, text, shed), false, false, 1, 200, []string{"hi", "overloaded_error"}},
		{"the request is wrong", stream(wrong), false, false, 1, 503, []string{"invalid_request_error"}},
		{"not at all: a tool is called", stream(start, calls, input, closes, ends, stop), false, false, 1, 200, []string{"toolu_y", `{\"command\":\"ls\"}`, "event: message_stop"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			if row.late {
				saved := claudeFableBedrockCommitWindow
				claudeFableBedrockCommitWindow = 0
				defer func() { claudeFableBedrockCommitWindow = saved }()
			} else {
				t.Parallel() // these wait for the pause between two tries
			}
			tries := 0
			s := fableStreamTestServer(func(*http.Request) (*http.Response, error) {
				body := good
				if tries++; tries == 1 || row.always {
					body = row.first
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{"Content-Type": {"application/vnd.amazon.eventstream"}}}, nil
			})
			resp, err := s.claudeFableBedrockResponse(t.Context(), fableStreamTestBody)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != row.status || tries != row.tries {
				t.Errorf("%d after %d tries (%v), want %d after %d", resp.StatusCode, tries, err, row.status, row.tries)
			}
			for _, want := range row.has {
				if !strings.Contains(string(got), want) {
					t.Errorf("the client's answer lacks %s: %s", want, got)
				}
			}
			if row.tries == 2 && (strings.Contains(string(got), "overloaded_error") || strings.Contains(string(got), "hmm") || strings.Contains(string(got), "toolu_y")) {
				t.Errorf("the client sees the first try: %s", got)
			}
		})
	}
}

func TestUpgradeEphemeralCacheTTL(t *testing.T) {
	body := []byte(`{"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],` +
		`"tools":[{"name":"Bash","input_schema":{},"cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"escaped literal: \"cache_control\":{\"type\":\"ephemeral\"}","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`)
	got := string(upgradeEphemeralCacheTTL(body))
	if n := strings.Count(got, `"cache_control":{"type":"ephemeral","ttl":"1h"}`); n != 2 {
		t.Fatalf("upgraded blocks = %d, want 2 (system and tools): %s", n, got)
	}
	if !strings.Contains(got, `"ttl":"5m"`) {
		t.Fatalf("explicit 5m ttl must be respected: %s", got)
	}
	if !strings.Contains(got, `escaped literal: \"cache_control\"`) {
		t.Fatalf("string content must be untouched: %s", got)
	}
}

func TestBedrockCostSplitsCacheWriteTTL(t *testing.T) {
	u := bedrockUsage{
		CacheWriteTokens: 1_000_000,
		CacheCreation:    bedrockCacheCreation{Ephemeral5m: 400_000, Ephemeral1h: 600_000},
	}
	got := u.costUSD("us.anthropic.claude-fable-5")
	want := 0.4*12.5 + 0.6*20
	if got < want-0.001 || got > want+0.001 {
		t.Fatalf("split cost = %f, want %f", got, want)
	}
	// Without the split, everything prices at the 5m rate.
	u2 := bedrockUsage{CacheWriteTokens: 1_000_000}
	if got2 := u2.costUSD("us.anthropic.claude-fable-5"); got2 != 12.5 {
		t.Fatalf("legacy cost = %f, want 12.5", got2)
	}
}

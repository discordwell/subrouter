package proxy

import (
	"fmt"
	"io"
	"maps"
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

// PATCHES §119: the recorder splits cache writes by lifetime, labels fast
// mode, and counts each cache rebuild under its cause.

func TestTokenUsageScannerSplitsAnthropicCacheWrites(t *testing.T) {
	start := func(usage string) string {
		return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\",\"usage\":" + usage + "}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	}
	delta := func(usage string) string {
		return "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":" + usage + "}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	}
	const split = `"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":4700}`
	tests := []struct {
		name, contentType, body string
		want                    tokenUsage
	}{
		{
			name:        "sse whose message_delta repeats the final usage",
			contentType: "text/event-stream",
			body: start(`{"input_tokens":10,"cache_read_input_tokens":2000,"cache_creation_input_tokens":5000,`+split+`,"output_tokens":1}`) +
				delta(`{"input_tokens":10,"cache_read_input_tokens":2000,"cache_creation_input_tokens":5000,`+split+`,"output_tokens":90}`),
			want: tokenUsage{InputTokens: 7010, CachedInputTokens: 2000, CacheWriteInputTokens: 5000,
				CacheWrite5mInputTokens: 300, CacheWrite1hInputTokens: 4700, OutputTokens: 90, AnthropicShaped: true},
		},
		{
			name:        "sse whose message_delta repeats the totals without the breakdown",
			contentType: "text/event-stream",
			body: start(`{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":5000,`+split+`,"output_tokens":1}`) +
				delta(`{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":5000,"output_tokens":90}`),
			want: tokenUsage{InputTokens: 5010, CacheWriteInputTokens: 5000,
				CacheWrite5mInputTokens: 300, CacheWrite1hInputTokens: 4700, OutputTokens: 90, AnthropicShaped: true},
		},
		{
			name:        "sse without a breakdown",
			contentType: "text/event-stream",
			body: start(`{"input_tokens":10,"cache_read_input_tokens":2000,"cache_creation_input_tokens":500,"output_tokens":1}`) +
				delta(`{"output_tokens":90}`),
			want: tokenUsage{InputTokens: 2510, CachedInputTokens: 2000, CacheWriteInputTokens: 500, OutputTokens: 90, AnthropicShaped: true},
		},
		{
			name:        "sse in fast mode",
			contentType: "text/event-stream",
			body: start(`{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1,"speed":"fast"}`) +
				delta(`{"output_tokens":90,"speed":"fast"}`),
			want: tokenUsage{InputTokens: 10, OutputTokens: 90, AnthropicShaped: true, Fast: true},
		},
		{
			name:        "json with a breakdown, in fast mode",
			contentType: "application/json",
			body:        `{"type":"message","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":4,"cache_read_input_tokens":0,"cache_creation_input_tokens":5000,` + split + `,"output_tokens":9,"speed":"fast"}}`,
			want: tokenUsage{InputTokens: 5004, CacheWriteInputTokens: 5000,
				CacheWrite5mInputTokens: 300, CacheWrite1hInputTokens: 4700, OutputTokens: 9, AnthropicShaped: true, Fast: true},
		},
		{
			name:        "json without a breakdown, at standard speed",
			contentType: "application/json",
			body:        `{"type":"message","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":4,"cache_read_input_tokens":100,"cache_creation_input_tokens":50,"output_tokens":9,"speed":"standard"}}`,
			want:        tokenUsage{InputTokens: 154, CachedInputTokens: 100, CacheWriteInputTokens: 50, OutputTokens: 9, AnthropicShaped: true},
		},
		{
			name:        "openai shape with cache writes is not anthropic",
			contentType: "application/json",
			body:        `{"object":"response","model":"gpt-6.2-sol","output":[],"usage":{"input_tokens":900,"input_tokens_details":{"cached_tokens":100,"cache_write_tokens":800},"output_tokens":5}}`,
			want:        tokenUsage{InputTokens: 900, CachedInputTokens: 100, CacheWriteInputTokens: 800, OutputTokens: 5},
		},
	}
	for _, test := range tests {
		for _, chunk := range []int{0, 1, 13} {
			t.Run(fmt.Sprintf("%s/chunk=%d", test.name, chunk), func(t *testing.T) {
				usage, _, ok := scanTokenUsage(test.contentType, test.body, chunk)
				if !ok || usage != test.want {
					t.Fatalf("usage = %+v ok=%v\nwant    %+v", usage, ok, test.want)
				}
			})
		}
	}
}

// A fast-mode turn is its own model label, and a row carries the write
// split through the log and back.
func TestTokenUsageRowsCarryTheWriteSplitAndTheFastLabel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token-usage.jsonl")
	recorder, _ := newTestTokenUsageRecorder(path)
	fast := tokenUsage{InputTokens: 5004, CacheWriteInputTokens: 5000, CacheWrite5mInputTokens: 300,
		CacheWrite1hInputTokens: 4700, OutputTokens: 9, AnthropicShaped: true, Fast: true}
	standard := fast
	standard.Fast = false
	recorder.Record("claude", "acct-a", "Claude-Opus-5-5", "c", fast, true)
	recorder.Record("claude", "acct-a", "claude-opus-5-5", "c", standard, true)
	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, _ := newTestTokenUsageRecorder(path)
	for _, model := range []string{"claude-opus-5-5:fast", "claude-opus-5-5"} {
		row := singleTokenUsageRow(t, reloaded, func(row TokenUsageRow) bool { return row.Model == model })
		if row.Requests != 1 || row.CacheWriteInputTokens != 5000 || row.CacheWrite5mInputTokens != 300 || row.CacheWrite1hInputTokens != 4700 {
			t.Fatalf("%s row after a reload = %+v", model, row)
		}
	}
}

// rebuildTurn is one turn of a rebuild-cause scenario.
type rebuildTurn struct {
	account, served, requested, agent string
	// after is how long after the previous turn this one finishes.
	after time.Duration
	// took is how long the turn ran; it was sent that long before it
	// finished.
	took  time.Duration
	usage tokenUsage
}

var (
	// warmTurn read the cache it found.
	warmTurn = tokenUsage{InputTokens: 5110, CachedInputTokens: 5000, CacheWriteInputTokens: 100,
		CacheWrite1hInputTokens: 100, OutputTokens: 50, AnthropicShaped: true}
	// rebuildHour wrote most of its prompt again, as 1-hour entries.
	rebuildHour = tokenUsage{InputTokens: 5110, CachedInputTokens: 100, CacheWriteInputTokens: 5000,
		CacheWrite1hInputTokens: 5000, OutputTokens: 50, AnthropicShaped: true}
	// rebuildFive wrote it again as 5-minute entries only.
	rebuildFive = tokenUsage{InputTokens: 5110, CachedInputTokens: 100, CacheWriteInputTokens: 5000,
		CacheWrite5mInputTokens: 5000, OutputTokens: 50, AnthropicShaped: true}
)

func rebuildTotals(t *testing.T, recorder *TokenUsageRecorder) (causes, writes map[string]int64) {
	t.Helper()
	rows, err := recorder.Rows(recorder.clock().Add(-24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	causes, writes = map[string]int64{}, map[string]int64{}
	for _, row := range rows {
		for cause, n := range row.CacheRebuilds {
			causes[cause] += n
		}
		for cause, n := range row.CacheRebuildWriteTokens {
			writes[cause] += n
		}
	}
	return causes, writes
}

// Each cause through recordTurn with a fake clock: the last turn of each
// scenario is the one judged, and the turns before it only build the
// thread's memory.
func TestTokenUsageNamesEachRebuildCause(t *testing.T) {
	const opus, fable, sonnet = "claude-opus-5-5", "claude-fable-5-2", "claude-sonnet-5-5"
	warm := func(after time.Duration) rebuildTurn {
		return rebuildTurn{account: "acct-a", served: opus, requested: opus, after: after, usage: warmTurn}
	}
	tests := []struct {
		name    string
		session string
		turns   []rebuildTurn
		want    string
	}{
		{name: "a turn with no tracked session", session: "",
			turns: []rebuildTurn{{account: "acct-a", served: opus, requested: opus, usage: rebuildHour}}, want: "untracked"},
		{name: "a new session", session: "s",
			turns: []rebuildTurn{{account: "acct-a", served: opus, requested: opus, usage: rebuildHour}}, want: "first"},
		{name: "a subagent's first turn in a known session", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, agent: "agent-1", after: time.Minute, usage: rebuildHour}},
			want:  "first"},
		{name: "another account within the hour", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-b", served: opus, requested: opus, after: 50 * time.Minute, usage: rebuildHour}},
			want:  "switch"},
		{name: "another account after the hour", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-b", served: opus, requested: opus, after: 61 * time.Minute, usage: rebuildHour}},
			want:  "expired"},
		{name: "subrouter serves Opus for the Fable asked for", session: "s",
			turns: []rebuildTurn{
				{account: "acct-a", served: fable, requested: fable, usage: warmTurn},
				{account: "acct-a", served: opus, requested: fable, after: time.Minute, usage: rebuildHour}},
			want: "substitution"},
		{name: "the substitution ends", session: "s",
			turns: []rebuildTurn{
				{account: "acct-a", served: opus, requested: fable, usage: warmTurn},
				{account: "acct-a", served: fable, requested: fable, after: time.Minute, usage: rebuildHour}},
			want: "substitution"},
		{name: "the client asks for another model", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: sonnet, requested: sonnet, after: time.Minute, usage: rebuildHour}},
			want:  "model"},
		{name: "an hour idle", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, after: 61 * time.Minute, usage: rebuildHour}},
			want:  "expired"},
		{name: "five minutes idle with only 5-minute writes", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, after: 6 * time.Minute, usage: rebuildFive}},
			want:  "expired"},
		{name: "five minutes idle with 1-hour writes", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, after: 6 * time.Minute, usage: rebuildHour}},
			want:  "other"},
		// Finished 70 minutes after the last turn, but sent 55 minutes
		// after it: the cache entry's hour runs from the send.
		{name: "a long turn sent within the hour", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, after: 70 * time.Minute, took: 15 * time.Minute, usage: rebuildHour}},
			want:  "other"},
		{name: "a warm thread on the same account and model", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, after: time.Minute, usage: rebuildHour}},
			want:  "other"},
		// First match wins.
		{name: "another account serving a substituted model", session: "s",
			turns: []rebuildTurn{
				{account: "acct-a", served: fable, requested: fable, usage: warmTurn},
				{account: "acct-b", served: opus, requested: fable, after: time.Minute, usage: rebuildHour}},
			want: "switch"},
		{name: "another model after two idle hours", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: sonnet, requested: sonnet, after: 2 * time.Hour, usage: rebuildHour}},
			want:  "model"},
		{name: "a fast-mode turn of a standard thread", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, after: time.Minute,
				usage: func() tokenUsage { u := rebuildHour; u.Fast = true; return u }()}},
			want: "other"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder, clock := newTestTokenUsageRecorder("")
			for i, turn := range test.turns {
				clock.now = clock.now.Add(turn.after)
				key := ""
				if test.session != "" {
					key = tokenUsageSessionKey(accounts.ProviderClaude, "claude", test.session)
				}
				before, _ := rebuildTotals(t, recorder)
				recorder.recordTurn("claude", turn.account, turn.served, "c", turn.usage, true, tokenUsageTurn{
					sessionKey: key, sessionModel: "opus", agentID: turn.agent, requestedModel: turn.requested,
					duration: turn.took, durationOK: true,
				})
				after, writes := rebuildTotals(t, recorder)
				added := map[string]int64{}
				for cause, n := range after {
					if n != before[cause] {
						added[cause] = n - before[cause]
					}
				}
				want := map[string]int64{}
				if i == len(test.turns)-1 {
					want[test.want] = 1
					if writes[test.want] != turn.usage.CacheWriteInputTokens {
						t.Errorf("cache_rebuild_write_tokens[%s] = %d, want the turn's %d", test.want, writes[test.want], turn.usage.CacheWriteInputTokens)
					}
				}
				if !maps.Equal(added, want) {
					t.Fatalf("turn %d added rebuilds %v, want %v", i+1, added, want)
				}
			}
		})
	}
}

// The thread memory is bounded like the session memory: past the cap the
// least recently seen thread is forgotten, and its next rebuild is a first
// turn again.
func TestTokenUsageThreadMemoryForgetsTheLeastRecentlySeen(t *testing.T) {
	recorder, clock := newTestTokenUsageRecorder("")
	turn := func(session int, usage tokenUsage) {
		recorder.recordTurn("claude", "acct-a", "claude-opus-5-5", "c", usage, true, tokenUsageTurn{
			sessionKey: tokenUsageSessionKey(accounts.ProviderClaude, "claude", fmt.Sprintf("s%d", session)), requestedModel: "claude-opus-5-5"})
	}
	for i := range tokenUsageMaxSessions + 10 {
		clock.now = clock.now.Add(time.Millisecond)
		turn(i, warmTurn)
	}
	turn(10, rebuildHour) // the oldest kept thread
	turn(0, rebuildHour)  // forgotten
	if causes, _ := rebuildTotals(t, recorder); !maps.Equal(causes, map[string]int64{"other": 1, "first": 1}) {
		t.Fatalf("rebuilds = %v, want the kept thread's other and the forgotten one's first", causes)
	}
}

// Writing more than reading is a rebuild only in Anthropic's usage shape: a
// Codex turn never counts, and a turn whose usage was not read is not one.
func TestTokenUsageCountsNoRebuildOutsideAnthropicUsage(t *testing.T) {
	recorder, _ := newTestTokenUsageRecorder("")
	turn := tokenUsageTurn{sessionKey: tokenUsageSessionKey(accounts.ProviderCodex, "codex", "s"), requestedModel: "gpt-6.2-sol"}
	codex := tokenUsage{InputTokens: 900, CachedInputTokens: 100, CacheWriteInputTokens: 800, OutputTokens: 5}
	recorder.recordTurn("codex", "acct-a", "gpt-6.2-sol", "c", codex, true, turn)
	recorder.recordTurn("claude", "acct-b", "claude-opus-5-5", "c", rebuildHour, false, turn)
	if causes, _ := rebuildTotals(t, recorder); len(causes) != 0 {
		t.Fatalf("rebuilds = %v, want none", causes)
	}
}

// Through the proxy: the write split lands on the row, a message_delta that
// repeats the final usage counts once, fast mode is its own model, and the
// call site hands the recorder the subagent id and the model the client asked
// for, so a subagent's first turn and a change of model are told apart from a
// warm thread's rebuild.
func TestProxyRecordsClaudeCacheSplitFastModeAndRebuildCauses(t *testing.T) {
	sse := func(model, usage string) string {
		return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"" + model + "\",\"content\":[],\"usage\":" + usage + "}}\n\n" +
			claudeSSEContent +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":" + usage + "}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	}
	const rebuild = `{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5000,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":5000},"output_tokens":20}`
	const fastRebuild = `{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0},"output_tokens":20,"speed":"fast"}`
	const warm = `{"input_tokens":10,"cache_read_input_tokens":5000,"cache_creation_input_tokens":200,"output_tokens":20}`
	replies := map[string]string{
		"main-rebuild":    sse("claude-opus-5-5", rebuild),
		"subagent-fast":   sse("claude-opus-5-5", fastRebuild),
		"main-warm":       sse("claude-opus-5-5", warm),
		"main-new-model":  sse("claude-sonnet-5-5", rebuild),
		"main-warm-again": sse("claude-sonnet-5-5", warm),
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, replies[r.Header.Get("X-Test-Reply")])
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	recorder := NewTokenUsageRecorder("", nil)
	subrouter := httptest.NewServer(Server{
		ClaudeUpstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID: "acct-a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-a",
		}},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "acct-a", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
		}),
		MaxBodyBytes: 1 << 20,
		TokenUsage:   recorder,
	}.Handler())
	defer subrouter.Close()
	var posts int64
	post := func(reply, model, agent string) {
		t.Helper()
		request, _ := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/messages",
			strings.NewReader(`{"model":"`+model+`","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Subrouter-Agent", "claude")
		request.Header.Set("X-Subrouter-Session", "session-117")
		request.Header.Set("X-Test-Reply", reply)
		if agent != "" {
			request.Header.Set("X-Claude-Code-Agent-Id", agent)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", reply, response.StatusCode)
		}
		posts++
		awaitTokenUsageRequests(t, recorder, posts)
	}
	post("main-rebuild", "claude-opus-5-5", "")
	post("subagent-fast", "claude-opus-5-5", "agent-1")
	post("main-warm", "claude-opus-5-5", "")
	post("main-new-model", "claude-sonnet-5-5", "")
	post("main-warm-again", "claude-sonnet-5-5", "")

	opus := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.Model == "claude-opus-5-5" })
	if opus.Requests != 2 || opus.CacheWriteInputTokens != 5200 || opus.CacheWrite1hInputTokens != 5000 || opus.CacheWrite5mInputTokens != 0 ||
		opus.CachedInputTokens != 5100 || opus.InputTokens != 10320 || opus.OutputTokens != 40 {
		t.Fatalf("opus row = %+v", opus)
	}
	if !maps.Equal(opus.CacheRebuilds, map[string]int64{"first": 1}) || !maps.Equal(opus.CacheRebuildWriteTokens, map[string]int64{"first": 5000}) {
		t.Fatalf("opus rebuilds = %v writes %v, want the session's first turn", opus.CacheRebuilds, opus.CacheRebuildWriteTokens)
	}
	fast := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.Model == "claude-opus-5-5:fast" })
	if fast.Requests != 1 || fast.CacheWrite5mInputTokens != 3000 || !maps.Equal(fast.CacheRebuilds, map[string]int64{"first": 1}) {
		t.Fatalf("fast row = %+v, want the subagent's first turn on a :fast label", fast)
	}
	sonnet := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.Model == "claude-sonnet-5-5" })
	if sonnet.Requests != 2 || !maps.Equal(sonnet.CacheRebuilds, map[string]int64{"model": 1}) {
		t.Fatalf("sonnet row = %+v, want one rebuild for the client's change of model", sonnet)
	}
}

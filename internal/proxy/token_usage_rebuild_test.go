package proxy

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/tokencount"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §119: the recorder splits cache writes by lifetime, labels fast
// mode, and counts each cache rebuild under its cause.

// rebuildTurn is one turn of a rebuild-cause scenario.
type rebuildTurn struct {
	account, served, requested, agent string
	// after is how long after the previous turn this one finishes.
	after time.Duration
	// took is how long the turn ran; it was sent that long before it
	// finished.
	took   time.Duration
	usage  tokencount.Usage
	unread bool // nobody could read the usage
}

var (
	// warmTurn read the cache it found.
	warmTurn = tokencount.Usage{InputTokens: 5110, CachedInputTokens: 5000, CacheWriteInputTokens: 100,
		CacheWrite1hInputTokens: 100, OutputTokens: 50, AnthropicShaped: true}
	// rebuildHour wrote most of its prompt again, as 1-hour entries.
	rebuildHour = tokencount.Usage{InputTokens: 5110, CachedInputTokens: 100, CacheWriteInputTokens: 5000,
		CacheWrite1hInputTokens: 5000, OutputTokens: 50, AnthropicShaped: true}
	// rebuildFive wrote it again as 5-minute entries only.
	rebuildFive = tokencount.Usage{InputTokens: 5110, CachedInputTokens: 100, CacheWriteInputTokens: 5000,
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
				usage: func() tokencount.Usage { u := rebuildHour; u.Fast = true; return u }()}},
			want: "other"},
		{name: "a turn whose usage could not be read", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, after: time.Minute, usage: rebuildHour, unread: true}}},
		{name: "a provider that names its cache otherwise", session: "s",
			turns: []rebuildTurn{warm(0), {account: "acct-a", served: opus, requested: opus, after: time.Minute,
				usage: func() tokencount.Usage { u := rebuildHour; u.AnthropicShaped = false; return u }()}}},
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
				recorder.recordTurn("claude", turn.account, turn.served, "c", turn.usage, !turn.unread, tokenUsageTurn{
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
				if i == len(test.turns)-1 && test.want != "" {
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
	recorder := NewTokenUsageRecorder("", nil)
	subrouter := newProxyTestServer(t, Server{
		ClaudeUpstream: mustParseURL(t, upstream.URL), Sessions: newSessionStore(t), MaxBodyBytes: 1 << 20, TokenUsage: recorder,
		Accounts:  []accounts.Account{{ID: "claude-a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-a"}},
		Scheduler: selectacct.NewScheduler([]selectacct.Score{{AccountID: "claude-a@example.com", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1}}),
	}.Handler())
	for i, turn := range []struct{ model, agent, usage string }{
		{"claude-opus-5-5", "", `{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5000,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":5000},"output_tokens":20}`},
		{"claude-opus-5-5", "agent-1", `{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":0},"output_tokens":20,"speed":"fast"}`},
		{"claude-sonnet-5-5", "", `{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5000,"output_tokens":20}`},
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
}

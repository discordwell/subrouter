package proxy

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §119: a rebuild's cause compares the model the client asked for.
// The laptop rewrites a Fable turn to Opus before it forwards it to a box, so
// the forward carries the client's model in X-Subrouter-Client-Model, and the
// box's token recorder reads it there.

// clientModelRebuild is a Claude answer naming model whose usage is a
// rebuild: it wrote more of the cache than it read.
func clientModelRebuild(model string) string {
	return `{"id":"msg","type":"message","role":"assistant","model":"` + model + `","content":[{"type":"text","text":"hi"}],` +
		`"stop_reason":"end_turn","usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5000,"output_tokens":20}}`
}

// clientModelDaemon is a daemon with one Claude account and a token recorder,
// in front of a fake Anthropic that answers each turn as a rebuild on the
// model its body names and keeps the headers it was sent.
type clientModelDaemon struct {
	url      string
	recorder *TokenUsageRecorder
	posts    int64
	mu       sync.Mutex
	sent     []http.Header
}

func newClientModelDaemon(t *testing.T) *clientModelDaemon {
	t.Helper()
	d := &clientModelDaemon{recorder: NewTokenUsageRecorder("", nil)}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		d.mu.Lock()
		d.sent = append(d.sent, r.Header.Clone())
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, clientModelRebuild(body.Model))
	}))
	t.Cleanup(upstream.Close)
	upstreamURL, _ := url.Parse(upstream.URL)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	d.url = newProxyTestServer(t, Server{
		ClaudeUpstream: upstreamURL,
		Accounts: []accounts.Account{{
			ID: "acct-a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-a",
		}},
		Sessions: store,
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "acct-a", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
		}),
		MaxBodyBytes: 1 << 20,
		TokenUsage:   d.recorder,
	}.Handler()).URL
	return d
}

// post sends one turn of a session whose body names model; hop, when set,
// makes it a peer's forward, and headerModel sets X-Subrouter-Client-Model.
func (d *clientModelDaemon) post(t *testing.T, model, hop, headerModel string) {
	t.Helper()
	request, _ := http.NewRequest(http.MethodPost, d.url+"/v1/messages",
		strings.NewReader(`{"model":"`+model+`","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Subrouter-Agent", "claude")
	request.Header.Set("X-Subrouter-Session", "session-117")
	if hop != "" {
		request.Header.Set(remotePoolHopHeader, hop)
	}
	if headerModel != "" {
		request.Header.Set(clientModelHeader, headerModel)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("turn on %s: status %d", model, response.StatusCode)
	}
	d.posts++
	awaitTokenUsageRequests(t, d.recorder, d.posts)
}

// requireNoClientModelSent fails if the header reached Anthropic.
func (d *clientModelDaemon) requireNoClientModelSent(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.sent) == 0 {
		t.Fatal("Anthropic was sent no turn")
	}
	for i, header := range d.sent {
		if values := header.Values(clientModelHeader); len(values) != 0 {
			t.Fatalf("Anthropic turn %d carried %s %q", i+1, clientModelHeader, values)
		}
	}
}

// On the box, the model a peer's forward names in the header is the model
// asked for. A Fable session whose next turn the laptop rewrote to Opus
// rebuilds for subrouter's substitution, not the client's change of model.
// A client's own header is not read, so a client that changes model reads
// model. The header never reaches Anthropic.
func TestTheClientModelAPeerSendsNamesTheRebuild(t *testing.T) {
	for _, tc := range []struct {
		name, hop string
		want      map[string]int64
	}{
		{"a peer's forward", "1", map[string]int64{"substitution": 1}},
		{"a client's own header", "", map[string]int64{"model": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newClientModelDaemon(t)
			d.post(t, "claude-fable-5", tc.hop, "claude-fable-5")
			d.post(t, "claude-opus-5-5", tc.hop, "claude-fable-5")
			opus := singleTokenUsageRow(t, d.recorder, func(row TokenUsageRow) bool { return row.Model == "claude-opus-5-5" })
			if !maps.Equal(opus.CacheRebuilds, tc.want) {
				t.Fatalf("the Opus turn rebuilt for %v, want %v", opus.CacheRebuilds, tc.want)
			}
			d.requireNoClientModelSent(t)
		})
	}
}

// A turn this daemon rewrites to Opus and serves itself records the Fable the
// client asked for: after an Opus turn, it rebuilds for the client's change of
// model. Recording the rewritten Opus would read other.
func TestALocallyRewrittenTurnRecordsTheClientsModel(t *testing.T) {
	laptop := newE2ELaptop(t, map[string]string{"own": subagentUsage(time.Now(), 66, 100)}, nil)
	laptop.upstream.setAnswer(func(_ string, w http.ResponseWriter) bool {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, clientModelRebuild(subagentOpus))
		return true
	})
	recorder := NewTokenUsageRecorder("", nil)
	laptop.server.TokenUsage = recorder
	front := newProxyTestServer(t, laptop.server.Handler())
	subagentE2ETurn(t, front.URL, "local", `{"model":"`+subagentOpus+`","messages":[{"role":"user","content":"hi"}]}`, "", nil)
	awaitTokenUsageRequests(t, recorder, 1)
	subagentE2ETurn(t, front.URL, "local", subagentFableTurn, "", nil)
	awaitTokenUsageRequests(t, recorder, 2)
	if lines := e2eLogLines(laptop.logs, fableRankSubstitution); len(lines) != 1 || lines[0]["stage"] != "pool_selection" {
		t.Fatalf("substitution lines %v; want the Fable turn rewritten at pool selection", lines)
	}
	opus := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.Model == subagentOpus })
	if want := map[string]int64{"first": 1, "model": 1}; opus.Requests != 2 || !maps.Equal(opus.CacheRebuilds, want) {
		t.Fatalf("the Opus row has %d turns rebuilding for %v; want 2 for %v", opus.Requests, opus.CacheRebuilds, want)
	}
}

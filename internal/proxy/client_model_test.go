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

// The laptop serves Fable to no one here: own and both box accounts have
// their Fable meters spent. Its first Fable turn is rewritten to Opus at
// pool selection and its next two on the held account, and each reaches the
// box with Opus in its body and the client's Fable in the header.
func TestAFableTurnTheLaptopRewroteToOpusReachesTheBoxWithTheClientsModel(t *testing.T) {
	r := newFableRankRig(t, map[string][2]float64{"b-spent": {10, 100}, "b-spent-2": {50, 100}})
	for turn := 1; turn <= 3; turn++ {
		if got := subagentE2ETurn(t, r.front, "client-model", subagentFableTurn, "", nil); got.ServedBy != "b-spent" || got.Peer != "box" {
			t.Fatalf("Fable turn %d %+v; want b-spent on box", turn, got)
		}
	}
	turns := r.box.seen()
	if len(turns) != 3 {
		t.Fatalf("box turns %+v; want one per client turn", turns)
	}
	for i, turn := range turns {
		if !strings.Contains(turn.Body, `"model":"`+subagentOpus) || turn.ClientModel != subagentFable {
			t.Fatalf("box turn %d carried %s %q with body %s; want %s in the header and %s in the body",
				i+1, clientModelHeader, turn.ClientModel, turn.Body, subagentFable, subagentOpus)
		}
	}
	if held := awaitLogLines(t, r.laptop.logs, claudeFableAsOpusOnHeldMessage, 2); len(held) != 2 {
		t.Fatalf("%d %q lines, want the second and third turns rewritten on the held account", len(held), claudeFableAsOpusOnHeldMessage)
	}
}

// A client's own X-Subrouter-Client-Model is not passed on: the laptop is the
// first hop, and its forward names the model the client's body names.
func TestTheFirstHopReplacesAClientsOwnClientModel(t *testing.T) {
	r := newFableRankRig(t, fableRankDefaultBox())
	got := subagentE2ETurn(t, r.front, "spoofed", e2eModelTurn, "", http.Header{clientModelHeader: {subagentFable}})
	if got.Peer != "box" {
		t.Fatalf("the Opus turn %+v; want it on the box", got)
	}
	if turn := lastBoxTurn(t, r.box); turn.ClientModel != "claude-opus-4-8" {
		t.Fatalf("the box got %s %q; want the body's claude-opus-4-8, not the client's %s", clientModelHeader, turn.ClientModel, subagentFable)
	}
}

// A forward from a daemon that a peer forwarded the turn to passes on the
// model that peer read; from the first hop it names the body's model.
func TestAForwardPassesOnTheClientModelAPeerSent(t *testing.T) {
	for _, tc := range []struct {
		name, hop, want string
	}{
		{"from a peer", "1", "claude-fable-5"},
		{"from the client", "", "claude-opus-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			_, server := newTestRemotePool(t, func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get(clientModelHeader)
				w.WriteHeader(http.StatusOK)
			})
			body := []byte(`{"model":"claude-opus-5-5","messages":[]}`)
			req := forwardRequest(t, http.MethodPost, "/v1/messages", body)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(clientModelHeader, "claude-fable-5")
			if tc.hop != "" {
				req.Header.Set(remotePoolHopHeader, tc.hop)
			}
			resp, ok := server.remotePoolForward(withClientModel(req, 1<<20), "claude", "s", "/v1/messages", "", session.NewBody(body), true)
			if !ok {
				t.Fatal("forward declined")
			}
			resp.Body.Close()
			if got != tc.want {
				t.Fatalf("the peer got %s %q, want %q", clientModelHeader, got, tc.want)
			}
		})
	}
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

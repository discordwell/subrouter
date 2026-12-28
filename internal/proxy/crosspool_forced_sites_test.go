package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// PATCHES §31, R3 fix 2 (D7/P10): every FORCED re-rank site ranks through the
// one ranking, over local and every peer. Four sites still ranked LOCAL
// accounts only: a dead credential found by the request-time refresh
// (retryAccount), a model the account cannot serve (the usage failover's
// compatibility reroute), the Codex websocket quota failover, and the
// Fable->Opus substitution -- whose forced-switch ranking weighed peers on the
// FABLE pool after the request had moved to Opus. Each test drives the real
// handler of a deciding daemon against a peer that publishes verdicts and
// serves targets, and each was watched failing on the pre-fix branch with the
// turn served by the local replacement.

// verdictPeerAccount is one account of a fake peer: its top-level score and,
// optionally, per-pool scores (keyed by selectacct.ModelKey). Each score's
// verdict is the shared NewSessionVerdict on that score alone.
type verdictPeerAccount struct {
	Score selectacct.Score
	Pools map[string]selectacct.Score
}

type verdictPeerTurn struct {
	Target    string
	Path      string
	Model     string
	WebSocket bool
	// Body and ContentLength are the HTTP turn as it arrived, byte for byte.
	Body          string
	ContentLength int64
}

// verdictPeer publishes verdict rows for its accounts and serves a targeted
// turn -- HTTP or websocket -- on exactly the target, naming it.
type verdictPeer struct {
	mu       sync.Mutex
	provider accounts.Provider
	accounts []verdictPeerAccount
	turns    []verdictPeerTurn
	placed   placedTurns
	srv      *httptest.Server
	// failUsage makes the usage endpoint answer 500 while turns are still
	// served: a peer whose usage-status fails and whose forwards work.
	failUsage atomic.Bool
}

func newVerdictPeer(t *testing.T, provider accounts.Provider, peerAccounts ...verdictPeerAccount) *verdictPeer {
	t.Helper()
	p := &verdictPeer{provider: provider, accounts: peerAccounts}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func verdictPeerNormalized(provider accounts.Provider, id string, score selectacct.Score, now time.Time) map[string]any {
	score.AccountID, score.Provider, score.Fresh = id, provider, true
	verdict := selectacct.NewScheduler([]selectacct.Score{score}).WithBudgets(budgetsOf([]selectacct.Score{score}, now)).NewSessionVerdict(provider, id, now)
	out := map[string]any{
		"headroom": score.Headroom, "short_headroom": score.ShortHeadroom, "fresh": true,
		"new_session": verdict,
	}
	if !score.WeeklyResetAt.IsZero() {
		out["weekly_headroom"] = score.WeeklyHeadroom
		out["seconds_to_weekly_reset"] = score.WeeklyResetAt.Sub(now).Seconds()
	}
	if score.WeeklyUnstarted {
		out["weekly_unstarted"] = true
	}
	return out
}

func (p *verdictPeer) usageBody() []byte {
	now := time.Now()
	var rows []map[string]any
	for _, a := range p.accounts {
		normalized := verdictPeerNormalized(p.provider, a.Score.AccountID, a.Score, now)
		if len(a.Pools) > 0 {
			pools := map[string]any{}
			for key, pool := range a.Pools {
				pools[key] = verdictPeerNormalized(p.provider, a.Score.AccountID, pool, now)
			}
			normalized["pools"] = pools
		}
		rows = append(rows, map[string]any{
			"id": a.Score.AccountID, "provider": string(p.provider), "auth_mode": "oauth",
			"auth_checked": true, "auth_valid": true, "normalized": normalized,
			"windows": windowsOf(a.Score, now), "usage_fetched_at": now,
		})
	}
	body, _ := json.Marshal(rows)
	return body
}

func (p *verdictPeer) serve(w http.ResponseWriter, r *http.Request) {
	if answeredOffers(w, r, p.usageBody) {
		return
	}
	if answeredHealth(w, r) {
		return
	}
	if r.URL.Path == remotePoolUsagePath {
		if p.failUsage.Load() {
			http.Error(w, "usage sweep failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(p.usageBody())
		return
	}
	if p.placed.asked(w, r, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(subrouterAccountHeader, r.Header.Get(remotePoolTargetAccountHeader))
	}) {
		return
	}
	target := p.placed.of(r)
	if websocket.IsWebSocketUpgrade(r) {
		p.mu.Lock()
		p.turns = append(p.turns, verdictPeerTurn{Target: target, Path: r.URL.Path, WebSocket: true})
		p.mu.Unlock()
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, http.Header{subrouterAccountHeader: []string{target}})
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","served_by":"`+target+`"}`))
		_, _, _ = conn.ReadMessage()
		return
	}
	body, _ := io.ReadAll(r.Body)
	var payload struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &payload)
	p.mu.Lock()
	p.turns = append(p.turns, verdictPeerTurn{Target: target, Path: r.URL.Path, Model: payload.Model, Body: string(body), ContentLength: r.ContentLength})
	p.mu.Unlock()
	w.Header().Set(subrouterAccountHeader, target)
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"msg_peer","served_by":"`+target+`"}`)
}

func (p *verdictPeer) seen() []verdictPeerTurn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]verdictPeerTurn(nil), p.turns...)
}

func (p *verdictPeer) pool() *RemotePool {
	return NewRemotePool(p.srv.URL, "", "")
}

func servedByOf(body []byte) string {
	var payload struct {
		ServedBy string `json:"served_by"`
	}
	_ = json.Unmarshal(body, &payload)
	return payload.ServedBy
}

// --- a dead credential --------------------------------------------------------

// The request-time refresh finds the session's account dead (invalid_grant).
// retryAccount names the best LOCAL replacement, b; a peer account outranks b
// (though not a, which is why the session was local), so the forced switch
// lands there, targeted.
func TestADeadCredentialIsRankedAcrossEveryPool(t *testing.T) {
	peer := newVerdictPeer(t, accounts.ProviderClaude,
		verdictPeerAccount{Score: crossPoolClaudeScore("p", 0.9, 70*time.Hour)})
	laptop := newCrossPoolLaptop(t, []selectacct.Score{
		crossPoolClaudeScore("a", 0.9, 120*time.Hour),
		crossPoolClaudeScore("b", 0.3, 160*time.Hour),
	}, peer.pool())
	if status, served := laptop.turn(t, "s1"); status != http.StatusOK || served != "a" {
		t.Fatalf("calibration: turn 1 status %d served by %q; want a (its own account counts double, so it goes before p)", status, served)
	}
	laptop.server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
		if account.ID == "a" {
			return account, errors.New("Claude OAuth refresh failed: 400 Bad Request: {\"error\":\"invalid_grant\"}")
		}
		return account, nil
	}
	status, served := laptop.turn(t, "s1")
	if status != http.StatusOK || served != "p" {
		t.Fatalf("turn 2 status %d served by %q; a's dead credential is a forced switch and p outranks the local replacement b", status, served)
	}
	turns := peer.seen()
	if len(turns) != 1 || turns[0].Target != "p" {
		t.Fatalf("peer turns %+v; want one, targeted at p", turns)
	}
	var forced bool
	for _, line := range laptop.logLines("remote pool decision") {
		if line["session_state"] == "forced" && line["target_account"] == "p" {
			forced = true
		}
	}
	if !forced {
		t.Fatalf("no forced decision line targeting p: %v", laptop.logLines("remote pool decision"))
	}
}

// --- a model the account cannot serve ----------------------------------------

func codexVerdictScore(id string, weekly float64, roll time.Duration) selectacct.Score {
	return selectacct.Score{
		AccountID: id, Provider: accounts.ProviderCodex, Fresh: true,
		Headroom: weekly, ShortHeadroom: weekly,
		WeeklyHeadroom: weekly, WeeklyRemaining: weekly, WeeklyResetAt: time.Now().Add(roll),
	}
}

// codexCrossPoolLaptop is a Codex deciding daemon: c1 (best) and c2 (thin)
// in front of a fake upstream that answer may override per account.
func codexCrossPoolLaptop(t *testing.T, peer *RemotePool, answer func(account string, w http.ResponseWriter, r *http.Request) bool) (Server, *session.Store, *syncBuffer) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		if answer != nil && answer(account, w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp","served_by":"`+account+`"}`)
	}))
	t.Cleanup(upstream.Close)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	active := NewActiveSessions()
	active.startedAt = time.Now().Add(-3 * time.Hour)
	logs := &syncBuffer{}
	scores := []selectacct.Score{codexVerdictScore("c1", 0.9, 30*time.Hour), codexVerdictScore("c2", 0.2, 120*time.Hour)}
	server := Server{
		Upstream:      mustURL(t, upstream.URL),
		CodexUpstream: mustURL(t, upstream.URL),
		Accounts: []accounts.Account{
			{ID: "c1", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-c1"},
			{ID: "c2", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-c2"},
		},
		Sessions:       store,
		ActiveSessions: active,
		SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			return account, nil
		},
		RemotePool:   peer,
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.NewJSONHandler(logs, nil)),
	}
	readAs(t, &server, scores)
	return server, store, logs
}

func postCodexResponses(t *testing.T, handler http.Handler, sessionID string) (int, string) {
	t.Helper()
	front := newProxyTestServer(t, handler)
	defer front.Close()
	req, err := http.NewRequest(http.MethodPost, front.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-5.6-sol","input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Session", sessionID)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, servedByOf(body)
}

// c1 answers "this model is not supported with a ChatGPT account": a forced
// switch for the model. The compatibility reroute names c2 locally; the peer's
// account outranks c2 (though not c1), so the turn is served there, targeted.
func TestAModelTheAccountCannotServeIsRankedAcrossEveryPool(t *testing.T) {
	peer := newVerdictPeer(t, accounts.ProviderCodex,
		verdictPeerAccount{Score: codexVerdictScore("px", 0.9, 50*time.Hour)})
	unsupported := false
	var mu sync.Mutex
	server, _, _ := codexCrossPoolLaptop(t, peer.pool(), func(account string, w http.ResponseWriter, _ *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if account != "c1" || !unsupported {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`)
		return true
	})
	if status, served := postCodexResponses(t, server.Handler(), "s1"); status != http.StatusOK || served != "c1" {
		t.Fatalf("calibration: turn 1 status %d served by %q; want c1", status, served)
	}
	mu.Lock()
	unsupported = true
	mu.Unlock()
	status, served := postCodexResponses(t, server.Handler(), "s1")
	if status != http.StatusOK || served != "px" {
		t.Fatalf("turn 2 status %d served by %q; a model c1 cannot serve is a forced switch and px outranks c2", status, served)
	}
	if turns := peer.seen(); len(turns) != 1 || turns[0].Target != "px" {
		t.Fatalf("peer turns %+v; want one, targeted at px", turns)
	}
}

// --- the Codex websocket quota failover --------------------------------------

// Mid-socket, a usage_limit_reached on c1 closes the connection (1013) after
// committing c2; the reconnect is the forced switch, ranked across every pool,
// so it dials the peer's account (which outranks c2) instead of riding c2's
// fresh pin as a warm session.
func TestACodexWebSocketQuotaFailoverReconnectIsRankedAcrossEveryPool(t *testing.T) {
	peer := newVerdictPeer(t, accounts.ProviderCodex,
		verdictPeerAccount{Score: codexVerdictScore("px", 0.9, 50*time.Hour)})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var mu sync.Mutex
	var dials []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		mu.Lock()
		dials = append(dials, account)
		mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if account == "c1" {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.failed","response":{"error":{"code":"usage_limit_reached"}}}`))
		} else {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","served_by":"`+account+`"}`))
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer upstream.Close()
	server, store, wsLogs := codexCrossPoolLaptop(t, peer.pool(), nil)
	server.CodexUpstream, server.Upstream = mustURL(t, upstream.URL), mustURL(t, upstream.URL)
	front := newProxyTestServer(t, server.Handler())
	defer front.Close()
	wsURL := "ws" + strings.TrimPrefix(front.URL, "http") + "/backend-api/codex/responses"
	header := http.Header{"Session-Id": []string{"ws-forced"}}

	conn, response, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		status, detail := 0, ""
		if response != nil {
			status = response.StatusCode
			raw, _ := io.ReadAll(response.Body)
			detail = string(raw)
		}
		t.Fatalf("dial: %v (status %d: %s) peer %+v logs:\n%s", err, status, detail, peer.seen(), wsLogs.String())
	}
	response.Body.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, body, err := conn.ReadMessage(); err == nil {
		t.Fatalf("client received %q; want the quota event absorbed behind a reconnect close", body)
	}
	_ = conn.Close()
	mu.Lock()
	first := append([]string(nil), dials...)
	mu.Unlock()
	if len(first) != 1 || first[0] != "c1" {
		t.Fatalf("calibration: first dial went to %v; want c1", first)
	}
	if pinned, _ := store.Get("codex", "ws-forced"); pinned.AccountID != "c2" {
		t.Fatalf("calibration: pin after the quota failover = %q; want the local alternate c2", pinned.AccountID)
	}

	retry, retryResponse, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	retryResponse.Body.Close()
	defer retry.Close()
	if err := retry.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatal(err)
	}
	_ = retry.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, body, err := retry.ReadMessage()
	if err != nil {
		t.Fatalf("read after reconnect: %v", err)
	}
	if served := servedByOf(body); served != "px" {
		t.Fatalf("reconnect served by %q (%s); a spent window is a forced switch, and px outranks c2", served, body)
	}
	if turns := peer.seen(); len(turns) != 1 || !turns[0].WebSocket || turns[0].Target != "px" {
		t.Fatalf("peer turns %+v; want the reconnect, a websocket targeted at px", turns)
	}
}

// --- Fable -> Opus ------------------------------------------------------------

// opusCrossPoolLaptop is a Claude deciding daemon with one and two, whose
// Fable pool is at fableHeadroom and Opus pool at 0.3 with no weekly reading;
// its upstream rejects every Fable turn by the Fable window alone when
// rejectFable, and serves the rest naming the account.
func opusCrossPoolLaptop(t *testing.T, peer *RemotePool, fableHeadroom float64, rejectFable bool) (Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	served := &[]string{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &payload)
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		mu.Lock()
		*served = append(*served, account+":"+payload.Model)
		mu.Unlock()
		if rejectFable && strings.Contains(payload.Model, "fable") {
			fablePoolRejected(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg","served_by":"`+account+`"}`)
	}))
	t.Cleanup(upstream.Close)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	active := NewActiveSessions()
	active.startedAt = time.Now().Add(-3 * time.Hour)
	return Server{
		ClaudeUpstream: mustURL(t, upstream.URL),
		Accounts: []accounts.Account{
			{ID: "one", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"},
			{ID: "two", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-two"},
		},
		Sessions:       store,
		ActiveSessions: active,
		SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(opusPoolScores(fableHeadroom, 0.3, "one", "two"))),
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			return account, nil
		},
		RemotePool:   peer,
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, served
}

// opusPeer is a peer whose account p has a spent FABLE pool and a healthy
// Opus pool: a Fable ranking must not offer it, an Opus ranking must.
func opusPeer(t *testing.T) *verdictPeer {
	t.Helper()
	healthy := crossPoolClaudeScore("p", 0.9, 50*time.Hour)
	spent := healthy
	spent.Headroom, spent.ShortHeadroom, spent.WeeklyHeadroom, spent.WeeklyRemaining = 0, 0, 0, 0
	peer := newVerdictPeer(t, accounts.ProviderClaude, verdictPeerAccount{
		Score: healthy,
		Pools: map[string]selectacct.Score{
			selectacct.ModelKey(agentclaude.FableFeature): spent,
			selectacct.ModelKey(agentclaude.OpusFeature):  healthy,
		},
	})
	for key, eligible := range map[string]bool{selectacct.ModelKey(agentclaude.FableFeature): false, selectacct.ModelKey(agentclaude.OpusFeature): true} {
		var rows []publishedRow
		if err := json.Unmarshal(peer.usageBody(), &rows); err != nil {
			t.Fatal(err)
		}
		if v := rows[0].Normalized.Pools[key].NewSession; v == nil || v.Eligible != eligible {
			t.Fatalf("calibration: p's %s verdict %+v, want eligible=%v", key, v, eligible)
		}
	}
	return peer
}

func postFableTurnBody(t *testing.T, handler http.Handler, sessionID string) (int, []byte) {
	t.Helper()
	front := newProxyTestServer(t, handler)
	defer front.Close()
	req, err := http.NewRequest(http.MethodPost, front.URL+"/v1/messages", bytes.NewReader([]byte(`{"model":"claude-fable-5","max_tokens":8,"messages":[]}`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", sessionID)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, body
}

// PATCHES §50. No account here, and the peer has no Fable left either: the
// handler rewrites the turn to Opus, finds nobody for that, and hands it to the
// peer. The peer must get the request the client sent, byte for byte: it used
// to get the Opus rewrite, so the first turn of a session ran on Opus and the
// later ones on Fable, a model flip and a cold cache one turn in.
func TestAFailedOpusSubstitutionForwardsTheClientRequestToThePeer(t *testing.T) {
	peer := opusPeer(t)
	server, _ := opusCrossPoolLaptop(t, peer.pool(), 0, false)
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server.Accounts = nil
	if status, body := postFableTurnBody(t, server.Handler(), "s1"); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	const sent = `{"model":"claude-fable-5","max_tokens":8,"messages":[]}`
	if turns := peer.seen(); len(turns) != 1 || turns[0].Body != sent || turns[0].ContentLength != int64(len(sent)) {
		t.Fatalf("peer turns %+v; want the client's request %q", turns, sent)
	}
}

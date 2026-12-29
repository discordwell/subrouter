package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// verdictPeerAccount is one account of a fake peer: its top-level score and,
// optionally, per-pool scores (keyed by selectacct.ModelKey). Each score's
// verdict is the shared NewSessionVerdict on that score alone.
type verdictPeerAccount struct {
	Score selectacct.Score
	Pools map[string]selectacct.Score
}

type verdictPeerTurn struct {
	Target        string
	Body          string // as it arrived, to the byte
	ContentLength int64
}

// verdictPeer publishes verdict rows for its accounts and serves a targeted
// turn on exactly the target, naming it.
type verdictPeer struct {
	mu       sync.Mutex
	provider accounts.Provider
	accounts []verdictPeerAccount
	turns    []verdictPeerTurn
	placed   placedTurns
	srv      *httptest.Server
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
		_, _ = w.Write(p.usageBody())
		return
	}
	if p.placed.asked(w, r, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(subrouterAccountHeader, r.Header.Get(remotePoolTargetAccountHeader))
	}) {
		return
	}
	target := p.placed.of(r)
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	p.turns = append(p.turns, verdictPeerTurn{Target: target, Body: string(body), ContentLength: r.ContentLength})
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
	return boxOf(config.Box{Address: p.srv.URL})
}

func servedByOf(body []byte) string {
	var payload struct {
		ServedBy string `json:"served_by"`
	}
	_ = json.Unmarshal(body, &payload)
	return payload.ServedBy
}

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
	store, logs, active := newSessionStore(t), &syncBuffer{}, NewActiveSessions()
	active.startedAt = time.Now().Add(-3 * time.Hour)
	scores := []selectacct.Score{codexVerdictScore("c1", 0.9, 30*time.Hour), codexVerdictScore("c2", 0.2, 120*time.Hour)}
	server := Server{
		Upstream:         mustURL(t, upstream.URL),
		CodexUpstream:    mustURL(t, upstream.URL),
		Sessions:         store,
		ActiveSessions:   active,
		SchedulerRef:     selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil },
		PeerSet:          boxes(peer),
		MaxBodyBytes:     1 << 20,
		Logger:           slog.New(slog.NewJSONHandler(logs, nil)),
	}
	for _, id := range []string{"c1", "c2"} {
		server.Accounts = append(server.Accounts, accounts.Account{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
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

// A chat has to leave its account when the login is dead, the model is not in the plan, or the limit is reached, and each is
// found out at another place of the program. It goes to the best account of all machines, which here is one of the box, and not
// to the worse one beside it (PATCHES §31).
func TestAChatThatHasToLeaveGoesToTheBestOfAllMachines(t *testing.T) {
	for why, refuses := range map[string]func(http.ResponseWriter){
		"its login is dead":        nil,
		"its plan lacks the model": codexSays["no model"],
		"its limit is reached":     codexSays["limit"],
	} {
		t.Run(why, func(t *testing.T) {
			var leaves atomic.Bool
			peer := newVerdictPeer(t, accounts.ProviderCodex, verdictPeerAccount{Score: codexVerdictScore("px", 0.9, 50*time.Hour)})
			server, _, _ := codexCrossPoolLaptop(t, peer.pool(), func(account string, w http.ResponseWriter, _ *http.Request) bool {
				if account != "c1" || !leaves.Load() {
					return false
				}
				refuses(w)
				return true
			})
			server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
				if account.ID == "c1" && leaves.Load() && refuses == nil {
					return account, &accounts.CodexStoredRefreshFailureError{Failure: accounts.CodexRefreshFailure{StatusCode: 401, ProviderCode: "refresh_token_reused"}}
				}
				return account, nil
			}
			handler := server.Handler()
			for _, want := range []string{"c1", "px"} {
				if status, served := postCodexResponses(t, handler, "s1"); status != http.StatusOK || served != want {
					t.Fatalf("%d from %q, want %s", status, served, want)
				}
				leaves.Store(true)
			}
			if turns := peer.seen(); len(turns) != 1 || turns[0].Target != "px" {
				t.Errorf("the box saw %+v, want one turn for px", turns)
			}
		})
	}
}

// fablePoolRejected is Anthropic's refusal of an account whose week of Fable alone is spent.
func fablePoolRejected(w http.ResponseWriter) {
	w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
	w.Header().Set("anthropic-ratelimit-unified-7d_oi-status", "rejected")
	w.Header().Set("anthropic-ratelimit-unified-5h-status", "allowed")
	w.Header().Set("anthropic-ratelimit-unified-7d-status", "allowed")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"weekly fable limit"}}`)
}

// opusCrossPoolLaptop is a daemon with the Claude accounts one and two, of whose Fable that much is left, and of their Opus
// 0.3. Its provider names the account that it served.
func opusCrossPoolLaptop(t *testing.T, peer *RemotePool, fableHeadroom float64, _ bool) (Server, *[]string) {
	t.Helper()
	server, _, _ := opusPoolServer(t, 1, 1)
	server.ActiveSessions = NewActiveSessions()
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	for i, id := range []string{"one", "two"} {
		server.Accounts[i].ID = id
	}
	server.SchedulerRef.Set(selectacct.NewScheduler(opusPoolScores(fableHeadroom, 0.3, "one", "two")))
	server.PeerSet = boxes(peer)
	var mu sync.Mutex
	served := &[]string{}
	server.Transport = bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		var payload struct{ Model string }
		_ = json.Unmarshal(body, &payload)
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		mu.Lock()
		*served = append(*served, account+":"+payload.Model)
		mu.Unlock()
		return paidAnswer(200, "application/json", []byte(`{"id":"msg","served_by":"`+account+`"}`)), nil
	})
	return server, served
}

// No account is here, and the box has no Fable left either. The daemon makes an Opus turn of it, finds nobody for that, and
// gives it to the box, which must get the bytes that the client sent. It got the Opus one, so a chat began as Opus and went on
// as Fable, with a cold cache (PATCHES §50).
func TestAFailedOpusSubstitutionForwardsTheClientRequestToThePeer(t *testing.T) {
	healthy := crossPoolClaudeScore("p", 0.9, 50*time.Hour)
	spent := healthy
	spent.Headroom, spent.ShortHeadroom, spent.WeeklyHeadroom, spent.WeeklyRemaining = 0, 0, 0, 0
	peer := newVerdictPeer(t, accounts.ProviderClaude, verdictPeerAccount{Score: healthy,
		Pools: map[string]selectacct.Score{selectacct.ModelKey(models.Fable): spent, selectacct.ModelKey(models.Opus): healthy}})
	server, _ := opusCrossPoolLaptop(t, peer.pool(), 0, false)
	server.SchedulerRef, server.Accounts = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), nil
	client := httptest.NewRecorder()
	server.Handler().ServeHTTP(client, opusHandlerRequest(t, "s1", turnOfFable))
	if turns := peer.seen(); client.Code != http.StatusOK || len(turns) != 1 || turns[0].Body != turnOfFable || turns[0].ContentLength != int64(len(turnOfFable)) {
		t.Fatalf("%d, and the box saw %+v; want the client's request %q", client.Code, turns, turnOfFable)
	}
}

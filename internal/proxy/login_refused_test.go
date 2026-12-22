package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// The provider refuses the login of the only account left. A client that reads
// the 401 takes its own login for the one refused and gives the turn up. At
// every address it gets a 503, which it tries again, and at once: a hold would
// only ask the same account again.
func TestTheLastAccountsRefusedLoginIsA503AtEveryAddress(t *testing.T) {
	for name, upstream := range map[string]http.HandlerFunc{
		"401":         answerError(http.StatusUnauthorized, "authentication_error", "OAuth access token has been revoked."),
		"revoked 403": gzipped(http.StatusForbidden, "permission_error", "OAuth token has been revoked. Please obtain a new token."),
	} {
		for _, turn := range []struct{ method, path string }{
			{http.MethodPost, "/v1/messages?beta=true"},
			{http.MethodGet, "/api/oauth/profile"},
		} {
			for _, address := range []string{"tcp", "socket", "public"} {
				t.Run(name+" on "+turn.path+" at "+address, func(t *testing.T) {
					rig := newSocketGuardRig(t, socketGuardOptions{upstream: upstream, hold: holdTestPolicy(2 * time.Second)})
					public := httptest.NewServer(rig.server.PublicHandler())
					defer public.Close()
					url := map[string]string{"tcp": rig.tcp.URL, "socket": rig.socket.URL, "public": public.URL}[address]
					reply := claudeCode(t, url, turn.method, turn.path, socketGuardProxyToken, "sess")
					if reply.status != http.StatusServiceUnavailable || reply.header.Get(subrouterReasonHeader) != loginRefusedReason {
						t.Errorf("%d %q, want a 503 for a refused login", reply.status, reply.body)
					}
					if body := strings.ToLower(string(reply.body)); !strings.Contains(body, socketGuardAccount) || strings.Contains(body, "revoked") {
						t.Errorf("the body should name the account and not repeat the provider: %q", reply.body)
					}
					for _, header := range []string{"X-Should-Retry", "WWW-Authenticate", "Content-Encoding"} {
						if got := reply.header.Get(header); got != "" {
							t.Errorf("the provider's %s: %q", header, got)
						}
					}
					if got := rig.upstreamHits.Load(); got != 1 {
						t.Errorf("the provider was asked %d times, want once", got)
					}
				})
			}
		}
	}
}

// Codex opens its turns as sockets. A login refused there is a 503 as well,
// and the next try goes to another account.
func TestARefusedLoginOnACodexSocketIsA503AndTheNextTryMoves(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-good" {
			http.Error(w, "token_invalidated", http.StatusUnauthorized)
			return
		}
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			conn.Close()
		}
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	daemon := httptest.NewServer(Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "refused@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-refused"},
			{ID: "good@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-good"},
		},
		Sessions: store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "refused@example.com", Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1},
			{AccountID: "good@example.com", Provider: accounts.ProviderCodex, Headroom: 0.5, ShortHeadroom: 0.5},
		})),
		MaxBodyBytes: 1 << 20,
	}.Handler())
	defer daemon.Close()

	open := func() int {
		header := http.Header{"X-Subrouter-Agent": {"codex"}, "X-Subrouter-Session": {"sess"}}
		conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(daemon.URL, "http")+"/v1/responses", header)
		if err == nil {
			conn.Close()
		} else if response == nil {
			t.Fatal(err)
		}
		return response.StatusCode
	}
	if got := open(); got != http.StatusServiceUnavailable {
		t.Errorf("the socket whose login is refused: %d, want 503", got)
	}
	if got := open(); got != http.StatusSwitchingProtocols {
		t.Errorf("the next try: %d, want a socket on the other account", got)
	}
}

// A dead login sends its turn on to the next account that takes the turn's
// model. Anthropic serves Haiku on a week that is spent for the big models, and
// that account was passed over.
func TestADeadLoginSendsAHaikuTurnToTheSpentWeek(t *testing.T) {
	rig := newSocketGuardRig(t, socketGuardOptions{})
	server := rig.server
	week := time.Now().Add(72 * time.Hour)
	read := func(id string, used float64) selectacct.Score {
		score := scoreFromUsageWindows(accounts.ProviderClaude, id, []accounts.UsageWindow{fiveHour(10, time.Now().Add(time.Hour)), sevenDay(used, week)})
		score.Provider, score.Fresh = accounts.ProviderClaude, true
		return score
	}
	server.Accounts = []accounts.Account{
		{ID: "dead", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-dead"},
		{ID: "spent", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-spent"},
	}
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{read("dead", 35), read("spent", 100)}))
	server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
		if account.ID == "dead" {
			return account, errors.New(`Claude OAuth refresh failed: 400 Bad Request: {"error":"invalid_grant"}`)
		}
		return account, nil
	}
	daemon := httptest.NewServer(server.Handler())
	defer daemon.Close()
	response, err := http.Post(daemon.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"claude-haiku-5","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if body, _ := io.ReadAll(response.Body); response.StatusCode != http.StatusOK || response.Header.Get(subrouterAccountHeader) != "spent" {
		t.Fatalf("%d on %q: %s", response.StatusCode, response.Header.Get(subrouterAccountHeader), body)
	}
}

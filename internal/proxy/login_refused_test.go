package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/fsutil"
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
					rig := newSocketGuardRig(t, socketGuardOptions{upstream: upstream, hold: waitsFor(2 * time.Second)})
					rig.server.LocalProxyToken = socketGuardProxyToken // nobody is served there without one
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

// Codex opens its turns as sockets. When OpenAI refuses one for its account, the
// next account that can serve opens it, as over HTTP. The client got the refusal
// itself, and so did its next tries, since nothing marked the account.
func TestARefusedCodexSocketIsOpenedOnTheNextAccount(t *testing.T) {
	refusal := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, tc := range map[string]struct {
		refuse  http.HandlerFunc
		all     bool   // every account is refused
		pinned  bool   // the client names the account
		status  int    // what the client gets
		session string // where its chat then lives
	}{
		"a login that has ended":           {refuse: refusal(401, `{"error":{"code":"token_invalidated"}}`), status: 101, session: "b"},
		"a spent limit":                    {refuse: refusal(429, `{"error":{"type":"usage_limit_reached","resets_in_seconds":7200}}`), status: 101, session: "b"},
		"too many at once":                 {refuse: refusal(429, `{"error":{"type":"rate_limit_exceeded"}}`), status: 101, session: "a"},
		"a login that has ended, pinned":   {refuse: refusal(401, `{}`), pinned: true, status: 503, session: "a"},
		"no account has a login that ends": {refuse: refusal(401, `{}`), all: true, status: 503, session: "a"},
		"no account has a limit left":      {refuse: refusal(429, `{"error":{"type":"usage_limit_reached","resets_in_seconds":7200}}`), all: true, status: 503, session: "a"},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int32
			upgrader := websocket.Upgrader{}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				if tc.all || r.Header.Get("Authorization") == "Bearer tok-a" {
					tc.refuse(w, r)
				} else if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
					conn.Close()
				}
			}))
			defer upstream.Close()
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Put("codex", "sess", "a", ""); err != nil {
				t.Fatal(err)
			}
			if err := store.NoteAnswered("codex", "sess", time.Now()); err != nil { // it has its cache there
				t.Fatal(err)
			}
			var pool []accounts.Account
			var scores []selectacct.Score
			for _, id := range []string{"a", "b"} {
				pool = append(pool, accounts.Account{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
				scores = append(scores, selectacct.Score{AccountID: id, Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1})
			}
			server := Server{Upstream: mustURL(t, upstream.URL), Accounts: pool, Sessions: store, MaxBodyBytes: 1 << 20,
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))}
			daemon := httptest.NewServer(server.Handler())
			defer daemon.Close()
			header := http.Header{"X-Subrouter-Agent": {"codex"}, "X-Subrouter-Session": {"sess"}}
			if tc.pinned {
				header.Set("X-Subrouter-Account-ID", "a")
			}
			conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(daemon.URL, "http")+"/v1/responses", header)
			if err == nil {
				_, _, _ = conn.ReadMessage()
				conn.Close()
			} else if response == nil {
				t.Fatal(err)
			}
			if response.StatusCode != tc.status {
				body, _ := io.ReadAll(response.Body)
				t.Errorf("the client got %d %q, want %d", response.StatusCode, body, tc.status)
			}
			if lives, _ := store.Get("codex", "sess"); lives.AccountID != tc.session {
				t.Errorf("the chat lives on %q, want %q", lives.AccountID, tc.session)
			}
			want := int32(2)
			if tc.pinned {
				want = 1
			}
			if got := asked.Load(); got != want {
				t.Errorf("OpenAI was asked %d times, want %d", got, want)
			}
		})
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

// A login that has ended comes back with a new sign-in and at no time of its
// own. Every turn is told so, and not only the one whose answer showed it: the
// next ones were told that an account frees up in an hour.
func TestEveryTurnIsToldWhichLoginsHaveEnded(t *testing.T) {
	provider401 := func(accounts.Account) error { return nil }
	for name, tc := range map[string]struct {
		provider accounts.Provider
		renew    func(accounts.Account) error
		spent    bool   // a third account waits for its window
		hop      string // a peer daemon sent the turn
		wait     string // Retry-After
	}{
		"claude":                                {provider: accounts.ProviderClaude, renew: provider401},
		"claude, beside a spent one":            {provider: accounts.ProviderClaude, renew: provider401, spent: true, wait: "60"},
		"claude, beside a spent one, to a peer": {provider: accounts.ProviderClaude, renew: provider401, spent: true, hop: "1", wait: "2820"},
		"claude, at the renewal": {provider: accounts.ProviderClaude, renew: func(accounts.Account) error {
			return errors.New(`Claude OAuth refresh failed: 400 Bad Request: {"error":"invalid_grant"}`)
		}},
		"codex": {provider: accounts.ProviderCodex, renew: provider401},
		"codex, at the renewal": {provider: accounts.ProviderCodex, renew: func(accounts.Account) error {
			return &accounts.CodexAuthRefreshError{StatusCode: http.StatusUnauthorized}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			reset := time.Now().Add(47 * time.Minute)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","code":"token_invalidated","message":"no"}}`)
			}))
			defer upstream.Close()
			var pool []accounts.Account
			var scores []selectacct.Score
			add := func(id string, used float64) {
				pool = append(pool, accounts.Account{ID: id, Provider: tc.provider, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
				scores = append(scores, scoreFromUsageWindows(tc.provider, id, []accounts.UsageWindow{fiveHour(used, reset), sevenDay(40, reset.Add(72*time.Hour))}))
			}
			add("one", 10)
			add("two", 10)
			if tc.spent {
				add("spent", 100)
			}
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			daemon := httptest.NewServer(Server{Upstream: mustURL(t, upstream.URL), ClaudeUpstream: mustURL(t, upstream.URL), Sessions: store, MaxBodyBytes: 1 << 20,
				AccountRef:   NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, pool, nil),
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)), ClientRetryAfterMax: time.Minute,
				RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
					if account.ID == "spent" {
						return account, nil
					}
					return account, tc.renew(account)
				},
			}.Handler())
			defer daemon.Close()
			path, command := "/v1/messages", "sr claude addr one"
			if tc.provider == accounts.ProviderCodex {
				path, command = "/v1/responses", "sr add codex"
			}
			for turn := 1; turn <= 3; turn++ {
				request, _ := http.NewRequest(http.MethodPost, daemon.URL+path, strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
				request.Header.Set("X-Subrouter-Agent", string(tc.provider))
				request.Header.Set("X-Subrouter-Session", "sess")
				if tc.hop != "" {
					request.Header.Set(remotePoolHopHeader, tc.hop)
				}
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				read, _ := io.ReadAll(response.Body)
				response.Body.Close()
				body, reason, wait := string(read), response.Header.Get(subrouterReasonHeader), response.Header.Get("Retry-After")
				wantReason := loginRefusedReason
				if tc.spent {
					wantReason = "pool_exhausted"
				}
				if response.StatusCode != http.StatusServiceUnavailable || reason != wantReason {
					t.Errorf("turn %d got %d for %q, want a 503 for %q", turn, response.StatusCode, reason, wantReason)
				}
				for _, says := range []string{`"one"`, `"two"`, command} {
					if !strings.Contains(body, says) {
						t.Errorf("turn %d is not told %s: %s", turn, says, body)
					}
				}
				if names := strings.Contains(body, "frees up in 47m (retry after "); names != tc.spent || !tc.spent && retryAfterToken.MatchString(body) {
					t.Errorf("turn %d is told another time than its accounts have: %s", turn, body)
				}
				if near := wait == "2819" && tc.wait == "2820"; wait != tc.wait && !near {
					t.Errorf("turn %d is told to wait %q, want %q", turn, wait, tc.wait)
				}
			}
		})
	}
}

// A membership token spends the pool and may not learn whose accounts are in it.
func TestAMemberIsNotToldWhoseLoginHasEnded(t *testing.T) {
	member := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	member = member.WithContext(context.WithValue(member.Context(), requestCallerKey{}, requestCaller{role: accesstoken.RoleMembership}))
	for _, wait := range []int64{0, 2820} {
		refusal := &poolExhaustedError{provider: accounts.ProviderClaude, refused: []refusedLogin{{accountID: "one"}, {accountID: "two", cause: errors.New("account_on_hold")}}, retryAfterSeconds: wait}
		if told := refusal.tell(member, refusal); !strings.Contains(told, "refused an account's login") || strings.Contains(told, "one") || strings.Contains(told, "two") {
			t.Errorf("a member is told %q", told)
		}
	}
}

// An account waits for its limit to roll, and its login ends meanwhile. The
// daemon's own usage read is told so, and no turn is. The refusal does not
// promise the account any more, until the provider takes the same login again.
func TestWhatAUsageReadIsToldCountsForTheRefusal(t *testing.T) {
	for _, provider := range []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex} {
		t.Run(string(provider), func(t *testing.T) {
			var ended atomic.Bool
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}`
				if ended.Load() {
					status, body = http.StatusUnauthorized, `{"error":{"type":"authentication_error","code":"token_invalidated"}}`
				}
				return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			pool := []accounts.Account{{ID: "one", Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"}}
			server := Server{AccountRef: NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, pool, client),
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}
			server.Handler()
			server.SchedulerRef.MarkExhaustedUntil(provider, "one", "", time.Now().Add(47*time.Minute))
			for _, over := range []bool{false, true, false} {
				ended.Store(over)
				_, _, _, _ = server.AccountRef.fetchAccountUsageLive(context.Background(), client, pool[0])
				refusal := server.poolExhaustedError(provider, pool, "")
				if named := len(refusal.refused) == 1; named != over || (refusal.retryAfterSeconds == 0) != over {
					t.Errorf("login ended %t: %s", over, refusal.tell(httptest.NewRequest(http.MethodPost, "/", nil), refusal))
				}
			}
		})
	}
}

// An account that the provider holds is named with what the provider says, to
// the turn that finds it out and to the next ones, and with no time.
func TestAnAccountOnHoldIsNamedAndNotPromised(t *testing.T) {
	body := `{"error":{"type":"account_on_hold","message":"account_on_hold: this account is restricted"}}`
	for provider, refused := range map[accounts.Provider]error{
		accounts.ProviderClaude: errors.New("Claude OAuth refresh failed: 403 Forbidden: " + body),
		accounts.ProviderCodex:  &accounts.CodexAuthRefreshError{StatusCode: http.StatusForbidden, Body: body},
	} {
		t.Run(string(provider), func(t *testing.T) {
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			pool := []accounts.Account{{ID: "one", Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"}}
			daemon := httptest.NewServer(Server{Sessions: store, MaxBodyBytes: 1 << 20,
				Upstream: mustURL(t, "http://127.0.0.1:1"), ClaudeUpstream: mustURL(t, "http://127.0.0.1:1"),
				AccountRef:       NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, pool, nil),
				SchedulerRef:     selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{AccountID: "one", Provider: provider, Headroom: 1, ShortHeadroom: 1}})),
				RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, refused },
			}.Handler())
			defer daemon.Close()
			path := map[accounts.Provider]string{accounts.ProviderClaude: "/v1/messages", accounts.ProviderCodex: "/v1/responses"}[provider]
			for turn := 1; turn <= 3; turn++ {
				request, _ := http.NewRequest(http.MethodPost, daemon.URL+path, strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
				request.Header.Set("X-Subrouter-Agent", string(provider))
				request.Header.Set("X-Subrouter-Session", "sess")
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				read, _ := io.ReadAll(response.Body)
				response.Body.Close()
				told := string(read)
				if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get(subrouterReasonHeader) != loginRefusedReason ||
					!strings.Contains(told, `"one" on hold and says "account_on_hold: this account is restricted"`) || retryAfterToken.MatchString(told) || response.Header.Get("Retry-After") != "" {
					t.Errorf("turn %d got %d for %q: %s", turn, response.StatusCode, response.Header.Get(subrouterReasonHeader), told)
				}
			}
		})
	}
}

// An account whose login was refused once, and that works again with the same
// login, is spent later. An account in use is not read by itself, so the turns
// that it answers are what ends the refusal: its limit is what is waited for.
func TestATurnThatWorksEndsTheRefusalOfItsLogin(t *testing.T) {
	for name, tc := range map[string]struct {
		provider accounts.Provider
		socket   bool
	}{
		"claude": {provider: accounts.ProviderClaude}, "codex": {provider: accounts.ProviderCodex}, "codex by its socket": {provider: accounts.ProviderCodex, socket: true},
	} {
		t.Run(name, func(t *testing.T) {
			upgrader := websocket.Upgrader{}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.socket {
					if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
						conn.Close()
					}
				}
			}))
			defer upstream.Close()
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			one := accounts.Account{ID: "one", Provider: tc.provider, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"}
			server := Server{Upstream: mustURL(t, upstream.URL), ClaudeUpstream: mustURL(t, upstream.URL), Sessions: store, MaxBodyBytes: 1 << 20,
				AccountRef:       NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{one}, nil),
				SchedulerRef:     selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{AccountID: "one", Provider: tc.provider, Headroom: 1, ShortHeadroom: 1}})),
				RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil },
			}
			daemon := httptest.NewServer(server.Handler())
			defer daemon.Close()
			server.refuseLogin(one, loginRefusal{Kind: loginDenied})
			time.Sleep(time.Millisecond) // the turn is asked for later
			if _, refused := server.refusedLogin(one); !refused {
				t.Fatal("the refusal ended with its mark")
			}
			path := map[accounts.Provider]string{accounts.ProviderClaude: "/v1/messages", accounts.ProviderCodex: "/v1/responses"}[tc.provider]
			headers := http.Header{"X-Subrouter-Agent": {string(tc.provider)}, "X-Subrouter-Session": {"sess"}, "X-Subrouter-Account-Id": {"one"}}
			var response *http.Response
			if tc.socket {
				var conn *websocket.Conn
				if conn, response, err = websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(daemon.URL, "http")+path, headers); err == nil {
					defer conn.Close()
				}
			} else {
				request, _ := http.NewRequest(http.MethodPost, daemon.URL+path, strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
				request.Header = headers
				response, err = http.DefaultClient.Do(request)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if login, refused := server.refusedLogin(one); refused {
				t.Errorf("after a turn that got %d the login still counts as refused: %v", response.StatusCode, login.cause)
			}
		})
	}
}

// A login that this machine cannot read or save was refused by nobody, and a
// new sign-in need not help.
func TestALoginThatThisMachineCannotUseIsNotCalledRefused(t *testing.T) {
	for _, cause := range []error{
		&accounts.UnreadableRecordError{Path: "one.json", Login: "one", Err: errors.New("unexpected end of JSON input")},
		fmt.Errorf("%w: no space left on device", fsutil.ErrNoRoom),
	} {
		refusal := &poolExhaustedError{provider: accounts.ProviderCodex, refused: []refusedLogin{{accountID: "one", cause: cause}}}
		if told := refusal.tell(httptest.NewRequest(http.MethodPost, "/", nil), refusal); strings.Contains(told, "codex refused") || !strings.Contains(told, `"one"`) || !strings.Contains(told, cause.Error()) {
			t.Errorf("told %q", told)
		}
	}
}

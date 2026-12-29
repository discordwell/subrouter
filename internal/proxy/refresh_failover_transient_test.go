package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// renewing is a daemon with the accounts a and b, whose chat "s1" is on a. Each turn renews its login first, and a's renewal ends
// as told.
type renewing struct {
	Server
	renewed []string // whose login was asked for
	served  []string // whom the provider saw, and where the chat was then
}

func newRenewing(t *testing.T, provider accounts.Provider, fails func(context.Context) error) *renewing {
	t.Helper()
	d := &renewing{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chat, _ := d.Sessions.Get(string(provider), "s1")
		d.served = append(d.served, bearerToken(r.Header.Get("Authorization"))+", chat on "+chat.AccountID)
	}))
	t.Cleanup(upstream.Close)
	login := func(id string) accounts.Account {
		return accounts.Account{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id}
	}
	d.Server = Server{
		Accounts: []accounts.Account{login("a"), login("b")}, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), MaxBodyBytes: 1 << 20,
		ClaudeUpstream: mustURL(t, upstream.URL), CodexUpstream: mustURL(t, upstream.URL), sessionLeases: newSessionLeaseStore(),
		RefreshAccountFn: func(ctx context.Context, account accounts.Account) (accounts.Account, error) {
			d.renewed = append(d.renewed, account.ID)
			if account.ID == "a" {
				return account, fails(ctx)
			}
			return account, nil
		},
	}
	if _, err := d.Sessions.Put(string(provider), "s1", "a", ""); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *renewing) turn(ctx context.Context, header http.Header) *httptest.ResponseRecorder {
	path, body := "/v1/messages", `{"model":"claude-sonnet-4-5"}`
	if d.Accounts[0].Provider == accounts.ProviderCodex {
		path, body = "/v1/responses", `{"model":"gpt-5.4","input":"hi"}`
	}
	r := requestFromHere(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	if r.Header = header; header == nil {
		r.Header = http.Header{"X-Subrouter-Agent": {string(d.Accounts[0].Provider)}, "X-Subrouter-Session": {"s1"}}
	}
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	d.Handler().ServeHTTP(w, r)
	return w
}

// marked is whether an account counts as spent, and at is where the chat is.
func (d *renewing) marked() bool {
	provider := d.Accounts[0].Provider
	return d.SchedulerRef.Get().Exhausted(provider, "a") || d.SchedulerRef.Get().Exhausted(provider, "b")
}

func (d *renewing) at() string {
	chat, _ := d.Sessions.Get(string(d.Accounts[0].Provider), "s1")
	return chat.AccountID
}

// Before a turn its account's login may have to be renewed, and that can fail in two ways. Nobody said a word about the login: a
// dead line, an endpoint that is overloaded. Then nothing is marked and nothing moves, and the client tries again; 2,725 accounts
// were marked for nothing in two weeks of September 2026. Or the login is of no use: then the chat goes on elsewhere, once the other
// account has answered. Whoever named the account is told once and for good, with the command that helps, and not ten times
// that there is no account. A sandbox's lease names its account in the same header, and gets another one by asking again.
func TestWhatAFailedRenewalDoesToATurn(t *testing.T) {
	const claude, codex = accounts.ProviderClaude, accounts.ProviderCodex
	said := func(words string) error { return errors.New("Claude OAuth refresh failed: " + words) }
	for name, c := range map[string]struct {
		provider accounts.Provider
		err      error
		pooled   int      // 200: the chat goes on elsewhere. 502: its front waits, and tries again. 503: nobody knows what is wrong
		of       []string // what a pin is told. None: that it may try again
	}{
		"the network is unreachable":   {claude, &url.Error{Op: "Post", URL: "https://platform.claude.com/v1/oauth/token", Err: &net.OpError{Op: "dial", Net: "tcp4", Err: errors.New("connect: network is unreachable")}}, 502, nil},
		"no name can be looked up":     {claude, &net.DNSError{Err: "no such host", Name: "platform.claude.com"}, 502, nil},
		"the line breaks":              {codex, &net.OpError{Op: "read", Net: "tcp4", Err: errors.New("connection reset by peer")}, 502, nil},
		"it takes too long":            {claude, context.DeadlineExceeded, 502, nil},
		"too many ask":                 {claude, said(`429 Too Many Requests: {"error":{"type":"rate_limit_error"}}`), 502, nil},
		"it fails":                     {claude, said("503 Service Unavailable: upstream connect error"), 502, nil},
		"it fails and names a refusal": {claude, said(`502 Bad Gateway: {"error": "invalid_grant"}`), 502, nil},
		"OpenAI's fails":               {codex, &accounts.CodexAuthRefreshError{StatusCode: http.StatusBadGateway}, 502, nil},
		"the login has ended":          {claude, said(`400 Bad Request: {"error": "invalid_grant", "error_description": "Refresh token not found or invalid"}`), 200, []string{"needs re-login", "'sr claude addr a'", "sr claude proxy --account"}},
		"a setup token has ended":      {claude, errors.New(`Claude profile "a" has no usable credential: setup token expired 2026-09-01; re-add with 'sr claude add a'`), 200, []string{"setup token has expired", "'sr claude add a'"}},
		"the account is on hold":       {claude, said(`403 Forbidden: {"error": {"type": "account_on_hold"}}`), 200, []string{"restricted by Anthropic"}},
		"OpenAI refuses":               {codex, &accounts.CodexAuthRefreshError{StatusCode: http.StatusUnauthorized, Body: `{"error":{"code":"refresh_token_expired"}}`}, 200, []string{"account_unusable", "needs re-login", "sr add codex", "SUBROUTER_CODEX_ACCOUNT_ID"}},
		"its profile is gone":          {claude, errors.New(`Claude profile "a" not found`), 200, nil},
		"nobody knows the words":       {claude, errors.New("something else"), 503, nil},
	} {
		fails := func(context.Context) error { return c.err }
		pooled := newRenewing(t, c.provider, fails)
		if w := pooled.turn(t.Context(), nil); c.pooled != http.StatusOK {
			if w.Code != c.pooled || len(pooled.renewed) != 1 || pooled.at() != "a" || pooled.marked() {
				t.Errorf("%s: %d after the logins of %v, the chat is on %s, an account counts as spent: %v; want nothing touched", name, w.Code, pooled.renewed, pooled.at(), pooled.marked())
			}
		} else if w.Code != http.StatusOK || !slices.Equal(pooled.served, []string{"tok-b, chat on a"}) || pooled.at() != "b" || !pooled.marked() {
			t.Errorf("%s: %d, served by %v, and the chat is on %s; want it on b once that has answered", name, w.Code, pooled.served, pooled.at())
		}

		pinned := newRenewing(t, c.provider, fails)
		w := pinned.turn(t.Context(), http.Header{"X-Subrouter-Agent": {string(c.provider)}, "X-Subrouter-Session": {"s1"}, "X-Subrouter-Account-Id": {"a"}})
		again, want := w.Header().Get("X-Should-Retry"), http.StatusServiceUnavailable
		if c.of != nil {
			want = http.StatusForbidden
		}
		if w.Code != want || (again == "false") != (c.of != nil) || !slices.Equal(pinned.renewed, []string{"a"}) || len(pinned.served) > 0 {
			t.Errorf("%s: a pin gets %d, to be tried again %q, after the logins of %v", name, w.Code, again, pinned.renewed)
		}
		for _, words := range append(c.of, "a") {
			if !strings.Contains(w.Body.String(), words) {
				t.Errorf("%s: a pin is not told %q: %s", name, words, w.Body)
			}
		}

		leased := newRenewing(t, c.provider, fails)
		if w := leased.turn(t.Context(), leased.lease(t, "a")); w.Code != http.StatusServiceUnavailable || w.Header().Get("X-Should-Retry") != "" {
			t.Errorf("%s: a lease gets %d, to be tried again %q: %s", name, w.Code, w.Header().Get("X-Should-Retry"), w.Body)
		}
	}
	// So does a lease on an account whose owner keeps the rest of its week.
	kept, _, _ := holdoutFixture(t, 0.04)
	d := &renewing{Server: kept}
	d.sessionLeases, d.ClaudeUpstream = newSessionLeaseStore(), mustURL(t, "http://127.0.0.1:1")
	if w := d.turn(t.Context(), d.lease(t, "held")); w.Code != http.StatusServiceUnavailable || w.Header().Get("X-Should-Retry") != "" {
		t.Errorf("a lease on an account that its owner keeps gets %d, to be tried again %q: %s", w.Code, w.Header().Get("X-Should-Retry"), w.Body)
	}
}

// lease is the header of a sandbox that has been lent an account.
func (d *renewing) lease(t *testing.T, id string) http.Header {
	t.Helper()
	provider, model := d.Accounts[0].Provider, "claude-sonnet-4-5"
	if provider == accounts.ProviderCodex {
		model = "gpt-5.4"
	}
	lease, err := d.sessionLeases.put(sessionLease{ScopeKey: "scope", SessionKey: "leased", Agent: string(provider), Provider: provider, AccountID: id, AuthMode: accounts.AuthModeOAuth, Model: model}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return http.Header{"X-Subrouter-Lease": {lease.Token}}
}

// Somebody presses Esc while the login is renewed. The turn ends there, with one line that says so, and the log calls no login into
// question, whatever became of what was reading it. One Esc once marked all accounts as spent, one after the other.
func TestATurnWhoseClientLeavesDuringRefreshEndsThere(t *testing.T) {
	ctx, leaves := context.WithCancel(t.Context())
	d, logs := newRenewing(t, accounts.ProviderClaude, func(context.Context) error { leaves(); return errors.New("signal: killed") }), &logRecords{}
	d.Logger = slog.New(logs)
	d.turn(ctx, nil)
	if left := logs.attrs(clientLeftMessage, "session"); !slices.Equal(left, []string{"s1"}) {
		t.Errorf("the log says %q, want one line that the client of s1 left", logs.messages())
	}
	if said := logs.attrs("selected account refresh reached no verdict; this turn is not served on it", "account"); len(said) > 0 {
		t.Errorf("the log blames the login of %v", said)
	}
	if len(d.renewed) != 1 || d.at() != "a" || d.marked() {
		t.Errorf("after the logins of %v the chat is on %s, and an account counts as spent: %v", d.renewed, d.at(), d.marked())
	}
}

package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/gorilla/websocket"
)

// A machine of a team has no logins of its own. It borrows one for a turn, sends the turn itself, and tells the team's server what the
// provider answered.

type fakeCredentialBroker struct {
	lease       broker.Lease
	leaseErr    error
	leaseInputs chan broker.LeaseRequest // if somebody waits for them
	reports     chan broker.LeaseOutcome

	mu      sync.Mutex
	asked   []broker.LeaseRequest
	told    []broker.LeaseReport
	dropped []string
}

func (b *fakeCredentialBroker) Lease(_ context.Context, input broker.LeaseRequest) (broker.Lease, error) {
	b.mu.Lock()
	b.asked = append(b.asked, input)
	b.mu.Unlock()
	if b.leaseInputs != nil {
		b.leaseInputs <- input
	}
	return b.lease, b.leaseErr
}

func (b *fakeCredentialBroker) Report(_ context.Context, _ string, report broker.LeaseReport) error {
	b.mu.Lock()
	b.told = append(b.told, report)
	b.mu.Unlock()
	if b.reports != nil {
		b.reports <- report.Outcome
	}
	return nil
}

func (b *fakeCredentialBroker) InvalidateLease(leaseID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dropped = append(b.dropped, leaseID)
}

func (b *fakeCredentialBroker) heard() (told []broker.LeaseReport, dropped []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.told), slices.Clone(b.dropped)
}

func borrowed(account accounts.Account) *fakeCredentialBroker {
	return &fakeCredentialBroker{lease: broker.Lease{ID: "the-lease", Account: account, ExpiresAt: time.Now().Add(5 * time.Minute)}}
}

// What a turn asks for: a wish for an account is no pin, and a door of ChatGPT takes no key. Where the team's server lends nothing, no
// key of this machine pays instead.
func TestWhatATurnAsksTheTeamFor(t *testing.T) {
	const codex, claude = accounts.ProviderCodex, accounts.ProviderClaude
	for _, row := range []struct {
		path, model, header string
		want                broker.LeaseRequest
	}{
		{"/v1/responses", "gpt-5", "", broker.LeaseRequest{Provider: codex}},
		{"/backend-api/codex/responses", "gpt-5", "", broker.LeaseRequest{Provider: codex, RequiredAuthMode: accounts.AuthModeOAuth}},
		{"/v1/messages", "claude-opus-4", "X-Subrouter-Preferred-Account-ID", broker.LeaseRequest{Provider: claude, PreferAccountID: "ann"}},
		{"/v1/messages", "claude-opus-4", "X-Subrouter-Account-ID", broker.LeaseRequest{Provider: claude, ForceAccountID: "ann"}},
		{"/v1/messages", "claude-fable-5", "", broker.LeaseRequest{Provider: claude}},
	} {
		team := &fakeCredentialBroker{leaseErr: errors.New("the team's server lends nothing")}
		handler := Server{CredentialBroker: team, MaxBodyBytes: 1 << 20, ClaudeFableAPIKey: "of-this-machine", Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Errorf("%s %s went to %s without a loan", row.path, row.model, r.URL)
			return nil, errors.New("not here")
		})}.Handler()
		r, w := requestFromHere(http.MethodPost, row.path, strings.NewReader(`{"model":"`+row.model+`","messages":[]}`)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Subrouter-Session", "the-chat")
		if row.header != "" {
			r.Header.Set(row.header, "ann")
		}
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusServiceUnavailable || len(team.asked) != 1 {
			t.Errorf("%s = %d %s, and the team was asked %d times", row.path, w.Code, w.Body, len(team.asked))
			continue
		}
		got := team.asked[0]
		if got.SessionID != "the-chat" || !strings.HasPrefix(row.model, got.Model) || got.Provider != row.want.Provider ||
			got.RequiredAuthMode != row.want.RequiredAuthMode || got.PreferAccountID != row.want.PreferAccountID || got.ForceAccountID != row.want.ForceAccountID {
			t.Errorf("%s with %q asks for %+v, want %+v", row.path, row.header, got, row.want)
		}
	}
}

// What the provider's answer to a borrowed login means for a team: how it ended, what rests, and until when. A wrong scope takes a
// whole account from everybody for one request's refusal. A refused login is given back, and the team told, before the agent has its
// answer, or its next try would get the same login.
func TestWhatTheTeamIsTold(t *testing.T) {
	const claude, codex = accounts.ProviderClaude, accounts.ProviderCodex
	const whole, quota = broker.LeaseCooldownAccount, broker.LeaseCooldownQuota
	reset := strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10)
	fableSpent := map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected", "Anthropic-Ratelimit-Unified-7d_oi-Status": "rejected", "Anthropic-Ratelimit-Unified-5h-Status": "allowed",
		"Anthropic-Ratelimit-Unified-7d-Status": "allowed", "Anthropic-Ratelimit-Unified-Reset": reset}
	for name, row := range map[string]struct {
		login   accounts.Account
		status  int
		header  map[string]string
		outcome broker.LeaseOutcome
		scope   broker.LeaseCooldownScope
		retry   time.Duration // 0 for no time
	}{
		"an answer":                           {login("a", codex), 200, nil, broker.LeaseSuccess, "", 0},
		"a login that has ended":              {login("a", codex), 401, nil, broker.LeaseUnauthorized, "", 0},
		"an error of the provider":            {login("a", codex), 500, nil, broker.LeaseProviderError, "", 0},
		"Codex forbids one request":           {login("a", codex), 403, nil, broker.LeaseForbidden, quota, 0},
		"Claude forbids the organization":     {login("a", claude), 403, nil, broker.LeaseForbidden, whole, 0},
		"Claude forbids a key":                {apiKey("a", claude), 403, nil, broker.LeaseForbidden, quota, 0},
		"a 403 that says Fable is spent":      {login("a", claude), 403, fableSpent, broker.LeaseRateLimited, quota, 2 * time.Hour},
		"a 200 that says Fable is spent":      {login("a", claude), 200, fableSpent, broker.LeaseRateLimited, quota, 2 * time.Hour},
		"a 500 that says all is spent":        {login("a", claude), 500, map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected"}, broker.LeaseRateLimited, whole, 0},
		"a 403 of Cloudflare":                 {login("a", codex), 403, map[string]string{"Server": "cloudflare", "Cf-Mitigated": "challenge"}, broker.LeaseProviderError, "", 0},
		"a 429 of Claude, for a moment":       {login("a", claude), 429, map[string]string{"Anthropic-Ratelimit-Unified-Status": "allowed_warning"}, broker.LeaseRateLimited, quota, 0},
		"a 429 of Codex that names a time":    {login("a", codex), 429, map[string]string{"Retry-After": "120"}, broker.LeaseRateLimited, whole, 2 * time.Minute},
		"a 429 of Codex that does not say it": {login("a", codex), 429, nil, broker.LeaseRateLimited, whole, 0},
	} {
		t.Run(name, func(t *testing.T) {
			row.login.AccountID = "the-workspace"
			sent := ""
			team := borrowed(row.login)
			handler := Server{
				CodexUpstream: mustParseURL(t, "https://codex.test"), APIUpstream: mustParseURL(t, "https://codex.test"), ClaudeUpstream: mustParseURL(t, "https://claude.test"),
				CredentialBroker: team, MaxBodyBytes: 1 << 20,
				RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
					t.Error("a borrowed login is renewed here")
					return account, nil
				},
				Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					body, _ := io.ReadAll(r.Body)
					sent = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") + r.Header.Get("X-Api-Key") + " " + r.Header.Get("ChatGPT-Account-ID") + " " + string(body)
					header := http.Header{"Content-Type": {"application/json"}}
					for name, value := range row.header {
						header.Set(name, value)
					}
					return &http.Response{StatusCode: row.status, Header: header, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
				}),
			}.Handler()
			path, body, workspace := "/v1/responses", `{"model":"gpt-5","input":"hello"}`, "the-workspace"
			if row.login.Provider == claude {
				path, body, workspace = "/v1/messages", `{"model":"claude-opus-4-8","messages":[]}`, ""
			}
			r := requestFromHere(http.MethodPost, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(httptest.NewRecorder(), r)
			if want := row.login.Token + " " + workspace + " " + body; sent != want {
				t.Errorf("the provider got %q, want %q", sent, want)
			}
			refused := row.outcome != broker.LeaseSuccess && row.outcome != broker.LeaseProviderError
			told, dropped := team.heard()
			if refused && len(told) == 0 {
				t.Fatal("the agent has its answer, and the team knows nothing yet")
			}
			eventually(t, "the team is told", func() bool { told, dropped = team.heard(); return len(told) > 0 })
			if len(told) != 1 || told[0].Outcome != row.outcome || told[0].CooldownScope != row.scope || told[0].StatusCode != row.status || refused != slices.Equal(dropped, []string{"the-lease"}) {
				t.Errorf("the team is told %+v, and %v is given back", told, dropped)
			}
			if wait := max(0, time.Until(told[0].RetryAt).Round(time.Minute)); row.retry != 0 && wait != row.retry || row.retry == 0 && row.outcome == broker.LeaseRateLimited && !told[0].RetryAt.IsZero() {
				t.Errorf("the team is told that it rests until %s, want %s", told[0].RetryAt, row.retry)
			}
		})
	}
}

// On a socket the answer that says so is a message in the middle, or the socket does not open. The agent gets it as it is, since there is no
// other login to go on with.
func TestTheTeamIsToldOfARefusalOnASocket(t *testing.T) {
	dial := func(provider http.HandlerFunc) (*fakeCredentialBroker, *websocket.Conn, *http.Response, error) {
		upstream := httptest.NewServer(provider)
		t.Cleanup(upstream.Close)
		team := borrowed(login("a", accounts.ProviderCodex))
		daemon := httptest.NewServer(Server{Upstream: mustParseURL(t, upstream.URL), CredentialBroker: team, MaxBodyBytes: 1 << 20}.Handler())
		t.Cleanup(daemon.Close)
		conn, answer, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(daemon.URL, "http")+"/v1/responses", nil)
		return team, conn, answer, err
	}
	team, _, answer, err := dial(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	if told, dropped := team.heard(); err == nil || answer.StatusCode != http.StatusUnauthorized || len(told) != 1 || told[0].Outcome != broker.LeaseUnauthorized || len(dropped) != 1 {
		t.Errorf("a socket that does not open: %v, the team is told %+v, and %v is given back", err, told, dropped)
	}
	for said, want := range map[string]broker.LeaseOutcome{
		`{"type":"error","error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`:                 broker.LeaseRateLimited,
		`{"type":"error","error":{"type":"authentication_error","message":"Invalid authentication credentials"}}`:              broker.LeaseUnauthorized,
		`{"type":"error","error":{"code":"invalid_token","message":"Invalid access token"}}`:                                   broker.LeaseUnauthorized,
		`{"type":"response.completed","response":{"id":"r","status":"completed","usage":{"input_tokens":1,"total_tokens":1}}}`: broker.LeaseSuccess, // until 2026-12-29 an error, since a socket opens with 101
	} {
		team, conn, _, err := dial(onSockets(func(string) []string { return []string{said} }))
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5"}`)); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, got, err := conn.ReadMessage(); err != nil || string(got) != said {
			t.Errorf("the agent gets %q, %v, want %q", got, err, said)
		}
		_ = conn.Close()
		eventually(t, "the team is told of "+said, func() bool { told, _ := team.heard(); return len(told) > 0 })
		if told, dropped := team.heard(); told[0].Outcome != want || (len(dropped) > 0) != (want != broker.LeaseSuccess) {
			t.Errorf("of %s the team is told %+v, and %v is given back", said, told, dropped)
		}
	}
}

// When the team's server says when to come again, the agent hears it.
func TestTheAgentHearsWhenTheTeamLendsAgain(t *testing.T) {
	team := borrower(t, "srt_0123456789abcdef0123456789abcdef", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "37")
		http.Error(w, "cooling down", http.StatusServiceUnavailable)
	}))
	w := httptest.NewRecorder()
	Server{CredentialBroker: team, MaxBodyBytes: 1 << 20}.Handler().ServeHTTP(w, requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5"}`)))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "37" {
		t.Errorf("%d, Retry-After %q: %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
}

// Without a team serve hands over a client that is nil, and an interface around that is none itself.
func TestNoTeamMeansTheLoginsHere(t *testing.T) {
	var none *broker.Client
	server := Server{CredentialBroker: none, Accounts: []accounts.Account{login("ann", accounts.ProviderCodex)}, Sessions: newSessionStore(t), MaxBodyBytes: 1 << 20, CodexUpstream: mustParseURL(t, "https://codex.test"),
		Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(r.Header.Get("Authorization"))), Request: r}, nil
		})}
	w := httptest.NewRecorder()
	if server.Handler().ServeHTTP(w, requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5"}`))); w.Body.String() != "Bearer token-ann" {
		t.Errorf("a turn = %d %s", w.Code, w.Body)
	}
}

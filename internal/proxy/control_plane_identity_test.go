package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// identityUpstream stands in for Anthropic. It records every call as
// "METHOD path token" and answers with answer(path, token), or 200 {}.
type identityUpstream struct {
	mu     sync.Mutex
	calls  []string
	answer func(path, token string) (int, string)
}

func (u *identityUpstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.calls...)
}

func (u *identityUpstream) setAnswer(answer func(path, token string) (int, string)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.answer = answer
}

func newIdentityUpstream(t *testing.T) (*identityUpstream, *url.URL) {
	t.Helper()
	u := &identityUpstream{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		u.mu.Lock()
		u.calls = append(u.calls, r.Method+" "+r.URL.Path+" "+token)
		answer := u.answer
		u.mu.Unlock()
		status, body := http.StatusOK, `{}`
		if answer != nil {
			status, body = answer(r.URL.Path, token)
		}
		w.Header().Set("Content-Type", "application/json")
		if status == http.StatusTooManyRequests {
			// A spent window, as Anthropic says it: the header that marks.
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u, parsed
}

// identityServer is a three-account Claude pool behind upstream. alpha sorts
// first and has the most headroom, so it is what both the old fallback and the
// scheduler would choose.
func identityServer(t *testing.T, upstream *url.URL, pin string, socket bool) Server {
	t.Helper()
	dir := t.TempDir()
	store, err := session.NewStore(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	return Server{
		ClaudeUpstream: upstream,
		Accounts: []accounts.Account{
			{ID: "zeta@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-zeta"},
			{ID: "alpha@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-alpha"},
			{ID: "mid@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-mid"},
		},
		Sessions: store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "alpha@example.com", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1, Fresh: true},
			{AccountID: "mid@example.com", Provider: accounts.ProviderClaude, Headroom: 0.5, ShortHeadroom: 0.5, Fresh: true},
			{AccountID: "zeta@example.com", Provider: accounts.ProviderClaude, Headroom: 0.5, ShortHeadroom: 0.5, Fresh: true},
		})),
		MaxBodyBytes:        1 << 20,
		IdentityAccountID:   pin,
		IdentityPinRequired: socket,
		claudeCosts:         newClaudeCostStore(filepath.Join(dir, "claude-cost-state.json")),
	}.normalized() // the record of logins comes with it
}

type identityReply struct {
	status int
	reason string
	body   string
}

// policyLimits sends Claude Code's socket-mode control-plane call: no
// credential and no session header.
func policyLimits(t *testing.T, baseURL string) identityReply {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/claude_code/policy_limits", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "claude-code/2.1.328")
	return identityDo(t, req)
}

func identityMessages(t *testing.T, baseURL, sessionID string, header map[string]string) identityReply {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", sessionID)
	for key, value := range header {
		req.Header.Set(key, value)
	}
	return identityDo(t, req)
}

func identityDo(t *testing.T, req *http.Request) identityReply {
	t.Helper()
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return identityReply{status: response.StatusCode, reason: response.Header.Get(subrouterReasonHeader), body: string(body)}
}

// healthIdentity is what the page of health says of the identity, as "state id pin", and nothing where none was configured. It is read by
// these names, since a deploy on a Mac does so too (probe_identity in laptop-deploy-lib.sh), and takes a build back that has no identity.
func healthIdentity(t *testing.T, handler http.Handler) string {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, requestFromHere(http.MethodGet, "/_subrouter/health", nil))
	var page struct {
		Identity map[string]string `json:"control_plane_identity"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(page.Identity["state"] + " " + page.Identity["id"] + " " + page.Identity["pin"])
}

// Claude Code asks who it is and what its organization allows, and keeps the first answer. So one account answers, never one that a
// scheduler picks: with several, a session took another organization's settings for its own. On 2026-11-19 a laptop that serves Claude
// Code's socket had no pin, its lowest account was revoked, and every session lost WebFetch without a word. With a socket the pinned
// account answers or nobody does, and health and the log at the start say so. What is answered there says nothing of the account's turns.
func TestControlPlaneAlwaysAnswersFromOneAccount(t *testing.T) {
	const alpha, mid, ghost = "alpha@example.com", "mid@example.com", "ghost@example.com"
	refuses := func(status int, body string) func(*Server, *identityUpstream) {
		return func(_ *Server, upstream *identityUpstream) {
			upstream.setAnswer(func(path, _ string) (int, string) {
				if path == "/v1/messages" {
					return http.StatusOK, `{}`
				}
				return status, body
			})
		}
	}
	dead := func(server *Server, _ *identityUpstream) { server.claudeCosts.markRevoked(alpha, "tok-alpha") }
	renewal := func(token string, err error) func(*Server, *identityUpstream) {
		return func(server *Server, _ *identityUpstream) {
			server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
				if account.ID == alpha {
					account.Token = token
					return account, err
				}
				return account, nil
			}
		}
	}
	noGrant := renewal("tok-alpha", errors.New(`Claude OAuth refresh failed: 400 Bad Request: {"error": "invalid_grant"}`))
	for _, row := range []struct {
		name, pin string
		socket    bool
		given     []func(*Server, *identityUpstream)
		answers   []string // to one or two calls: the status, and why nobody may answer
		asked     string   // which logins went to Anthropic for them
		health    string
		turn      string // the login of a turn after that
	}{
		{name: "nothing set", answers: []string{"200", "200"}, asked: "tok-alpha tok-alpha"},
		{name: "a pin", pin: mid, answers: []string{"200", "200"}, asked: "tok-mid tok-mid", health: "pinned " + mid},
		{name: "a socket and no pin", socket: true, answers: []string{"503 unpinned", "503 unpinned"}, health: "unpinned"},
		{name: "a pin on nobody", pin: ghost, answers: []string{"200", "200"}, asked: "tok-alpha tok-alpha", health: "missing " + alpha + " " + ghost},
		{name: "a socket and a pin on nobody", pin: ghost, socket: true, answers: []string{"503 missing", "503 missing"}, health: "missing  " + ghost},
		{name: "the first login is dead", given: []func(*Server, *identityUpstream){dead}, answers: []string{"200", "200"}, asked: "tok-mid tok-mid", turn: "tok-mid"},
		{name: "the pinned login is dead", pin: alpha, socket: true, given: []func(*Server, *identityUpstream){dead}, answers: []string{"503 dead", "503 dead"}, health: "dead  " + alpha, turn: "tok-mid"},
		{name: "its owner has signed in again", pin: alpha, socket: true, given: []func(*Server, *identityUpstream){dead, renewal("tok-alpha-2", nil)},
			answers: []string{"200", "200"}, asked: "tok-alpha-2 tok-alpha-2", health: "dead  " + alpha, turn: "tok-mid"},
		// 2026-12-20: health went on calling such a login pinned, and without a pin each call went to it again.
		{name: "a socket, and no renewal", pin: alpha, socket: true, given: []func(*Server, *identityUpstream){noGrant}, answers: []string{"503 refresh_failed", "503 refresh_failed"}, health: "dead  " + alpha, turn: "tok-mid"},
		{name: "a pin, and no renewal", pin: alpha, given: []func(*Server, *identityUpstream){noGrant}, answers: []string{"503 refresh_failed", "200"}, asked: "tok-mid", health: "dead " + mid + " " + alpha, turn: "tok-mid"},
		{name: "no renewal", given: []func(*Server, *identityUpstream){noGrant}, answers: []string{"503 refresh_failed", "200"}, asked: "tok-mid", turn: "tok-mid"},
		{name: "Anthropic has revoked it", pin: alpha, socket: true, given: []func(*Server, *identityUpstream){refuses(http.StatusUnauthorized, anthropicRevokedBodyWithID)},
			answers: []string{"503 " + loginRefusedReason, "503 dead"}, asked: "tok-alpha", health: "dead  " + alpha, turn: "tok-mid"},
		{name: "a 401 that says nothing of the login", pin: alpha, socket: true, given: []func(*Server, *identityUpstream){refuses(http.StatusUnauthorized, `{"type":"error","error":{"type":"authentication_error","message":"Invalid bearer token"}}`)},
			answers: []string{"503 " + loginRefusedReason, "503 " + loginRefusedReason}, asked: "tok-alpha tok-alpha", health: "pinned " + alpha},
		{name: "a scope that it lacks", pin: alpha, socket: true, given: []func(*Server, *identityUpstream){refuses(http.StatusForbidden, `{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile"}}`)},
			answers: []string{"403", "403"}, asked: "tok-alpha tok-alpha", health: "pinned " + alpha},
		{name: "too many questions", pin: alpha, socket: true, given: []func(*Server, *identityUpstream){refuses(http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`)},
			answers: []string{"429"}, asked: "tok-alpha", health: "pinned " + alpha},
	} {
		t.Run(row.name, func(t *testing.T) {
			upstream, upstreamURL := newIdentityUpstream(t)
			server := identityServer(t, upstreamURL, row.pin, row.socket)
			for _, given := range row.given {
				given(&server, upstream)
			}
			daemon := httptest.NewServer(server.Handler())
			defer daemon.Close()
			var answers, asked []string
			for range row.answers {
				reply := policyLimits(t, daemon.URL)
				_, why, _ := strings.Cut(reply.body, "answer this call (")
				if why, _, _ = strings.Cut(why, ")"); reply.reason != controlPlaneIdentityReason {
					why = reply.reason
				}
				answers = append(answers, strings.TrimSpace(strconv.Itoa(reply.status)+" "+why))
			}
			for _, call := range upstream.seen() {
				asked = append(asked, call[strings.LastIndex(call, " ")+1:])
			}
			if !slices.Equal(answers, row.answers) || strings.Join(asked, " ") != row.asked {
				t.Errorf("answered with %q by %q, want %q by %q", answers, asked, row.answers, row.asked)
			}
			if got := healthIdentity(t, server.Handler()); got != row.health {
				t.Errorf("health says %q, want %q", got, row.health)
			}
			state, _, _ := strings.Cut(row.health, " ")
			if got := healthIdentity(t, server.PublicHandler()); got != state {
				t.Errorf("at the public address health says %q, want %q and no account", got, state)
			}
			var log syncBuffer
			server.Logger = slog.New(slog.NewTextHandler(&log, nil))
			server.WarnControlPlaneIdentity(t.Context())
			if loud := strings.Contains(log.String(), "level=WARN") && strings.Contains(log.String(), "state="+state); loud != (state != "" && state != identityPinned) {
				t.Errorf("at the start the log says %q", log.String())
			}
			identityMessages(t, daemon.URL, "a new chat", nil)
			calls := upstream.seen()
			if last := calls[len(calls)-1]; last != "POST /v1/messages "+cmp.Or(row.turn, "tok-alpha") {
				t.Errorf("a turn after that went out as %q", last)
			}
		})
	}
}

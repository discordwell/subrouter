package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	"github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// loginDoors is a daemon with the Claude logins a and b, a the better place, and a made-up Anthropic that answers a's turns
// and renewals as the test says.
type loginDoors struct {
	t             *testing.T
	ref           *AccountRef
	turn, renewal func() (int, string) // what a's next turn and its next renewal are answered
	renewals      int
	server        Server
	daemon        *httptest.Server
}

func newLoginDoors(t *testing.T) *loginDoors {
	d := &loginDoors{t: t, ref: uncheckedCredentialPoolOf(t, "a", "b")}
	works := func() (int, string) { return http.StatusOK, `{"id":"msg","type":"message","content":[]}` }
	d.turn = works
	usage := d.ref.client.Transport
	d.ref.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/oauth/token") {
			return usage.RoundTrip(r)
		}
		d.renewals++
		status, body := d.renewal()
		return &http.Response{StatusCode: status, Status: fmt.Sprint(status, " ", http.StatusText(status)), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body := works()
		if strings.HasSuffix(r.Header.Get("Authorization"), "-a") && !controlPlanePath(r.URL.Path) {
			status, body = d.turn()
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(body, "event:") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(anthropic.Close)
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	d.server = Server{ClaudeUpstream: mustURL(t, anthropic.URL), Sessions: sessions, UsageScoreTTL: time.Hour, MaxBodyBytes: 1 << 20, IdentityAccountID: "a", IdentityPinRequired: true,
		Settings: func() SettingsReport { return SettingsReport{} }}
	d.start()
	return d
}

// start is the daemon after a restart: what it knows it has from the disk.
func (d *loginDoors) start() {
	if d.daemon != nil {
		d.daemon.Close()
	}
	accountsHere, err := d.ref.claudeStore.ListAccounts(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	d.ref = &AccountRef{accounts: accountsHere, store: d.ref.store, claudeStore: d.ref.claudeStore, client: d.ref.client}
	d.server.AccountRef = d.ref
	d.server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{claudeScore("a", 0.9, 0.9), claudeScore("b", 0.3, 0.9)}))
	d.server.SchedulerRef.SetUpdatedAt(time.Now())
	d.daemon = httptest.NewServer(d.server.Handler())
	d.t.Cleanup(d.daemon.Close)
}

func (d *loginDoors) asks(method, path string, header http.Header) (*http.Response, string) {
	request, _ := http.NewRequest(method, d.daemon.URL+path, strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
	request.Header = header
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		d.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

// says is what each door says of a's login: whether it works.
func (d *loginDoors) says() map[string]bool {
	d.t.Helper()
	chat := func(header http.Header) (*http.Response, string) {
		header.Set("X-Subrouter-Agent", "claude")
		header.Set("X-Subrouter-Session", fmt.Sprint("s", time.Now().UnixNano()))
		return d.asks(http.MethodPost, "/v1/messages", header)
	}
	pinned, _ := chat(http.Header{"X-Subrouter-Account-Id": {"a"}})
	fresh, _ := chat(http.Header{})
	d.ref.InvalidateUsageStatusCache()
	var rows []AccountUsageStatus
	if _, page := d.asks(http.MethodGet, "/_subrouter/usage-status", http.Header{}); json.Unmarshal([]byte(page), &rows) != nil || len(rows) != 2 {
		d.t.Fatalf("the page is %s", page)
	}
	row := rows[0]
	var peers PeersUsageStatus
	if _, page := d.asks(http.MethodGet, PeersUsageStatusPath, http.Header{}); json.Unmarshal([]byte(page), &peers) != nil {
		d.t.Fatalf("the needs are %s", page)
	}
	var settings SettingsReport
	control := httptest.NewRecorder() // of a command on this machine
	if d.server.ControlHandler().ServeHTTP(control, httptest.NewRequest(http.MethodGet, SettingsPath, nil)); json.Unmarshal(control.Body.Bytes(), &settings) != nil {
		d.t.Fatalf("the settings are %s", control.Body)
	}
	needed := false
	for _, need := range peers.Needs {
		needed = needed || need.Kind == "login" && need.About == "a"
	}
	return map[string]bool{
		"a turn on it": pinned.StatusCode == http.StatusOK,
		"a trial":      slices.Contains(settings.Logins, "claude a"), // of a new build, which has to go when it loses one (LostSince)
		"the choice":   fresh.Header.Get(subrouterAccountHeader) == "a",
		"the page":     row.AuthValid && row.RevokedSince.IsZero() && row.LoginUnusable == "" && row.Error == "",
		"the needs":    !needed,
		"health":       d.server.ControlPlaneIdentityStatus(d.t.Context()).State == identityPinned,
	}
}

func (d *loginDoors) all(when string, works bool) {
	d.t.Helper()
	for door, says := range d.says() {
		if says != works {
			d.t.Errorf("%s: %s says that the login works: %t", when, door, says)
		}
	}
}

// signsIn is a person who signs in anew with a command, in another process.
func (d *loginDoors) signsIn() {
	d.t.Helper()
	if err := d.ref.claudeStore.ImportProfileCredential("a", agentclaude.CredentialInfo{AccessToken: "new-a", RefreshToken: "renews-a", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.ref.Reload(); err != nil {
		d.t.Fatal(err)
	}
}

// Whoever asks whether a login works gets one answer: a turn on it, the choice for a new chat, the page that sr status shows,
// the line that calls a person, the supervisor that judges a new build, and health. Six records said it before 2026-12-29, and each door asked others of them.
func TestEveryDoorSaysTheSameOfALogin(t *testing.T) {
	refused := func(status int, body string) func() (int, string) {
		return func() (int, string) { return status, body }
	}
	t.Run("the provider refuses it once and takes it again", func(t *testing.T) {
		d := newLoginDoors(t)
		works := d.turn
		d.turn = refused(http.StatusUnauthorized, anthropicRevokedBodyWithID)
		d.all("refused", false)
		// This one is answered whoever asks.
		if hello, _ := d.asks(http.MethodGet, "/api/hello", http.Header{"X-Subrouter-Agent": {"claude"}, "X-Subrouter-Account-Id": {"a"}}); hello.StatusCode != http.StatusOK {
			t.Fatalf("hello got %d", hello.StatusCode)
		}
		if state := d.server.ControlPlaneIdentityStatus(t.Context()).State; state != identityDead {
			t.Errorf("after a hello health says %q", state)
		}
		d.turn = works
		d.all("taken again", true)
	})
	t.Run("its setup token has expired", func(t *testing.T) {
		d := newLoginDoors(t)
		writeClaudeCredential(t, d.ref.claudeStore.ClaudeConfigDir("a"), agentclaude.CredentialInfo{AccessToken: "old-a", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()})
		d.start()
		d.all("expired", false)
	})
	t.Run("a later turn is refused inside a stream that began with 200", func(t *testing.T) {
		for status, words := range map[int]string{http.StatusUnauthorized: anthropicRevokedBodyWithID, http.StatusForbidden: anthropicOrgOAuthOffBody} {
			d, tried := newLoginDoors(t), 0
			for _, answer := range []func() (int, string){refused(status, words), refused(http.StatusOK, "event: error\ndata: "+words+"\n\n")} {
				d.turn = answer
				d.asks(http.MethodPost, "/v1/messages", http.Header{"X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"pinned"}, "X-Subrouter-Account-Id": {"a"}})
			}
			state := d.server.ControlPlaneIdentityStatus(t.Context()).State
			d.turn = func() (int, string) { tried++; return status, words }
			d.asks(http.MethodPost, "/v1/messages", http.Header{"X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"new"}})
			if state != identityDead || tried != 0 {
				t.Errorf("after a %d health says %q, and a new chat was tried on it %d times", status, state, tried)
			}
		}
	})
	t.Run("Claude Code signs in beside the daemon", func(t *testing.T) {
		d := newLoginDoors(t)
		d.renewal = refused(http.StatusBadRequest, `{"error":"invalid_grant"}`)
		folder := d.ref.claudeStore.ClaudeConfigDir("a")
		writeClaudeCredential(t, folder, agentclaude.CredentialInfo{AccessToken: "old-a", RefreshToken: "ref-a", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()})
		d.start()
		d.all("refused", false)
		writeClaudeCredential(t, folder, agentclaude.CredentialInfo{AccessToken: "new-a", RefreshToken: "renews-a", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()})
		d.all("signed in", true)
	})
	t.Run("its renewal is refused after the client has gone", func(t *testing.T) {
		d := newLoginDoors(t)
		sent, gone := make(chan bool, 1), make(chan bool)
		d.renewal = func() (int, string) {
			sent <- true
			<-gone
			return http.StatusBadRequest, `{"error":"invalid_grant"}`
		}
		writeClaudeCredential(t, d.ref.claudeStore.ClaudeConfigDir("a"), agentclaude.CredentialInfo{AccessToken: "old-a", RefreshToken: "ref-a", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()})
		d.start()
		ctx, leave := context.WithCancel(t.Context())
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, d.daemon.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
		request.Header = http.Header{"X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"left"}, "X-Subrouter-Account-Id": {"a"}}
		left := make(chan bool)
		go func() {
			_, _ = http.DefaultClient.Do(request)
			close(left)
		}()
		<-sent
		leave()
		<-left
		close(gone)
		d.all("refused", false)
		if d.renewals != 1 {
			t.Errorf("the refresh token was sent %d times, want once", d.renewals)
		}
	})
	t.Run("its renewal is refused", func(t *testing.T) {
		d := newLoginDoors(t)
		d.renewal = refused(http.StatusBadRequest, `{"error":"invalid_grant"}`)
		writeClaudeCredential(t, d.ref.claudeStore.ClaudeConfigDir("a"), agentclaude.CredentialInfo{AccessToken: "old-a", RefreshToken: "ref-a", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()})
		d.start()
		d.all("refused", false)
		d.start()
		d.all("after a restart", false)
		if d.renewals != 1 {
			t.Errorf("the refresh token was sent %d times, want once", d.renewals)
		}
		d.signsIn()
		d.all("signed in anew", true)
		d.start()
		d.all("signed in anew, after a restart", true)
	})
}

// A chat of a team has an account whose login ends for good. Its next lease is of the account that is free: it was offered the
// dead one on every try and got a 503 each time, since no time at which a login works again was taken for no refusal.
// Nothing else of this package lends from a server that counts no chats, where a loan has no placement (openPlacement).
func TestATeamsChatLeavesALoginThatEnded(t *testing.T) {
	for _, ended := range []struct {
		how    string
		status int
		body   string
	}{
		{"it is revoked", http.StatusUnauthorized, anthropicRevokedBodyWithID},
		{"its organization is barred", http.StatusForbidden, anthropicOrgOAuthOffBody},
	} {
		t.Run(ended.how, func(t *testing.T) {
			d := newLoginDoors(t)
			leased := func() string {
				t.Helper()
				lease, err := borrowerOf(t, &d.server).Lease(t.Context(), // a new client, which remembers no loan
					broker.LeaseRequest{Provider: accounts.ProviderClaude, AgentType: "claude", SessionID: "chat", PreferAccountID: "a", Model: "claude-opus-5"})
				if err != nil {
					t.Fatal(err)
				}
				return lease.Account.ID
			}
			if account := leased(); account != "a" {
				t.Fatalf("the chat began on %s, want a", account)
			}
			d.turn = func() (int, string) { return ended.status, ended.body }
			d.asks(http.MethodPost, "/v1/messages", http.Header{"X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"other"}, "X-Subrouter-Account-Id": {"a"}})
			if account := leased(); account != "b" {
				t.Errorf("the chat was lent %s, want b", account)
			}
		})
	}
}

// The provider refuses a turn in words that are not final. The account is tried again after an hour, and that says nothing about
// its login: until an answer does, a refused turn, the page and the needs go on saying so. The page fell silent after the hour.
// Beside it only the story a-login-is-barred-and-can-be-renewed has a login whose turns alone are refused.
func TestARefusalStandsWhenTheAccountIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		one := accounts.Account{ID: "one", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
		server := Server{AccountRef: &AccountRef{accounts: []accounts.Account{one}, store: accounts.CodexStore{Dir: t.TempDir()}},
			SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{claudeScore("one", 0.9, 0.9)}))}.normalized()
		says := func(when string, refused, tried bool) {
			t.Helper()
			page := server.withLogins([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: "one", Provider: one.Provider, AuthMode: one.AuthMode, AuthChecked: true, AuthValid: true}}})
			if _, stands := server.refusedLogin(one); stands != refused || (page[0].LoginUnusable != "") != refused || (len(needsOf(page, nil, time.Now())) == 1) != refused {
				t.Errorf("%s: a turn says refused %t, the page %q, the needs %v", when, stands, page[0].LoginUnusable, needsOf(page, nil, time.Now()))
			}
			if out := server.scheduler().Exhausted(one.Provider, one.ID); out == tried {
				t.Errorf("%s: the account is out: %t", when, out)
			}
		}
		server.markAccountExhaustedCredentialForAccount(one)
		says("at once", true, false)
		time.Sleep(credentialExhaustionTTL + time.Second)
		says("an hour later", true, true)
		server.AccountRef.hearLogin(one, nil, time.Now().Add(-credentialExhaustionTTL-time.Minute))
		says("after a good answer from before", true, true)
		server.AccountRef.hearLogin(one, nil, time.Now())
		says("after a good answer", false, true)
		// The usage page reads well for a login whose turns the organization refuses.
		server.markPersistentAuthorizationDenial(one)
		time.Sleep(time.Second)
		server.AccountRef.hearLogin(one, nil, time.Now())
		if _, stands := server.refusedLogin(one); !stands {
			t.Error("a usage page ended the refusal of turns")
		}
	})
}

// The logins of the other providers go through the same record. One that its provider refused is named to each turn, with the
// command that repairs it, and on the page and in the line that calls a person. Its refresh token is sent once, however many turns
// and looks at the page there are, and not again after a restart. Kimi's went out with each of them, and nobody was called.
func TestEveryProvidersLoginIsRefusedOnce(t *testing.T) {
	const words = `{"error":{"code":"refresh_token_reused","message":"Your refresh token has already been used"}}`
	soon, later := time.Now().Add(time.Minute), time.Now().Add(time.Hour)
	stored := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}
	kimis, grok := kimi.Store{ManagedDir: t.TempDir()}.ForServing(), agentgrok.Store{Path: filepath.Join(t.TempDir(), "oauth.json")}
	key := func(value string) accounts.StoredCodexAccount {
		return accounts.StoredCodexAccount{Email: "qwen-token:work", Provider: accounts.ProviderQwenToken, Auth: accounts.CodexAuthFile{OpenAIAPIKey: value}}
	}
	kimiSignIn := func(login string, expires time.Time) error {
		_, err := kimis.SaveManagedCredential("work", kimi.CredentialInfo{AccessToken: login, RefreshToken: login + "-refresh", OAuthDeviceID: "device", ExpiresAt: expires})
		return err
	}
	for _, provider := range []struct {
		name, path, command string
		signIn              func(login string, expires time.Time) error
		status              int
		renewal             string // what the refused renewal is answered, "" for a key, whose turn hears the provider itself
		sent                int32  // how often its refresh token goes out in all, before a restart and after it
	}{
		{"kimi", "/kimi/v1/chat/completions", "sr add kimi work", kimiSignIn, http.StatusBadRequest, `{"error":"invalid_grant"}`, 1},
		// Words that nobody knows may not be final: it is asked again after an hour, or a restart.
		{"kimi", "/kimi/v1/chat/completions", "sr add kimi work", func(login string, expires time.Time) error {
			return kimiSignIn("silent-"+login, expires)
		}, http.StatusUnauthorized, `{"message":"unauthorized"}`, 2},
		{"grok", "/grok/v1/chat/completions", "sr add grok", func(login string, expires time.Time) error {
			_, err := grok.SaveCredential(agentgrok.CredentialInfo{AccessToken: login, RefreshToken: login + "-refresh", ExpiresAt: expires})
			return err
		}, http.StatusBadRequest, `{"error":"invalid_grant"}`, 1},
		{"codex", "/v1/responses", "sr add codex", func(login string, expires time.Time) error {
			return stored.SaveStored(proxyStoredOAuthAccount("work@example.com", login, expires.Add(-time.Minute)))
		}, http.StatusBadRequest, words, 1},
		{"qwen", "/qwen-token/v1/chat/completions", "sr add-key --provider qwen-token", func(login string, _ time.Time) error { return stored.SaveStored(key(login)) }, 0, "", 0},
	} {
		t.Run(provider.name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", t.TempDir())
			var renewals atomic.Int32
			var ended atomic.Bool
			ended.Store(true)
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, `{"data":[]}`
				switch {
				case strings.Contains(r.URL.Path, "openid-configuration"):
					body = `{"device_authorization_endpoint":"https://auth.x.ai/device","token_endpoint":"https://auth.x.ai/token"}`
				case strings.HasSuffix(r.URL.Path, "/token"):
					renewals.Add(1)
					status, body = provider.status, provider.renewal
				}
				return &http.Response{StatusCode: status, Status: fmt.Sprint(status, " ", http.StatusText(status)), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if ended.Load() {
					w.WriteHeader(http.StatusUnauthorized)
				}
				_, _ = io.WriteString(w, `{}`)
			}))
			defer upstream.Close()
			at := mustURL(t, upstream.URL)
			var daemon *httptest.Server
			start := func() {
				if daemon != nil {
					daemon.Close()
				}
				ref, err := OpenAccountRefWithSources(t.Context(), stored, agentclaude.Store{Dir: t.TempDir()}, client, []OAuthAccountSource{kimis, grok})
				if err != nil {
					t.Fatal(err)
				}
				sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
				if err != nil {
					t.Fatal(err)
				}
				daemon = httptest.NewServer(Server{AccountRef: ref, Sessions: sessions, MaxBodyBytes: 1 << 20, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
					Upstream: at, ProviderUpstreams: providers.Set{"kimi": at, "grok": at, "grok-subscription": at, "qwen-token": at}}.Handler())
			}
			asks := func(method, path string) (*http.Response, string) {
				t.Helper()
				request, _ := http.NewRequest(method, daemon.URL+path, strings.NewReader(`{"model":"m","messages":[]}`))
				request.Header.Set("X-Subrouter-Agent", provider.name)
				request.Header.Set("X-Subrouter-Session", "chat")
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				body, _ := io.ReadAll(response.Body)
				return response, string(body)
			}
			if err := provider.signIn("first", soon); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"at first", "after a restart"} {
				start()
				for turn := range 2 {
					response, told := asks(http.MethodPost, provider.path)
					if named := response.StatusCode == http.StatusServiceUnavailable && response.Header.Get(subrouterReasonHeader) == loginRefusedReason && strings.Contains(told, provider.command); !named && provider.renewal != "" {
						t.Errorf("%s, turn %d got %d for %q: %s", when, turn, response.StatusCode, response.Header.Get(subrouterReasonHeader), told)
					}
					asks(http.MethodGet, "/_subrouter/usage-status?refresh=1")
				}
				if _, page := asks(http.MethodGet, PeersUsageStatusPath); !strings.Contains(page, `"kind": "login"`) || provider.name != "codex" && !strings.Contains(page, provider.command) {
					t.Errorf("%s nobody is called to %s: %s", when, provider.command, page)
				}
			}
			if sent := renewals.Load(); sent != provider.sent {
				t.Errorf("the refresh token was sent %d times, want %d", sent, provider.sent)
			}
			ended.Store(false)
			if err := provider.signIn("second", later); err != nil {
				t.Fatal(err)
			}
			start()
			if response, told := asks(http.MethodPost, provider.path); response.StatusCode != http.StatusOK {
				t.Errorf("after a new sign-in a turn got %d: %s", response.StatusCode, told)
			}
			if _, page := asks(http.MethodGet, PeersUsageStatusPath); strings.Contains(page, `"kind": "login"`) {
				t.Errorf("after a new sign-in a person is still called: %s", page)
			}
		})
	}
}

// A person has a login of Claude and one of Codex under one address, and both are refused for good. Each is refused for itself:
// both rows go on saying so, and neither refresh token goes out again however often somebody looks.
func TestTwoLoginsOfOneAddressAreRefusedEachForItself(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	const address = "work@example.com"
	codex, claude := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}, agentclaude.Store{Dir: t.TempDir()}
	ended := time.Now().Add(-time.Hour)
	if err := errors.Join(codex.SaveStored(proxyStoredOAuthAccount(address, "codex", ended)),
		claude.ImportProfileCredential(address, agentclaude.CredentialInfo{AccessToken: "claude", RefreshToken: "claude-refresh", ExpiresAt: ended.UnixMilli()})); err != nil {
		t.Fatal(err)
	}
	var sent atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent.Add(1)
		return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Request: r}, nil
	})}
	ref, err := OpenAccountRef(codex, claude, client)
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	for look := range 3 {
		for _, row := range ref.UsageStatusesFresh(t.Context()) {
			if look == 2 && !row.AuthValid && row.LoginUnusable != "" {
				refused++
			}
		}
	}
	if refused != 2 || sent.Load() != 2 {
		t.Errorf("%d of 2 logins count as refused, and their refresh tokens went out %d times, want 2", refused, sent.Load())
	}
}

// A renewal that somebody forces is refused, and the access token is good for days more. The account is left alone for an hour,
// and then it serves until its token ends. Its refresh token does not go out again.
func TestALoginServesUntilItsAccessTokenEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("CODEX_HOME", t.TempDir())
		store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}
		if err := store.SaveStored(proxyStoredOAuthAccount("work@example.com", "good", time.Now().Add(4*24*time.Hour))); err != nil {
			t.Fatal(err)
		}
		sent := 0
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent++
			return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"refresh_token_reused","message":"refresh token reused"}}`)), Request: r}, nil
		})}
		ref, err := OpenAccountRef(store, agentclaude.Store{Dir: t.TempDir()}, client)
		if err != nil {
			t.Fatal(err)
		}
		server := Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}.normalized()
		one := ref.All()[0]
		ref.Statuses(t.Context(), true)
		if !server.scheduler().Exhausted(one.Provider, one.ID) {
			t.Error("a refused renewal does not leave the account alone")
		}
		time.Sleep(credentialExhaustionTTL + time.Second)
		if _, err := ref.Refresh(t.Context(), one); err != nil || server.scheduler().Exhausted(one.Provider, one.ID) {
			t.Errorf("the account is out though its token is good: %v", err)
		}
		time.Sleep(5 * 24 * time.Hour)
		if _, err := ref.Refresh(t.Context(), one); err == nil {
			t.Error("the account serves with a token that has ended")
		}
		if sent != 1 {
			t.Errorf("the refresh token was sent %d times, want once", sent)
		}
	})
}

// Two workers write down refusals side by side, as during an update, and each is killed at some moment. What a worker had
// written when it was killed stands, the list can be read, and neither has taken away what the other wrote.
func TestARefusalOutlivesAKill(t *testing.T) {
	account := func(worker string, n int) accounts.Account {
		return accounts.Account{ID: fmt.Sprint(worker, n), Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	}
	daemon := func(dir string) *AccountRef {
		return &AccountRef{store: accounts.CodexStore{Dir: dir}, claudeStore: agentclaude.Store{Dir: dir}}
	}
	if worker := os.Getenv("TEST_REFUSES_AS"); worker != "" {
		slog.SetDefault(slog.New(slog.DiscardHandler))
		for n, ref := 0, daemon(os.Getenv("TEST_REFUSES_IN")); ; n++ {
			ref.noteCredResult(account(worker, n), errors.New("invalid_grant"))
			fmt.Println("wrote", n)
		}
	}
	for round := range 6 {
		dir, wrote := t.TempDir(), map[string]int{}
		var workers [2]*exec.Cmd
		var said [2]*bufio.Reader
		for i, name := range []string{"x", "y"} {
			workers[i] = exec.Command(os.Args[0], "-test.run=^TestARefusalOutlivesAKill$")
			workers[i].Env = append(os.Environ(), "TEST_REFUSES_AS="+name, "TEST_REFUSES_IN="+dir)
			out, err := workers[i].StdoutPipe()
			if err = errors.Join(err, workers[i].Start()); err != nil {
				t.Fatal(err)
			}
			said[i] = bufio.NewReader(out)
		}
		for i, name := range []string{"x", "y"} {
			if first, err := said[i].ReadString('\n'); err != nil {
				t.Fatalf("worker %s said %q, %v", name, first, err)
			}
			time.Sleep(time.Duration(11+17*round) * time.Millisecond)
			_ = workers[i].Process.Kill()
			rest, _ := io.ReadAll(said[i])
			_ = workers[i].Wait()
			wrote[name] = 1 + strings.Count(string(rest), "\n")
		}
		next := daemon(dir)
		for name, count := range wrote {
			for n := range count {
				if _, refused := next.terminalCredFailure(account(name, n)); !refused {
					t.Fatalf("round %d: worker %s wrote %d refusals, and number %d is gone", round, name, count, n)
				}
			}
		}
	}
}

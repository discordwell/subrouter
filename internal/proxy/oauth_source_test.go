package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// stubOAuthSource records refresh calls and returns a fixed account.
type stubOAuthSource struct {
	provider     accounts.Provider
	refreshCalls int
	refreshed    accounts.Account
	err          error
	listed       []accounts.Account
	listErr      error
}

func (s *stubOAuthSource) Provider() accounts.Provider { return s.provider }

func (s *stubOAuthSource) ListAccounts(_ context.Context) ([]accounts.Account, error) {
	return s.listed, s.listErr
}

func (s *stubOAuthSource) RefreshAccount(_ context.Context, _ *http.Client, account accounts.Account) (accounts.Account, error) {
	s.refreshCalls++
	if s.err != nil {
		return account, s.err
	}
	return s.refreshed, nil
}

type stubOAuthUsageSource struct {
	stubOAuthSource
	plan     string
	windows  []accounts.UsageWindow
	usageErr error
}

func (s *stubOAuthUsageSource) FetchUsage(_ context.Context, _ *http.Client, _ accounts.Account) (string, []accounts.UsageWindow, error) {
	return s.plan, s.windows, s.usageErr
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

// What a renewal leaves: the source of the login's own provider is asked, once, and a login that it can't renew stays as it was. A
// key, and a login that no source is for, are left alone.
func TestAccountRefRefreshAsksTheSourceOfTheLogin(t *testing.T) {
	kimi := accounts.Account{ID: "kimi-code", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
	fresh := kimi
	fresh.Token = "fresh"
	key := accounts.Account{ID: "apikey:kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "key"}
	other := accounts.Account{ID: "other", Provider: accounts.ProviderZAI, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	for name, c := range map[string]struct {
		account accounts.Account
		fails   error
		want    accounts.Account
		asked   int
	}{
		"a login":                  {kimi, nil, fresh, 1},
		"a login that is refused":  {kimi, errors.New("401 Unauthorized"), kimi, 1},
		"a key":                    {key, nil, key, 0},
		"a login without a source": {other, nil, other, 0},
	} {
		ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{c.account}, nil)
		source := &stubOAuthSource{provider: accounts.ProviderKimi, refreshed: fresh, err: c.fails}
		ref.oauthSources = []OAuthAccountSource{source}
		got, err := ref.Refresh(t.Context(), c.account)
		stored, _ := ref.Snapshot()
		if got != c.want || (err != nil) != (c.fails != nil) || source.refreshCalls != c.asked || len(stored) != 1 || stored[0] != c.want {
			t.Errorf("%s: err %v, the source asked %d times, changed %v and stored so %v", name, err, source.refreshCalls, got != c.account, len(stored) == 1 && stored[0] == got)
		}
	}
}

// What sr status shows of a login whose provider is neither Claude nor Codex, and of a key: what the provider's own page says, that the
// login works where there is no such page, and never a figure that nobody read. A key for an address that somebody set is shown to nobody
// else, and a login that can't be read stands beside those that can.
func TestWhatThePageSaysOfTheOtherProviders(t *testing.T) {
	kimi := accounts.Account{ID: "kimi-subscription:work", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Label: "work", Token: "access"}
	grok := accounts.Account{ID: "grok-subscription", Provider: accounts.ProviderGrok, AuthMode: accounts.AuthModeOAuth, Label: "Grok subscription", Token: "access"}
	type row = AccountUsageStatus
	said := func(windows ...accounts.UsageWindow) string {
		text := ""
		for _, w := range windows {
			text += fmt.Sprintf(" %s %v%%", w.Name, w.UsedPercent)
		}
		return strings.TrimSpace(text)
	}
	for _, c := range []struct {
		name   string
		source OAuthAccountSource
		key    accounts.Provider
		answer func(path string) (int, string) // of the address that is set for the key
		want   []func(row) bool
	}{
		{name: "Kimi, whose page is read",
			source: &stubOAuthUsageSource{stubOAuthSource: stubOAuthSource{provider: accounts.ProviderKimi, listed: []accounts.Account{kimi}, refreshed: kimi}, plan: "subscription", windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 25, LimitWindowSeconds: 18000}}},
			want: []func(row) bool{func(r row) bool {
				return r.ID == kimi.ID && r.PlanType == "subscription" && r.AccountIdentity == "work" && r.AuthValid && r.QuotaUsageKnown && !r.Active && said(r.Windows...) == "5h 25%"
			}}},
		{name: "Kimi, one of whose logins is torn",
			source: &stubOAuthUsageSource{stubOAuthSource: stubOAuthSource{provider: accounts.ProviderKimi, listed: []accounts.Account{kimi}, listErr: errors.New("one is torn"), refreshed: kimi}, plan: "subscription"},
			want:   []func(row) bool{func(r row) bool { return r.ID == "kimi" && r.Error != "" }, func(r row) bool { return r.ID == kimi.ID && r.AuthValid }}},
		{name: "Grok, which has no page",
			source: &stubOAuthSource{provider: accounts.ProviderGrok, listed: []accounts.Account{grok}, refreshed: grok},
			want: []func(row) bool{func(r row) bool {
				return r.ID == grok.ID && r.AuthMode == accounts.AuthModeOAuth && r.PlanType == "subscription" && r.AuthChecked && r.AuthValid && !r.QuotaUsageKnown && len(r.Windows) == 0
			}}},
		{name: "a key of OpenRouter", key: accounts.ProviderOpenRouter,
			answer: func(path string) (int, string) {
				if path != "/api/v1/key" {
					return http.StatusNotFound, ""
				}
				return http.StatusOK, `{"data":{"limit":200,"limit_remaining":150,"limit_reset":"monthly"}}`
			},
			want: []func(row) bool{func(r row) bool {
				return r.ProviderHealth == "auth ok" && r.AuthValid && r.QuotaStatus == "live" && r.QuotaUsageKnown && said(r.Windows...) == "monthly 25%" && r.Credits != nil && r.Credits.Balance == "150"
			}}},
		{name: "a key of Kimi for another address, which works and shows no quota", key: accounts.ProviderKimi,
			answer: func(path string) (int, string) {
				if path != "/api/v1/models" {
					return http.StatusForbidden, `{}`
				}
				return http.StatusOK, `{"data":[]}`
			},
			want: []func(row) bool{func(r row) bool {
				return r.ProviderHealth == "auth ok" && r.AuthChecked && r.AuthValid && !r.QuotaUsageKnown
			}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := accounts.CodexStore{Dir: t.TempDir()}
			if c.key != "" {
				if _, _, err := store.AddProviderAPIKey(c.key, "work", "the-key"); err != nil {
					t.Fatal(err)
				}
			}
			ref := NewAccountRef(store, nil, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "set.by.somebody" || r.Header.Get("Authorization") != "Bearer the-key" {
					t.Errorf("a key was shown to %s", r.URL)
					return nil, errors.New("elsewhere")
				}
				code, body := c.answer(r.URL.Path)
				return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})})
			ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
			if c.source != nil {
				ref.oauthSources = []OAuthAccountSource{c.source}
			}
			at := mustParseURL(t, "https://set.by.somebody/api/v1")
			w := httptest.NewRecorder()
			(Server{AccountRef: ref, Sessions: newSessionStore(t), ProviderUpstreams: providers.Set{"kimi": at, "openrouter": at}}).Handler().ServeHTTP(w, requestFromHere(http.MethodGet, "/_subrouter/usage-status", nil))
			var got []row
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != len(c.want) {
				t.Fatalf("%d %s (%v), want %d rows", w.Code, w.Body, err, len(c.want))
			}
			for i, is := range c.want {
				if !is(got[i]) {
					t.Errorf("row %d is %+v", i, got[i])
				}
			}
		})
	}
}

// A renewal waits for whoever adds or removes an account at that moment, or it would write the login of one that is gone. And the login
// of the person's own Kimi is neither served nor renewed, though it lies where a store looks. A key and a login of one name are two.
func TestTheLoginsOfKimiAndGrok(t *testing.T) {
	for _, pointer := range []bool{false, true} { // a store may be handed over as itself or as a pointer
		root := t.TempDir()
		own := filepath.Join(root, "credentials", "kimi-code.json")
		const its = `{"access_token":"own","refresh_token":"own","expires_at":1}`
		if err := errors.Join(os.MkdirAll(filepath.Dir(own), 0o700), os.WriteFile(own, []byte(its), 0o600)); err != nil {
			t.Fatal(err)
		}
		kimi := agentkimi.Store{Path: own, ManagedDir: filepath.Join(root, "managed")}
		managed, err := kimi.SaveManagedCredential("work", agentkimi.CredentialInfo{AccessToken: "old", RefreshToken: "old", ExpiresAt: time.Now().Add(-time.Hour), OAuthDeviceID: "device"})
		if err != nil {
			t.Fatal(err)
		}
		store := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
		key, _, err := store.AddProviderAPIKey(accounts.ProviderKimi, "work", "a-key")
		if err != nil {
			t.Fatal(err)
		}
		grokFile := filepath.Join(root, "grok.json")
		if err := os.WriteFile(grokFile, []byte(grokLogin), 0o600); err != nil {
			t.Fatal(err)
		}
		sources := []OAuthAccountSource{kimi, agentgrok.Store{Path: grokFile}}
		if pointer {
			sources = []OAuthAccountSource{&kimi}
		}
		asked := 0
		open := func() *AccountRef {
			ref, err := OpenAccountRefWithSources(t.Context(), store, agentclaude.Store{Dir: filepath.Join(root, "claude")}, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				asked++
				return nil, errors.New("no provider here")
			})}, sources)
			if err != nil {
				t.Fatal(err)
			}
			ref.SetProviderUpstreams(providers.Set{"kimi": mustParseURL(t, "https://kimi.test"), "grok-subscription": mustParseURL(t, "https://grok.test")})
			return ref
		}
		ref := open()
		var ids []string
		for _, account := range ref.All() {
			ids = append(ids, account.ID)
		}
		if !slices.Contains(ids, managed.ID) || !slices.Contains(ids, key.Email) || slices.Contains(ids, "kimi-code") {
			t.Errorf("served are %v, want the login and the key called work, and not the person's own", ids)
		}
		if _, err := ref.Refresh(t.Context(), accounts.Account{ID: "kimi-code", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth}); err == nil || asked != 0 {
			t.Errorf("the person's own login is renewed: %v, asked %d times", err, asked)
		}
		if now, err := os.ReadFile(own); err != nil || string(now) != its {
			t.Errorf("the person's own login is now %s, %v", now, err)
		}
		held, err := lockAccountImportTransaction(t.Context(), store.StoreDir())
		if err != nil {
			t.Fatal(err)
		}
		for _, account := range ref.All() {
			if account.AuthMode != accounts.AuthModeOAuth {
				continue
			}
			asked = 0
			short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			_, _ = ref.Refresh(short, account)
			cancel()
			if asked != 0 {
				t.Errorf("%s is renewed beside an import", account.ID)
			}
		}
		if err := held.Close(); err != nil {
			t.Fatal(err)
		}
		ref = open()
		for _, account := range ref.All() {
			asked = 0
			if _, err := ref.Refresh(t.Context(), account); account.AuthMode == accounts.AuthModeOAuth && asked == 0 {
				t.Errorf("%s is not renewed after it either: %v", account.ID, err)
			}
		}
	}
}

// grokLogin is one that has ended, as Grok's own CLI writes it.
const grokLogin = `{"access_token":"old","refresh_token":"old","expires_at":1}`

// A login that can't be read takes nobody else with it: neither the others of its source nor another source.
func TestLoadAccountRefAccountsKeepsPartialResultsFromOneSource(t *testing.T) {
	loaded, err := loadAccountRefAccounts(accounts.CodexStore{Dir: t.TempDir()}, agentclaude.Store{Dir: t.TempDir()}, []OAuthAccountSource{
		&stubOAuthSource{provider: accounts.ProviderKimi, listErr: errors.New("one managed profile is unreadable"),
			listed: []accounts.Account{{ID: "kimi-subscription:healthy", Provider: accounts.ProviderKimi}}},
		&stubOAuthSource{provider: accounts.ProviderGrok, listErr: errors.New("unreadable credential")},
		&stubOAuthSource{provider: accounts.ProviderZAI, listed: []accounts.Account{{ID: "healthy", Provider: accounts.ProviderZAI}}},
	})
	if err != nil || len(loaded) != 2 || loaded[0].ID != "kimi-subscription:healthy" || loaded[1].ID != "healthy" {
		t.Fatalf("loaded %+v (err %v), want the two that can be read", loaded, err)
	}
}

// A login that cannot be renewed any more sends its turn to another account, and the chat goes with it once that one has answered: not on
// a failure, nor on a stream that says that it failed or breaks off. A network that is away is no verdict on a login.
func TestATurnWhoseLoginCannotBeRenewed(t *testing.T) {
	const kimi, grok, codex = accounts.ProviderKimi, accounts.ProviderGrok, accounts.ProviderCodex
	ended, away := errors.New("OAuth refresh failed: invalid_grant"), error(context.DeadlineExceeded)
	const stream = "text/event-stream"
	for _, row := range []struct {
		name        string
		provider    accounts.Provider
		method      string // GET for a request that is not sent twice
		first, next error  // what the renewals of the two say
		limited     bool   // the other account is at its limit
		full        bool   // the disk takes nothing
		status      int    // the provider's answer
		kind, body  string
		want        int
		renewed     string
		moves       bool
	}{
		{name: "Kimi", provider: kimi, first: ended, status: 200, want: 200, renewed: "first second", moves: true},
		{name: "Grok", provider: grok, first: ended, status: 200, want: 200, renewed: "first second", moves: true},
		{name: "Codex", provider: codex, first: ended, status: 200, want: 200, renewed: "first second", moves: true},
		{name: "the other one fails", provider: kimi, first: ended, status: 503, want: 503, renewed: "first second"},
		{name: "a request that is not sent twice", provider: kimi, method: "GET", first: ended, status: 200, want: 200, renewed: "first second", moves: true},
		{name: "a request that is not sent twice, and fails", provider: kimi, method: "GET", first: ended, status: 503, want: 503, renewed: "first second"},
		{name: "a stream that ends well", provider: kimi, method: "GET", first: ended, status: 200, kind: stream, body: "data: {\"type\":\"response.completed\"}\n\n", want: 200, renewed: "first second", moves: true},
		{name: "a stream that says that it failed", provider: kimi, method: "GET", first: ended, status: 200, kind: stream, body: "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\"}}}\n\n", want: 200, renewed: "first second"},
		{name: "a stream that breaks off", provider: kimi, method: "GET", first: ended, status: 200, kind: stream, body: "data: {\"type\":\"response.in_progress\"}\n\n", want: 200, renewed: "first second"},
		{name: "the move cannot be written down", provider: kimi, first: ended, full: true, status: 200, want: 200, renewed: "first second"},
		{name: "the network is away", provider: kimi, first: away, want: 502, renewed: "first"},
		{name: "the network is away for the other one", provider: kimi, first: ended, next: away, want: 502, renewed: "first second"},
		{name: "the other one is at its limit", provider: codex, first: ended, limited: true, want: 503, renewed: "first"},
	} {
		t.Run(row.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "sessions.json")
			sessions, err := session.NewStore(file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sessions.Put(string(row.provider), "chat", "first", ""); err != nil {
				t.Fatal(err)
			}
			if row.full {
				if err := errors.Join(os.Remove(file), os.Mkdir(file, 0o700)); err != nil {
					t.Fatal(err)
				}
			}
			scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
			if row.provider == codex { // what was read last of the other one says that nothing is left there, which is old and no reason to give up
				scheduler.Set(selectacct.NewScheduler([]selectacct.Score{{AccountID: "first", Provider: codex, Headroom: 1, ShortHeadroom: 1}, {AccountID: "second", Provider: codex}}))
			}
			if row.limited {
				scheduler.MarkAccountUnavailableUntil(row.provider, "second", time.Now().Add(time.Hour))
			}
			var renewed, served []string
			at := mustParseURL(t, "https://provider.test")
			handler := Server{
				Accounts: []accounts.Account{login("first", row.provider), login("second", row.provider)}, Sessions: sessions, SchedulerRef: scheduler, MaxBodyBytes: 1024,
				ProviderUpstreams: providers.Set{"kimi": at, "grok-subscription": at}, CodexUpstream: at,
				RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
					renewed = append(renewed, account.ID)
					return account, map[string]error{"first": row.first, "second": row.next}[account.ID]
				},
				Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					served = append(served, r.Header.Get("Authorization"))
					return &http.Response{StatusCode: row.status, Header: http.Header{"Content-Type": {cmp.Or(row.kind, "application/json")}}, Body: io.NopCloser(strings.NewReader(cmp.Or(row.body, `{}`))), Request: r}, nil
				}),
			}.Handler()
			ask := func(chat string) *httptest.ResponseRecorder {
				renewed, served = nil, nil
				path := map[accounts.Provider]string{kimi: "/kimi/v1/messages", grok: "/grok/chat/completions", codex: "/v1/responses"}[row.provider]
				r := requestFromHere(http.MethodPost, path, strings.NewReader(`{"model":"a-model","messages":[]}`))
				if row.method == http.MethodGet {
					r = requestFromHere(http.MethodGet, "/kimi/models", nil)
				}
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Subrouter-Agent", string(row.provider))
				r.Header.Set("X-Subrouter-Session", chat)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}
			w := ask("chat")
			if got := slices.Compact(renewed); w.Code != row.want || strings.Join(got, " ") != row.renewed || len(served) > 0 && (served[0] != "Bearer token-second" || row.status == 200 && w.Body.String() != cmp.Or(row.body, `{}`)) || (len(served) > 0) != (row.status != 0) {
				t.Errorf("%d %s, after renewals of %v, by %v; want %d after %s", w.Code, w.Body, got, served, row.want, row.renewed)
			}
			want := map[bool]string{false: "first", true: "second"}[row.moves]
			if chat, _ := sessions.Get(string(row.provider), "chat"); chat.AccountID != want {
				t.Errorf("the chat is on %s, want %s", chat.AccountID, want)
			}
			if row.moves && row.provider != codex {
				if ask("a new chat"); slices.Contains(renewed, "first") {
					t.Error("the next chat is given the dead login again")
				}
			}
		})
	}
}

// The states of all accounts are read some at a time, whatever kind they are of, and by one hour for all of them: a pool of two dozen
// opened as many connections at once from a small box, and a page that hung held up each batch anew.
func TestThePageIsReadSomeAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		now, most, until := 0, 0, map[time.Time]bool{}
		probe := func(ctx context.Context) {
			mu.Lock()
			now++
			most = max(most, now)
			deadline, _ := ctx.Deadline()
			until[deadline] = true
			mu.Unlock()
			time.Sleep(time.Second)
			mu.Lock()
			now--
			mu.Unlock()
		}
		store, source := accounts.CodexStore{Dir: t.TempDir()}, &slowSource{probe: probe}
		for i := range 3 {
			if _, _, err := store.AddProviderAPIKey(accounts.ProviderOpenRouter, fmt.Sprint("key-", i), fmt.Sprint("secret-", i)); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 2 * accountFetchConcurrency {
			source.listed = append(source.listed, login(fmt.Sprint("kimi-subscription:", i), accounts.ProviderKimi))
		}
		ref := NewAccountRef(store, nil, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			probe(r.Context())
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		})})
		ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
		ref.providerUpstreams = providers.Set{"openrouter": mustParseURL(t, "https://openrouter.test/api/v1")}
		ref.oauthSources = []OAuthAccountSource{source}
		if rows := ref.usageStatusesLive(t.Context()); len(rows) != 3+len(source.listed) || most != accountFetchConcurrency || len(until) != 1 || until[time.Time{}] {
			t.Errorf("%d rows, %d read at once, want %d; they end at %v, want one time", len(rows), most, accountFetchConcurrency, until)
		}
	})
}

type slowSource struct {
	stubOAuthSource
	probe func(context.Context)
}

func (s *slowSource) Provider() accounts.Provider { return accounts.ProviderKimi }

func (s *slowSource) RefreshAccount(ctx context.Context, _ *http.Client, account accounts.Account) (accounts.Account, error) {
	s.probe(ctx)
	return account, nil
}

// The usage of a login is read from its own vendor or not at all: its token never goes to OpenAI's page, where a login of no known
// kind used to be asked for.
func TestFetchUsageWindowsCachedUsesMatchingOAuthUsageSource(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		t.Errorf("a token was sent to %s", request.URL)
		return nil, errors.New("unexpected request")
	})}
	kimi := accounts.Account{ID: "kimi-subscription:work", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "access"}
	grok := accounts.Account{ID: "grok-subscription", Provider: accounts.ProviderGrok, AuthMode: accounts.AuthModeOAuth, Token: "grok-access-token"}
	read := func(account accounts.Account, source OAuthAccountSource) ([]accounts.UsageWindow, bool, error) {
		ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{account}, nil)
		ref.oauthSources = []OAuthAccountSource{source}
		return ref.FetchUsageWindowsCached(t.Context(), client, account)
	}
	windows, fresh, err := read(kimi, &stubOAuthUsageSource{stubOAuthSource: stubOAuthSource{provider: accounts.ProviderKimi},
		windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 37, LimitWindowSeconds: 18000}}})
	if err != nil || !fresh || len(windows) != 1 || windows[0].UsedPercent != 37 {
		t.Errorf("windows=%+v fresh=%v err=%v, want what Kimi's own page says", windows, fresh, err)
	}
	if windows, _, err := read(grok, &stubOAuthSource{provider: accounts.ProviderGrok}); err == nil || !strings.Contains(err.Error(), "usage unavailable") {
		t.Errorf("a login whose vendor has no page: windows=%+v err=%v", windows, err)
	}
	if windows, err := fetchAccountUsageWindowsLive(t.Context(), client, grok); err == nil || !strings.Contains(err.Error(), "usage unavailable") {
		t.Errorf("a login without a source: windows=%+v err=%v", windows, err)
	}
}

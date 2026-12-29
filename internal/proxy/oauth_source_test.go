package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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

type stubOAuthUsageSource struct {
	stubOAuthSource
	plan     string
	windows  []accounts.UsageWindow
	usageErr error
}

type sharedStatusProbeGate struct {
	mu      sync.Mutex
	current int
	maximum int
	until   map[time.Time]bool // the deadlines of those who came
	entered chan struct{}
	release chan struct{}
}

func (g *sharedStatusProbeGate) run(ctx context.Context) error {
	g.mu.Lock()
	g.current++
	if g.current > g.maximum {
		g.maximum = g.current
	}
	deadline, _ := ctx.Deadline()
	g.until[deadline] = true
	g.mu.Unlock()
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-ctx.Done():
		g.mu.Lock()
		g.current--
		g.mu.Unlock()
		return ctx.Err()
	}
	g.mu.Lock()
	g.current--
	g.mu.Unlock()
	return nil
}

func (g *sharedStatusProbeGate) max() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.maximum
}

type mixedOAuthStatusSource struct {
	gate     *sharedStatusProbeGate
	accounts []accounts.Account
}

func (s *mixedOAuthStatusSource) Provider() accounts.Provider { return accounts.ProviderKimi }

func (s *mixedOAuthStatusSource) ListAccounts(context.Context) ([]accounts.Account, error) {
	return s.accounts, nil
}

func (s *mixedOAuthStatusSource) RefreshAccount(ctx context.Context, _ *http.Client, account accounts.Account) (accounts.Account, error) {
	return account, s.gate.run(ctx)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func (s *stubOAuthUsageSource) FetchUsage(_ context.Context, _ *http.Client, _ accounts.Account) (string, []accounts.UsageWindow, error) {
	return s.plan, s.windows, s.usageErr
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

func TestUsageStatusesIncludesAuthOnlyOAuthSource(t *testing.T) {
	account := accounts.Account{
		ID: "grok-subscription", Provider: accounts.ProviderGrok,
		AuthMode: accounts.AuthModeOAuth, Token: "access", Label: "Grok subscription",
	}
	source := &stubOAuthSource{
		provider: accounts.ProviderGrok,
		listed:   []accounts.Account{account},
		refreshed: accounts.Account{
			ID: "grok-subscription", Provider: accounts.ProviderGrok,
			AuthMode: accounts.AuthModeOAuth, Token: "fresh", Label: "Grok subscription",
		},
	}
	ref := &AccountRef{
		accounts:     []accounts.Account{account},
		store:        accounts.CodexStore{Dir: t.TempDir()},
		claudeStore:  agentclaude.Store{Dir: t.TempDir()},
		oauthSources: []OAuthAccountSource{source},
		client:       http.DefaultClient,
	}
	statuses := ref.UsageStatuses(t.Context())
	if len(statuses) != 1 {
		t.Fatalf("got %d statuses, want one Grok auth-only status: %+v", len(statuses), statuses)
	}
	got := statuses[0]
	if got.Provider != accounts.ProviderGrok || got.AuthMode != accounts.AuthModeOAuth || !got.AuthChecked || !got.AuthValid {
		t.Fatalf("Grok auth status = %+v", got)
	}
	if got.PlanType != "subscription" || len(got.Windows) != 0 || got.UsageFresh {
		t.Fatalf("Grok quota fields should be honest auth-only data: %+v", got)
	}
	if source.refreshCalls != 1 {
		t.Fatalf("source saw %d refreshes, want one auth check", source.refreshCalls)
	}
}

func TestOpenAccountRefConfiguresKimiRefreshTransaction(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	kimiStore := agentkimi.Store{Path: t.TempDir() + "/kimi.json", ManagedDir: t.TempDir()}
	ref, err := OpenAccountRefWithSources(t.Context(), store, agentclaude.Store{Dir: t.TempDir()}, http.DefaultClient, []OAuthAccountSource{kimiStore})
	if err != nil {
		t.Fatal(err)
	}
	if ref.kimiStore().RefreshTransaction == nil {
		t.Fatal("Kimi source refresh is not coordinated with account add/remove transactions")
	}
}

func TestOpenAccountRefForcesSuppliedKimiStoresToManagedOnly(t *testing.T) {
	for _, pointer := range []bool{false, true} {
		name := "value"
		if pointer {
			name = "pointer"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			cliPath := filepath.Join(root, "credentials", "kimi-code.json")
			if err := os.MkdirAll(filepath.Dir(cliPath), 0o700); err != nil {
				t.Fatal(err)
			}
			before := []byte(`{"access_token":"interactive","refresh_token":"interactive-refresh","expires_at":1}`)
			if err := os.WriteFile(cliPath, before, 0o600); err != nil {
				t.Fatal(err)
			}
			kimiStore := agentkimi.Store{Path: cliPath, ManagedDir: filepath.Join(root, "managed")}
			managed, err := kimiStore.SaveManagedCredential("work", agentkimi.CredentialInfo{
				AccessToken: "managed", RefreshToken: "managed-refresh", ExpiresAt: time.Now().Add(time.Hour),
				OAuthDeviceID: "managed-device",
			})
			if err != nil {
				t.Fatal(err)
			}
			var source OAuthAccountSource = kimiStore
			if pointer {
				source = &kimiStore
			}
			codexStore := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
			ref, err := OpenAccountRefWithSources(t.Context(), codexStore, agentclaude.Store{Dir: filepath.Join(root, "claude")}, http.DefaultClient, []OAuthAccountSource{source})
			if err != nil {
				t.Fatal(err)
			}
			all := ref.All()
			if len(all) != 1 || all[0].ID != managed.ID {
				t.Fatalf("serving snapshot = %+v, want only managed Kimi account %q", all, managed.ID)
			}
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
			defer server.Close()
			configured := ref.kimiStore()
			_, err = configured.RefreshAccount(t.Context(), server.Client(), accounts.Account{
				ID: "kimi-code", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth,
			})
			if err == nil {
				t.Fatalf("interactive refresh error = %v", err)
			}
			if requests != 0 {
				t.Fatalf("interactive refresh made %d HTTP request(s)", requests)
			}
			after, err := os.ReadFile(cliPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, before) {
				t.Fatal("serving AccountRef changed interactive Kimi credential bytes")
			}
		})
	}
}

func TestOpenAccountRefConfiguresGrokRefreshTransaction(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	grokStore := agentgrok.Store{Path: filepath.Join(t.TempDir(), "grok.json")}
	ref, err := OpenAccountRefWithSources(t.Context(), store, agentclaude.Store{Dir: t.TempDir()}, http.DefaultClient, []OAuthAccountSource{grokStore})
	if err != nil {
		t.Fatal(err)
	}
	configured, ok := ref.oauthSources[0].(agentgrok.Store)
	if !ok || configured.RefreshTransaction == nil {
		t.Fatal("Grok source refresh is not coordinated with account add/remove transactions")
	}
}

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

func TestKimiManagedAndAPIKeyAccountsUseDisjointIDs(t *testing.T) {
	codexStore := accounts.CodexStore{Dir: t.TempDir()}
	apiKey, _, err := codexStore.AddAPIKeyForProvider("work", "test-kimi-key", accounts.ProviderKimi)
	if err != nil {
		t.Fatal(err)
	}
	kimiStore := agentkimi.Store{Path: filepath.Join(t.TempDir(), "unused-cli.json"), ManagedDir: t.TempDir()}
	managed, err := kimiStore.SaveManagedCredential("work", agentkimi.CredentialInfo{
		AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour), OAuthDeviceID: "authorized-device",
	})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := loadAccountRefAccounts(codexStore, agentclaude.Store{Dir: t.TempDir()}, []OAuthAccountSource{kimiStore})
	if err != nil {
		t.Fatal(err)
	}
	if apiKey.Email == managed.ID {
		t.Fatalf("Kimi API key and managed OAuth account collided at %q", managed.ID)
	}
	want := map[string]bool{apiKey.Email: false, managed.ID: false}
	for _, acct := range loaded {
		if _, ok := want[acct.ID]; ok {
			want[acct.ID] = true
		}
	}
	for id, found := range want {
		if !found {
			t.Fatalf("loaded accounts missing %q: %+v", id, loaded)
		}
	}
}

func TestALoginThatEndedSendsItsTurnToAnother(t *testing.T) {
	for _, provider := range []accounts.Provider{accounts.ProviderKimi, accounts.ProviderGrok} {
		sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
		if err != nil {
			t.Fatal(err)
		}
		dead := accounts.Account{ID: string(provider) + "-subscription:dead", Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
		healthy := accounts.Account{ID: string(provider) + "-subscription:healthy", Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "fresh"}
		server := Server{
			Accounts:     []accounts.Account{dead, healthy},
			Sessions:     sessions,
			SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		}
		var refreshed []string
		server.RefreshAccountFn = func(_ context.Context, acct accounts.Account) (accounts.Account, error) {
			refreshed = append(refreshed, acct.ID)
			if acct.ID == dead.ID {
				return acct, errors.New("OAuth refresh failed: invalid_grant")
			}
			return acct, nil
		}
		request, err := http.NewRequest(http.MethodPost, "https://subrouter.test/v1/chat/completions", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		server = server.normalized()
		got, pending, err := server.refreshSelectedAccount(context.Background(), provider, string(provider), "session-1", "", request, dead)
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != healthy.ID || len(refreshed) != 2 || refreshed[0] != dead.ID || refreshed[1] != healthy.ID {
			t.Fatalf("%s refresh failover got=%q refreshed=%v", provider, got.ID, refreshed)
		}
		if !pending {
			t.Fatal("the refreshed alternate should remain provisional until upstream success")
		}
		if !server.SchedulerRef.Get().Exhausted(provider, dead.ID) {
			t.Fatal("terminal refresh failure was not marked exhausted")
		}
		if assignment, ok := sessions.Get(string(provider), "session-1"); ok {
			t.Fatalf("pre-request refresh committed the provisional alternate: %+v", assignment)
		}
	}
}

func TestRefreshSelectedCodexAccountFailsOverWhenAlternateScoreIsStale(t *testing.T) {
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	dead := accounts.Account{ID: "dead@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
	healthy := accounts.Account{ID: "healthy@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fresh"}
	server := Server{
		Accounts: []accounts.Account{dead, healthy},
		Sessions: sessions,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: dead.ID, Provider: accounts.ProviderCodex, Headroom: 0, ShortHeadroom: 0},
			{AccountID: healthy.ID, Provider: accounts.ProviderCodex, Headroom: 0, ShortHeadroom: 0},
		})),
	}
	var refreshed []string
	server.RefreshAccountFn = func(_ context.Context, acct accounts.Account) (accounts.Account, error) {
		refreshed = append(refreshed, acct.ID)
		if acct.ID == dead.ID {
			return acct, errors.New("Codex OAuth refresh failed: invalid_grant")
		}
		return acct, nil
	}
	request, err := http.NewRequest(http.MethodPost, "https://subrouter.test/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}

	got, pending, err := server.refreshSelectedAccount(context.Background(), accounts.ProviderCodex, "codex", "session-1", "", request, dead)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != healthy.ID || len(refreshed) != 2 || refreshed[0] != dead.ID || refreshed[1] != healthy.ID {
		t.Fatalf("Codex refresh failover got=%q refreshed=%v", got.ID, refreshed)
	}
	if !pending {
		t.Fatal("the refreshed Codex alternate should remain provisional until upstream success")
	}
	if !server.SchedulerRef.Get().Exhausted(accounts.ProviderCodex, dead.ID) {
		t.Fatal("terminal Codex refresh failure was not marked exhausted")
	}
	if assignment, ok := sessions.Get("codex", "session-1"); ok {
		t.Fatalf("pre-request refresh committed the provisional Codex alternate: %+v", assignment)
	}
}

func TestRefreshSelectedCodexAccountSkipsExplicitlyUnavailableAlternate(t *testing.T) {
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	dead := accounts.Account{ID: "dead@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
	blocked := accounts.Account{ID: "blocked@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "blocked"}
	server := Server{
		Accounts: []accounts.Account{dead, blocked},
		Sessions: sessions,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: dead.ID, Provider: accounts.ProviderCodex, Headroom: 0, ShortHeadroom: 0},
			{AccountID: blocked.ID, Provider: accounts.ProviderCodex, Headroom: 0, ShortHeadroom: 0},
		})),
	}
	server.SchedulerRef.MarkAccountUnavailableUntil(accounts.ProviderCodex, blocked.ID, time.Now().Add(time.Hour))
	var refreshed []string
	server.RefreshAccountFn = func(_ context.Context, acct accounts.Account) (accounts.Account, error) {
		refreshed = append(refreshed, acct.ID)
		return acct, errors.New("Codex OAuth refresh failed: invalid_grant")
	}
	request, err := http.NewRequest(http.MethodPost, "https://subrouter.test/v1/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = server.refreshSelectedAccount(context.Background(), accounts.ProviderCodex, "codex", "session-2", "", request, dead)
	if err == nil {
		t.Fatal("refresh should fail when every alternate is explicitly unavailable")
	}
	if len(refreshed) != 1 || refreshed[0] != dead.ID {
		t.Fatalf("explicitly unavailable alternate was retried: %v", refreshed)
	}
}

func TestRefreshSelectedKimiAccountDoesNotFailOverOnTransientError(t *testing.T) {
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	selected := accounts.Account{ID: "kimi-subscription:selected", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
	server := Server{
		Accounts: []accounts.Account{
			selected,
			{ID: "kimi-subscription:other", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "fresh"},
		},
		Sessions:     sessions,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
	}
	refreshes := 0
	server.RefreshAccountFn = func(_ context.Context, acct accounts.Account) (accounts.Account, error) {
		refreshes++
		return acct, context.DeadlineExceeded
	}
	request, err := http.NewRequest(http.MethodPost, "https://subrouter.test/v1/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}

	got, pending, err := server.refreshSelectedAccount(context.Background(), accounts.ProviderKimi, "kimi", "session-1", "", request, selected)
	if !errors.Is(err, context.DeadlineExceeded) || got.ID != selected.ID || pending || refreshes != 1 {
		t.Fatalf("transient Kimi refresh got=%q refreshes=%d err=%v", got.ID, refreshes, err)
	}
	if server.SchedulerRef.Get().Exhausted(accounts.ProviderKimi, selected.ID) {
		t.Fatal("transient Kimi refresh failure marked the account exhausted")
	}
}

func TestRefreshSelectedKimiAccountKeepsStickyAssignmentWhenAlternateRefreshFails(t *testing.T) {
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	dead := accounts.Account{ID: "kimi-subscription:dead", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
	alternate := accounts.Account{ID: "kimi-subscription:alternate", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "also-stale"}
	if _, err := sessions.Put("kimi", "session-1", dead.ID, ""); err != nil {
		t.Fatal(err)
	}
	server := Server{
		Accounts:     []accounts.Account{dead, alternate},
		Sessions:     sessions,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		RefreshAccountFn: func(_ context.Context, acct accounts.Account) (accounts.Account, error) {
			if acct.ID == dead.ID {
				return acct, errors.New("Kimi OAuth refresh failed: invalid_grant")
			}
			return acct, context.DeadlineExceeded
		},
	}
	request, err := http.NewRequest(http.MethodPost, "https://subrouter.test/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}

	got, pending, err := server.refreshSelectedAccount(context.Background(), accounts.ProviderKimi, "kimi", "session-1", "", request, dead)
	if !errors.Is(err, context.DeadlineExceeded) || got.ID != alternate.ID || pending {
		t.Fatalf("failed alternate refresh got=%q pending=%v err=%v", got.ID, pending, err)
	}
	assignment, ok := sessions.Get("kimi", "session-1")
	if !ok || assignment.AccountID != dead.ID {
		t.Fatalf("failed alternate refresh changed sticky assignment: %+v", assignment)
	}
}

func TestHandlerCommitsRefreshFailoverOnlyAfterUpstreamSuccess(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		status     int
		wantCommit bool
	}{
		{name: "non replayable success", method: http.MethodGet, path: "/kimi/models", status: http.StatusOK, wantCommit: true},
		{name: "non replayable failure", method: http.MethodGet, path: "/kimi/models", status: http.StatusServiceUnavailable},
		{name: "replayable success", method: http.MethodPost, path: "/kimi/v1/messages", status: http.StatusOK, wantCommit: true},
		{name: "replayable failure", method: http.MethodPost, path: "/kimi/v1/messages", status: http.StatusServiceUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dead := accounts.Account{ID: "kimi-subscription:dead", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
			healthy := accounts.Account{ID: "kimi-subscription:healthy", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "fresh"}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != "Bearer fresh" {
					t.Errorf("upstream Authorization = %q, want refreshed alternate", request.Header.Get("Authorization"))
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, `{}`)
			}))
			defer upstream.Close()

			sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			const sessionID = "refresh-success-boundary"
			if _, err := sessions.Put("kimi", sessionID, dead.ID, ""); err != nil {
				t.Fatal(err)
			}
			server := Server{
				Accounts:          []accounts.Account{dead, healthy},
				Sessions:          sessions,
				SchedulerRef:      selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
				ProviderUpstreams: providers.Set{"kimi": mustParseURL(t, upstream.URL+"/coding/v1")},
				MaxBodyBytes:      1024,
				RefreshAccountFn: func(_ context.Context, acct accounts.Account) (accounts.Account, error) {
					if acct.ID == dead.ID {
						return acct, errors.New("Kimi OAuth refresh failed: invalid_grant")
					}
					return acct, nil
				},
			}
			var body io.Reader
			if test.method == http.MethodPost {
				body = strings.NewReader(`{"model":"kimi-for-coding","messages":[]}`)
			}
			request := requestFromHere(test.method, test.path, body)
			request.Header.Set("X-Subrouter-Agent", "kimi")
			request.Header.Set("X-Subrouter-Session", sessionID)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
			assignment, ok := sessions.Get("kimi", sessionID)
			if !ok {
				t.Fatal("sticky assignment disappeared")
			}
			want := dead.ID
			if test.wantCommit {
				want = healthy.ID
			}
			if assignment.AccountID != want {
				t.Fatalf("sticky assignment = %q, want %q", assignment.AccountID, want)
			}
		})
	}
}

func TestNonReplayableStreamingRefreshFailoverWaitsForTerminalSuccess(t *testing.T) {
	for _, test := range []struct {
		name       string
		stream     string
		wantCommit bool
	}{
		{name: "completed", stream: "data: {\"type\":\"response.completed\"}\n\n", wantCommit: true},
		{name: "failed", stream: "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\"}}}\n\n"},
		{name: "clean eof without terminal marker", stream: "data: {\"type\":\"response.in_progress\"}\n\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dead := accounts.Account{ID: "kimi-subscription:dead", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
			healthy := accounts.Account{ID: "kimi-subscription:healthy", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "fresh"}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != "Bearer fresh" {
					t.Errorf("Authorization = %q, want refreshed alternate", request.Header.Get("Authorization"))
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, test.stream)
			}))
			defer upstream.Close()
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			const sessionID = "non-replayable-stream"
			if _, err := store.Put("kimi", sessionID, dead.ID, ""); err != nil {
				t.Fatal(err)
			}
			server := Server{
				Accounts: []accounts.Account{dead, healthy}, Sessions: store,
				SchedulerRef:      selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
				ProviderUpstreams: providers.Set{"kimi": mustParseURL(t, upstream.URL+"/coding/v1")}, MaxBodyBytes: 1024,
				RefreshAccountFn: func(_ context.Context, acct accounts.Account) (accounts.Account, error) {
					if acct.ID == dead.ID {
						return acct, errors.New("Kimi OAuth refresh failed: invalid_grant")
					}
					return acct, nil
				},
			}
			request := requestFromHere(http.MethodGet, "/kimi/models", nil)
			request.Header.Set("X-Subrouter-Agent", "kimi")
			request.Header.Set("X-Subrouter-Session", sessionID)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", response.Code)
			}
			assignment, ok := store.Get("kimi", sessionID)
			if !ok {
				t.Fatal("sticky assignment disappeared")
			}
			want := dead.ID
			if test.wantCommit {
				want = healthy.ID
			}
			if assignment.AccountID != want {
				t.Fatalf("sticky assignment = %q, want %q", assignment.AccountID, want)
			}
		})
	}
}

func TestReplayableRefreshFailoverRejectsSuccessWhenStickyAssignmentCannotPersist(t *testing.T) {
	dead := accounts.Account{ID: "kimi-subscription:dead", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "stale"}
	healthy := accounts.Account{ID: "kimi-subscription:healthy", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "fresh"}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer fresh" {
			t.Errorf("Authorization = %q, want refreshed alternate", request.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer upstream.Close()
	tempDir := t.TempDir()
	storePath := filepath.Join(tempDir, "sessions.json")
	sessions, err := session.NewStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "refresh-persistence-failure"
	if _, err := sessions.Put("kimi", sessionID, dead.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(storePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(storePath, 0o700); err != nil {
		t.Fatal(err)
	}
	server := Server{
		Accounts:          []accounts.Account{dead, healthy},
		Sessions:          sessions,
		SchedulerRef:      selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		ProviderUpstreams: providers.Set{"kimi": mustParseURL(t, upstream.URL+"/coding/v1")},
		MaxBodyBytes:      1024,
		RefreshAccountFn: func(_ context.Context, acct accounts.Account) (accounts.Account, error) {
			if acct.ID == dead.ID {
				return acct, errors.New("Kimi OAuth refresh failed: invalid_grant")
			}
			return acct, nil
		},
	}
	request := requestFromHere(http.MethodPost, "/kimi/v1/messages", strings.NewReader(`{"model":"kimi-for-coding","messages":[]}`))
	request.Header.Set("X-Subrouter-Agent", "kimi")
	request.Header.Set("X-Subrouter-Session", sessionID)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != `{}` {
		t.Fatalf("response status=%d body=%q, want progressive body delivery before EOF persistence failure", response.Code, response.Body.String())
	}
	assignment, ok := sessions.Get("kimi", sessionID)
	if !ok || assignment.AccountID != dead.ID {
		t.Fatalf("failed persistence changed sticky assignment: %+v", assignment)
	}
}

func TestUsageStatusesIncludesOAuthUsageSources(t *testing.T) {
	acct := accounts.Account{ID: "kimi-code", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Label: "work", Token: "access", Source: "credential file"}
	source := &stubOAuthUsageSource{
		stubOAuthSource: stubOAuthSource{provider: accounts.ProviderKimi, listed: []accounts.Account{acct}, refreshed: acct},
		plan:            "subscription",
		windows:         []accounts.UsageWindow{{Name: "5h", UsedPercent: 25, LimitWindowSeconds: int64((5 * time.Hour) / time.Second)}},
	}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, http.DefaultClient)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	ref.oauthSources = []OAuthAccountSource{source}

	statuses := ref.UsageStatuses(context.Background())
	if len(statuses) != 1 {
		t.Fatalf("statuses = %+v, want one Kimi row", statuses)
	}
	got := statuses[0]
	if got.Provider != accounts.ProviderKimi || got.ID != "kimi-code" || got.PlanType != "subscription" || got.AccountIdentity != "work" || !got.AuthValid || got.Active || !got.UsageFresh {
		t.Fatalf("status = %+v", got)
	}
	if len(got.Windows) != 1 || got.Windows[0].UsedPercent != 25 {
		t.Fatalf("windows = %+v", got.Windows)
	}
}

func TestUsageStatusesSharesOneConcurrencyBudgetAcrossKeyedAndOAuthSources(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	for i := 0; i < 3; i++ {
		if _, _, err := store.AddAPIKeyForProvider(
			"key-"+string(rune('a'+i)),
			"secret-"+string(rune('a'+i)),
			accounts.ProviderOpenRouter,
		); err != nil {
			t.Fatal(err)
		}
	}
	gate := &sharedStatusProbeGate{
		entered: make(chan struct{}, 16),
		release: make(chan struct{}),
		until:   map[time.Time]bool{},
	}
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if err := gate.run(request.Context()); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       http.NoBody,
			Request:    request,
		}, nil
	})
	oauthAccounts := make([]accounts.Account, 8)
	for i := range oauthAccounts {
		oauthAccounts[i] = accounts.Account{
			ID:       "kimi-subscription:" + string(rune('a'+i)),
			Provider: accounts.ProviderKimi,
			AuthMode: accounts.AuthModeOAuth,
		}
	}
	ref := NewAccountRef(store, nil, &http.Client{Transport: transport})
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	ref.providerUpstreams = providers.Set{"openrouter": mustParseURL(t, "https://openrouter.test/api/v1")}
	ref.oauthSources = []OAuthAccountSource{&mixedOAuthStatusSource{gate: gate, accounts: oauthAccounts}}

	result := make(chan []AccountUsageStatus, 1)
	go func() { result <- ref.usageStatusesLive(context.Background()) }()
	for range accountFetchConcurrency {
		select {
		case <-gate.entered:
		case <-time.After(time.Second):
			close(gate.release)
			t.Fatal("shared status sweep did not fill its concurrency budget")
		}
	}
	select {
	case <-gate.entered:
		close(gate.release)
		t.Fatal("keyed and OAuth probes exceeded the shared concurrency budget")
	case <-time.After(50 * time.Millisecond):
	}
	close(gate.release)
	select {
	case statuses := <-result:
		if len(statuses) != 11 {
			t.Fatalf("statuses = %d, want 11", len(statuses))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shared status sweep did not complete after release")
	}
	if maximum := gate.max(); maximum > accountFetchConcurrency {
		t.Fatalf("maximum concurrent status probes = %d, want <= %d", maximum, accountFetchConcurrency)
	}
	if len(gate.until) != 1 || gate.until[time.Time{}] {
		t.Fatalf("the probes end at %v, want all at one time", gate.until)
	}
}

func TestUsageStatusesKeepsKimiAPIKeyHealthWhenQuotaIsForbidden(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	stored, _, err := store.AddAPIKeyForProvider("work", "test-kimi-key", accounts.ProviderKimi)
	if err != nil {
		t.Fatal(err)
	}
	const kimiUpstream = "https://custom.kimi.test/coding/v1"
	var healthURL string
	var quotaRequested bool
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		status := http.StatusForbidden
		body := `{}`
		if strings.HasSuffix(request.URL.Path, "/models") {
			healthURL = request.URL.String()
			status = http.StatusOK
			body = `{"data":[]}`
		} else {
			quotaRequested = true
		}
		return &http.Response{
			StatusCode: status,
			Status:     http.StatusText(status),
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     make(http.Header),
			Request:    request,
		}, nil
	})}
	ref := NewAccountRef(store, nil, client)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	_ = (Server{AccountRef: ref, ProviderUpstreams: providers.Set{"kimi": mustParseURL(t, kimiUpstream)}}).Handler()

	statuses := ref.UsageStatuses(context.Background())
	if len(statuses) != 1 {
		t.Fatalf("statuses = %+v, want one Kimi API-key row", statuses)
	}
	got := statuses[0]
	if got.ID != stored.Email || got.ProviderHealth != "auth ok" || !got.AuthChecked || !got.AuthValid {
		t.Fatalf("Kimi inference-key health was lost with unavailable quota: %+v", got)
	}
	if got.QuotaUsageKnown || got.UsageFresh {
		t.Fatalf("forbidden quota was reported as live: %+v", got)
	}
	if healthURL != kimiUpstream+"/models" {
		t.Fatalf("Kimi health probe URL = %q, want configured upstream", healthURL)
	}
	if quotaRequested {
		t.Fatal("custom-upstream Kimi key was sent to the vendor quota endpoint")
	}
}

func TestUsageStatusesIncludesOpenRouterKeyQuota(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	stored, _, err := store.AddAPIKeyForProvider("primary", "test-openrouter-key", accounts.ProviderOpenRouter)
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v1/key" || request.Header.Get("Authorization") != "Bearer test-openrouter-key" {
			t.Errorf("unexpected OpenRouter probe path=%q auth=%q", request.URL.Path, request.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `{"data":{"limit":200,"limit_remaining":150,"limit_reset":"monthly"}}`)
	}))
	defer upstream.Close()

	ref := NewAccountRef(store, nil, upstream.Client())
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	_ = (Server{AccountRef: ref, ProviderUpstreams: providers.Set{"openrouter": mustParseURL(t, upstream.URL+"/api/v1")}}).Handler()
	statuses := ref.UsageStatuses(context.Background())
	if len(statuses) != 1 {
		t.Fatalf("statuses = %+v, want one OpenRouter row", statuses)
	}
	got := statuses[0]
	if got.ID != stored.Email || got.Provider != accounts.ProviderOpenRouter || got.ProviderHealth != "auth ok" || !got.AuthChecked || !got.AuthValid || got.QuotaStatus != "live" || !got.QuotaUsageKnown || !got.UsageFresh {
		t.Fatalf("OpenRouter status = %+v", got)
	}
	if len(got.Windows) != 1 || got.Windows[0].Name != "monthly" || got.Windows[0].UsedPercent != 25 {
		t.Fatalf("OpenRouter windows = %+v", got.Windows)
	}
	if got.Credits == nil || got.Credits.Balance != "150" {
		t.Fatalf("OpenRouter credits = %+v", got.Credits)
	}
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

func TestUsageStatusesReportsPartialSourceErrorAndHealthyAccount(t *testing.T) {
	acct := accounts.Account{ID: "kimi-subscription:healthy", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Label: "healthy", Token: "access"}
	source := &stubOAuthUsageSource{
		stubOAuthSource: stubOAuthSource{
			provider:  accounts.ProviderKimi,
			listed:    []accounts.Account{acct},
			listErr:   errors.New("managed profile kimi-subscription:broken is unreadable"),
			refreshed: acct,
		},
		plan: "subscription",
	}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, http.DefaultClient)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	ref.oauthSources = []OAuthAccountSource{source}

	statuses := ref.UsageStatuses(context.Background())
	if len(statuses) != 2 {
		t.Fatalf("statuses = %d, want one error plus one healthy account", len(statuses))
	}
	if statuses[0].Error == "" || statuses[0].ID != string(accounts.ProviderKimi) {
		t.Fatal("partial source error was not surfaced independently")
	}
	if statuses[1].ID != acct.ID || !statuses[1].AuthValid {
		t.Fatal("healthy account from partial source was not status-checked")
	}
}

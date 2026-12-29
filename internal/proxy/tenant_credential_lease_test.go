package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
)

func login(id string, provider accounts.Provider) accounts.Account {
	return accounts.Account{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "token-" + id}
}

func apiKey(id string, provider accounts.Provider) accounts.Account {
	return accounts.Account{ID: id, Provider: provider, AuthMode: accounts.AuthModeAPIKey, Token: "key-" + id}
}

// lender is a server that lends these accounts, and a client of another daemon that borrows from it.
func lender(t *testing.T, items ...accounts.Account) (*Server, *broker.Client) {
	t.Helper()
	server := lends(t, items...)
	return server, borrowerOf(t, server)
}

func lends(t *testing.T, items ...accounts.Account) *Server {
	t.Helper()
	var scores []selectacct.Score
	for _, item := range items {
		scores = append(scores, selectacct.Score{AccountID: item.ID, Provider: schedulerAccountProvider(item.Provider), Headroom: 1, ShortHeadroom: 1})
	}
	server := Server{
		Accounts: items, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil },
	}.normalized()
	return &server
}

func borrowerOf(t *testing.T, server *Server) *broker.Client {
	const key = "srt_0123456789abcdef0123456789abcdef"
	var loans loanBook
	return borrower(t, key, http.StripPrefix("/t/"+key, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_subrouter/leases" {
			loans.handleIssue(server, tenant.Tenant{ID: "team"}, w, r)
		} else {
			loans.handleReport(server, w, r)
		}
	})))
}

func borrower(t *testing.T, key string, lender http.Handler) *broker.Client {
	hosted := httptest.NewServer(lender)
	t.Cleanup(hosted.Close)
	client := broker.NewClient(broker.Config{
		Version: 1, BaseURL: broker.DefaultBaseURL, AccessToken: "cmux-access", RefreshToken: "cmux-refresh",
		TeamID: "team", CredentialSource: broker.CredentialSourceTeam, HostedURL: hosted.URL, TenantKey: key,
	})
	client.HTTPClient = hosted.Client()
	return client
}

// refusedLoan is when a borrower is told to come again, zero for not at all.
func refusedLoan(t *testing.T, err error) time.Duration {
	t.Helper()
	var refused *broker.HTTPStatusError
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("the loan ended with %v, want a 503", err)
	}
	seconds, _ := strconv.Atoi(refused.RetryAfter)
	return time.Duration(seconds) * time.Second
}

func TestALoanIsOfTheAccountThatATurnWouldGet(t *testing.T) {
	const codex, claude, opus = accounts.ProviderCodex, accounts.ProviderClaude, "claude-opus-4-8"
	out := func(provider accounts.Provider, id, model string, lasts time.Duration) func(*Server) {
		return func(s *Server) {
			s.SchedulerRef.MarkExhaustedUntil(provider, id, model, time.Now().Add(lasts))
		}
	}
	on := func(agent, id string) func(*Server) {
		return func(s *Server) {
			if _, err := s.Sessions.Put(agent, "chat", id, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The week of the login is spent for Opus. A key has no meter for that, which is not an empty one.
	opusSpent := func(s *Server) {
		s.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "login", Provider: claude, Headroom: 1, ShortHeadroom: 1, ModelScores: map[string]selectacct.Score{
				selectacct.ModelKey(models.Pool(opus)): {AccountID: "login", Provider: claude}}},
			{AccountID: "key", Provider: claude, Headroom: 1, ShortHeadroom: 1},
		}))
	}
	// The provider refused it for a moment, and the last reading of its usage says that nothing is left.
	spentOnce := func(s *Server) {
		s.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{{AccountID: "a", Provider: claude}}))
		s.SchedulerRef.MarkExhaustedUntil(claude, "a", "", time.Now().Add(20*time.Millisecond))
		time.Sleep(30 * time.Millisecond)
	}
	renews := func(id string, answer func(*Server, accounts.Account) (accounts.Account, error)) func(*Server) {
		return func(s *Server) {
			s.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
				if account.ID == id {
					return answer(s, account)
				}
				return account, nil
			}
		}
	}
	two := func(provider accounts.Provider) []accounts.Account {
		return []accounts.Account{login("a", provider), login("b", provider)}
	}
	mixed := []accounts.Account{login("login", claude), apiKey("key", claude)}
	plan := []accounts.Account{apiKey("a", accounts.ProviderQwenToken), apiKey("b", accounts.ProviderQwenToken)}

	for _, row := range []struct {
		name  string
		has   []accounts.Account
		given []func(*Server)
		ask   broker.LeaseRequest
		want  string        // the account, or none
		again time.Duration // when to come again if there is none
	}{
		{name: "a wish", has: two(codex), ask: broker.LeaseRequest{Provider: codex, PreferAccountID: "b"}, want: "b"},
		{name: "a wish for a spent account", has: two(codex), given: []func(*Server){out(codex, "a", "gpt-5", time.Hour)},
			ask: broker.LeaseRequest{Provider: codex, PreferAccountID: "a", Model: "gpt-5"}, want: "b"},
		{name: "a chat stays", has: two(claude), given: []func(*Server){on("claude", "b")},
			ask: broker.LeaseRequest{Provider: claude, PreferAccountID: "a", Model: opus}, want: "b"},
		{name: "a chat leaves a spent account", has: two(claude), given: []func(*Server){on("claude", "a"), out(claude, "a", "", time.Hour)},
			ask: broker.LeaseRequest{Provider: claude, Model: opus}, want: "b"},
		{name: "a pin", has: two(claude), given: []func(*Server){on("claude", "b")},
			ask: broker.LeaseRequest{Provider: claude, ForceAccountID: "a", Model: opus}, want: "a"},
		{name: "a pin on a spent account", has: two(claude), given: []func(*Server){out(claude, "a", "", time.Hour)},
			ask: broker.LeaseRequest{Provider: claude, ForceAccountID: "a", Model: opus}, again: time.Hour},
		{name: "all are out", has: two(codex), given: []func(*Server){out(codex, "a", "", time.Hour), out(codex, "b", "gpt-5", 20*time.Minute)},
			ask: broker.LeaseRequest{Provider: codex, Model: "gpt-5"}, again: 20 * time.Minute},
		{name: "the only one is out of service", has: two(claude)[:1], given: []func(*Server){func(s *Server) {
			s.SchedulerRef.MarkAccountUnavailableUntil(claude, "a", time.Now().Add(2*time.Hour))
		}}, ask: broker.LeaseRequest{Provider: claude, Model: opus}, again: 2 * time.Hour},
		{name: "a key after the logins", has: mixed, given: []func(*Server){opusSpent}, ask: broker.LeaseRequest{Provider: claude, Model: opus}, want: "key"},
		{name: "a key after the login that is wished for", has: mixed, given: []func(*Server){opusSpent},
			ask: broker.LeaseRequest{Provider: claude, PreferAccountID: "login", Model: opus}, want: "key"},
		{name: "a key after the login of the chat", has: mixed, given: []func(*Server){opusSpent, on("claude", "login")},
			ask: broker.LeaseRequest{Provider: claude, Model: opus}, want: "key"},
		{name: "the key is out too", has: mixed, given: []func(*Server){opusSpent, out(claude, "key", "", time.Minute)},
			ask: broker.LeaseRequest{Provider: claude, Model: opus}, again: time.Minute},
		{name: "a login and no key", has: mixed, given: []func(*Server){out(claude, "login", "", time.Hour)},
			ask: broker.LeaseRequest{Provider: claude, Model: opus, RequiredAuthMode: accounts.AuthModeOAuth}, again: time.Hour},
		{name: "a key and no login", has: mixed, ask: broker.LeaseRequest{Provider: claude, Model: opus, RequiredAuthMode: accounts.AuthModeAPIKey}, want: "key"},
		{name: "one plan with two protocols", has: plan, given: []func(*Server){on("qwen-anthropic", "a"), out(accounts.ProviderQwenToken, "a", "qwen3.7-plus", time.Hour)},
			ask: broker.LeaseRequest{Provider: accounts.ProviderQwenAnthropic, AgentType: "qwen-anthropic", PreferAccountID: "a", Model: "qwen3.7-plus"}, want: "b"},
		{name: "a chat of Claude is none of Codex", has: []accounts.Account{apiKey("same@example.com", codex), apiKey("z", codex)},
			given: []func(*Server){on("claude", "same@example.com")}, ask: broker.LeaseRequest{Provider: codex, Model: "gpt-5"}, want: "same@example.com"},
		{name: "a login that no renewal brings back", has: two(codex), given: []func(*Server){renews("a", func(*Server, accounts.Account) (accounts.Account, error) {
			return accounts.Account{}, errors.New("refresh_token_reused")
		})}, ask: broker.LeaseRequest{Provider: codex, PreferAccountID: "a"}, want: "b"},
		{name: "refused while the login was renewed", has: two(codex), given: []func(*Server){renews("a", func(s *Server, account accounts.Account) (accounts.Account, error) {
			out(codex, "a", "gpt-5", time.Hour)(s)
			return account, nil
		})}, ask: broker.LeaseRequest{Provider: codex, PreferAccountID: "a", Model: "gpt-5"}, want: "b"},
		{name: "a refusal is over and the usage cannot be read", has: two(claude)[:1], given: []func(*Server){spentOnce},
			ask: broker.LeaseRequest{Provider: claude, Model: opus}, want: "a"},
		{name: "that account was tried already", has: two(claude)[:1], given: []func(*Server){spentOnce, func(s *Server) {
			s.claimRecoveryProbe(login("a", claude), models.Pool(opus))
		}}, ask: broker.LeaseRequest{Provider: claude, Model: opus}, again: selectacct.DefaultExhaustedTTL},
		{name: "a renewal that did not get through", has: two(codex), given: []func(*Server){renews("a", func(*Server, accounts.Account) (accounts.Account, error) {
			return accounts.Account{}, context.DeadlineExceeded
		})}, ask: broker.LeaseRequest{Provider: codex, PreferAccountID: "a"}, again: 2 * time.Second},
	} {
		t.Run(row.name, func(t *testing.T) {
			server, client := lender(t, row.has...)
			for _, given := range row.given {
				given(server)
			}
			row.ask.SessionID = "chat"
			got, err := client.Lease(t.Context(), row.ask)
			if row.want != "" {
				if err != nil || got.Account.ID != row.want {
					t.Fatalf("got %q, %v; want %s", got.Account.ID, err, row.want)
				}
				return
			}
			if again := refusedLoan(t, err); again > row.again || again < row.again-10*time.Second {
				t.Errorf("come again in %s, want %s", again, row.again)
			}
		})
	}
}

// What a borrower was answered keeps the account from its own chat, since nothing proves that the provider answered it. Only a
// limit that names its end counts for the whole team, until then and for a quarter of an hour at most.
func TestWhatABorrowerWasAnsweredKeepsTheAccountOut(t *testing.T) {
	const codex, claude = accounts.ProviderCodex, accounts.ProviderClaude
	rejected := func(more ...string) http.Header {
		header := http.Header{"Anthropic-Ratelimit-Unified-Status": {"rejected"}, "Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
		for _, reset := range more {
			header["Anthropic-Ratelimit-Unified-5h-Reset"] = []string{reset}
		}
		return header
	}
	in10Minutes := strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10)
	for _, row := range []struct {
		name       string
		account    accounts.Account
		status     int
		header     http.Header
		same, next time.Duration // how long it is out for the model that asked, and for another
		team       bool          // and for whom
	}{
		{name: "an answer", account: login("a", codex), status: http.StatusOK},
		{name: "an error of the provider", account: login("a", codex), status: http.StatusBadGateway},
		{name: "a check for robots", account: login("a", codex), status: http.StatusForbidden, header: http.Header{"Cf-Mitigated": {"challenge"}}},
		{name: "a dead login", account: login("a", codex), status: http.StatusUnauthorized, same: loanRefusalTTL, next: loanRefusalTTL},
		{name: "spent", account: login("a", codex), status: http.StatusTooManyRequests, header: http.Header{"Retry-After": {"600"}}, same: 10 * time.Minute, next: 10 * time.Minute, team: true},
		{name: "spent for days", account: login("a", codex), status: http.StatusTooManyRequests, header: http.Header{"Retry-After": {"200000"}}, same: teamRefusalMax, next: teamRefusalMax, team: true},
		{name: "spent, and nobody says for how long", account: login("a", codex), status: http.StatusTooManyRequests, same: loanRefusalTTL, next: loanRefusalTTL},
		{name: "a model that is not allowed", account: login("a", codex), status: http.StatusForbidden, same: loanRefusalTTL},
		{name: "a key of Claude is not allowed", account: apiKey("a", claude), status: http.StatusForbidden, same: loanRefusalTTL},
		{name: "an organization of Claude is off", account: login("a", claude), status: http.StatusForbidden, same: loanRefusalTTL, next: loanRefusalTTL},
		{name: "Claude, for a moment", account: login("a", claude), status: http.StatusTooManyRequests, same: loanRefusalTTL},
		{name: "Claude, spent", account: login("a", claude), status: http.StatusBadRequest, header: rejected(in10Minutes), same: 10 * time.Minute, next: 10 * time.Minute, team: true},
		{name: "Claude, spent, and nobody says for how long", account: login("a", claude), status: http.StatusBadRequest, header: rejected(), same: loanRefusalTTL, next: loanRefusalTTL},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, mine := lender(t, row.account)
			teammates := broker.NewClient(mine.Config) // their chat has the same name
			models := [2]string{"gpt-5", "gpt-5-codex-spark"}
			if row.account.Provider == claude {
				models = [2]string{"claude-opus-4-8", "claude-sonnet-5"}
			}
			ask := func(client *broker.Client, model string) (broker.Lease, error) {
				return client.Lease(t.Context(), broker.LeaseRequest{Provider: row.account.Provider, SessionID: "chat", Model: model})
			}
			lent, err := ask(mine, models[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := mine.Report(t.Context(), lent.ID, credentialLeaseReport(row.account.Provider, row.account.AuthMode, row.status, row.header)); err != nil {
				t.Fatalf("the report is refused: %v", err)
			}
			check := func(whose string, client *broker.Client, model string, want time.Duration) {
				t.Helper()
				_, err := ask(client, model)
				if want == 0 {
					if err != nil {
						t.Errorf("%s is out for %s: %v", model, whose, err)
					}
				} else if again := refusedLoan(t, err); again > want || again < want-10*time.Second {
					t.Errorf("%s is out for %s for %s, want %s", model, whose, again, want)
				}
			}
			for i, want := range []time.Duration{row.same, row.next} {
				check("the chat", mine, models[i], want)
				if !row.team {
					want = 0
				}
				check("a teammate", teammates, models[i], want)
			}
			err = mine.Report(t.Context(), lent.ID, broker.LeaseReport{Outcome: broker.LeaseRateLimited, StatusCode: http.StatusTooManyRequests})
			var twice *broker.HTTPStatusError
			if row.same > 0 && (!errors.As(err, &twice) || twice.StatusCode != http.StatusNotFound) {
				t.Errorf("a second report on the loan ended with %v, want a 404", err)
			}
		})
	}
}

// Found on 2026-12-29: a laptop in a network that answers everything with 403 went through all accounts of its team, and nobody
// in the team had one for as long as it tried.
func TestALaptopWhoseNetworkRefusesTakesNoAccountFromItsTeam(t *testing.T) {
	var items []accounts.Account
	for i := range 5 {
		items = append(items, login(fmt.Sprint("a", i), accounts.ProviderClaude))
	}
	_, laptop := lender(t, items...)
	teammate := broker.NewClient(laptop.Config)
	had := map[string]bool{}
	ask := broker.LeaseRequest{Provider: accounts.ProviderClaude, SessionID: "chat", Model: "claude-opus-4-8"}
	for range items {
		lent, err := laptop.Lease(t.Context(), ask)
		if err != nil {
			t.Fatalf("after %v the laptop gets no other account: %v", had, err)
		}
		had[lent.Account.ID] = true
		if err := laptop.Report(t.Context(), lent.ID, credentialLeaseReport(accounts.ProviderClaude, accounts.AuthModeOAuth, http.StatusForbidden, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if len(had) != len(items) {
		t.Errorf("the laptop was given %v; an account that it was refused with is not to come twice", had)
	}
	if _, err := laptop.Lease(t.Context(), ask); refusedLoan(t, err) == 0 {
		t.Error("the laptop is not told when to come again")
	}
	ask.SessionID = "another chat"
	if _, err := teammate.Lease(t.Context(), ask); err != nil {
		t.Errorf("a teammate gets no account: %v", err)
	}
}

// A borrower's word is short, and what this server was told itself is not made short by it.
func TestABorrowersWordShortensNothing(t *testing.T) {
	server, client := lender(t, login("a", accounts.ProviderCodex))
	ask := broker.LeaseRequest{Provider: accounts.ProviderCodex, SessionID: "chat", Model: "gpt-5"}
	lent, err := client.Lease(t.Context(), ask)
	if err != nil {
		t.Fatal(err)
	}
	server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderCodex, "a", "", time.Now().Add(48*time.Hour))
	if err := client.Report(t.Context(), lent.ID, broker.LeaseReport{Outcome: broker.LeaseRateLimited, StatusCode: http.StatusTooManyRequests, RetryAt: time.Now().Add(10 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.Lease(t.Context(), ask); refusedLoan(t, err) < 47*time.Hour {
		t.Errorf("come again in %s; the account is out for two days", refusedLoan(t, err))
	}
}

// Fifty chats at once spread over the accounts while no login is renewed yet, as do those that come later one by one, and count there
// as long as their loans last. One that got no loan counts nowhere.
func TestLoansAreCountedWhereTheyAreMade(t *testing.T) {
	const chats = 50
	var items []accounts.Account
	var scores []selectacct.Score
	for i := range 7 {
		items = append(items, login(fmt.Sprint("a", i), accounts.ProviderClaude))
		scores = append(scores, selectacct.Score{AccountID: items[i].ID, Provider: accounts.ProviderClaude, Headroom: 0.3, ShortHeadroom: 0.3})
	}
	server, client := lender(t, items...)
	server.SchedulerRef.Set(selectacct.NewScheduler(scores))
	var chosen sync.WaitGroup
	chosen.Add(chats)
	server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
		chosen.Done()
		chosen.Wait()
		return account, nil
	}
	var all sync.WaitGroup
	for i := range chats {
		all.Go(func() {
			if _, err := client.Lease(t.Context(), broker.LeaseRequest{Provider: accounts.ProviderClaude, SessionID: fmt.Sprint("chat-", i)}); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	spread := func(fewest, most int) {
		live := liveSessionCounts(server.Sessions, server.ActiveSessions, "")
		for _, item := range items {
			if n := live[selectacct.ScoreKey(item.Provider, item.ID)]; n < fewest || n > most {
				t.Errorf("%d chats are on %s, want %d or %d: %v", n, item.ID, fewest, most, live)
			}
		}
	}
	spread(7, 8)
	// Those that come one after the other spread as well.
	server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil }
	for i := range 2 * len(items) {
		if _, err := client.Lease(t.Context(), broker.LeaseRequest{Provider: accounts.ProviderClaude, SessionID: fmt.Sprint("later-", i)}); err != nil {
			t.Fatal(err)
		}
	}
	spread(9, 10)

	failures := map[string]func(cancel func()) (accounts.Account, error){
		"did not get through": func(func()) (accounts.Account, error) { return accounts.Account{}, context.DeadlineExceeded },
		"no token": func(func()) (accounts.Account, error) {
			return accounts.Account{ID: "a0", Provider: accounts.ProviderClaude}, nil
		},
		"the caller left": func(cancel func()) (accounts.Account, error) {
			cancel()
			return accounts.Account{}, context.Canceled
		},
	}
	for name, fails := range failures {
		server, _ := lender(t, items[0])
		ctx, cancel := context.WithCancel(t.Context())
		server.RefreshAccountFn = func(context.Context, accounts.Account) (accounts.Account, error) { return fails(cancel) }
		answer := httptest.NewRecorder()
		new(loanBook).handleIssue(server, tenant.Tenant{}, answer, httptest.NewRequestWithContext(ctx, http.MethodPost, "/_subrouter/leases",
			strings.NewReader(`{"provider":"claude","sessionId":"chat"}`)))
		cancel()
		if live := maps.Collect(maps.All(liveSessionCounts(server.Sessions, server.ActiveSessions, ""))); len(live) != 0 || strings.Contains(answer.Body.String(), "leaseId") {
			t.Errorf("%s: %d %s, and the chat counts on %v", name, answer.Code, answer.Body.String(), live)
		}
		if spoiled := server.scheduler().Exhausted(accounts.ProviderClaude, "a0"); spoiled != (name == "no token") {
			t.Errorf("%s: the account is out: %v", name, spoiled)
		}
	}
}

// A chat counts on its account for as long as the borrower may send its turns, and no longer, or a team that borrows all day would find
// each account full.
func TestALoanStopsCounting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := lends(t, login("a", accounts.ProviderClaude))
		new(loanBook).handleIssue(server, tenant.Tenant{}, httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/_subrouter/leases", strings.NewReader(`{"provider":"claude","sessionId":"chat"}`)))
		for after, want := range []int{1, 0} {
			time.Sleep(time.Duration(after)*24*time.Hour + loanTTL - time.Second)
			if live := liveSessionCounts(server.Sessions, server.ActiveSessions, "")[selectacct.ScoreKey(accounts.ProviderClaude, "a")]; live != want {
				t.Errorf("%d days and nearly the time of a loan later the chat counts %d times, want %d", after, live, want)
			}
		}
	})
}

// A team that only borrows sends no turn through the server. Its loans read how much the accounts have left (found 2026-12-28),
// and a login that a borrower was refused with is lent again as soon as a new one is there.
func TestATeamThatOnlyBorrows(t *testing.T) {
	var reads atomic.Int32
	var sweeps sync.WaitGroup // they write into the team's folder
	base := Server{
		startBackgroundScoreRefresh: func(run func()) { sweeps.Go(run) },
		Sessions:                    newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1024, UsageScoreTTL: time.Nanosecond,
		ScoreAccounts: func(_ context.Context, all []accounts.Account) (scores []selectacct.Score, fresh int) {
			reads.Add(1)
			for _, account := range all {
				scores = append(scores, selectacct.Score{AccountID: account.ID, Provider: account.Provider, Headroom: 1, ShortHeadroom: 1, Fresh: true})
			}
			return scores, len(scores)
		},
	}
	registry := tenant.NewRegistry(t.TempDir())
	t.Cleanup(sweeps.Wait)
	team, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	store := func(token string) {
		folder := filepath.Join(registry.Dir(team.ID), "codex", "accounts")
		body, _ := json.Marshal(map[string]any{"email": "ann@example.com", "provider": "codex", "addedAt": "2026-01-01T00:00:00Z",
			"auth": map[string]any{"auth_mode": "chatgpt", "tokens": map[string]string{"access_token": token, "refresh_token": "r-" + token}}})
		if err := errors.Join(os.MkdirAll(folder, 0o700), os.WriteFile(filepath.Join(folder, "ann_at_example.com.json"), body, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	store("first")
	handler := (&MultiTenant{Base: base, Registry: registry, Enabled: true}).Handler(base.Handler())
	client := borrower(t, key, handler)
	ask := broker.LeaseRequest{Provider: accounts.ProviderCodex, SessionID: "chat"}
	lent, err := client.Lease(t.Context(), ask)
	if err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(5 * time.Second); reads.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("a loan was made, and nobody read the usage of its account")
		}
	}
	if err := client.Report(t.Context(), lent.ID, broker.LeaseReport{Outcome: broker.LeaseUnauthorized, StatusCode: http.StatusUnauthorized}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Lease(t.Context(), ask); refusedLoan(t, err) == 0 {
		t.Error("a refusal names no time to come again")
	}
	store("second")
	reload := doProxyRequest(t, handler, "/t/"+key+"/_subrouter/reload-accounts", "")
	if lent, err = client.Lease(t.Context(), ask); err != nil || lent.Account.Token != "second" {
		t.Errorf("after a new sign-in (%d %s) the loan is of %q, %v", reload.Code, reload.Body.String(), lent.Account.Token, err)
	}
}

// What a borrower learns of a login: its token, of which workspace it is, and when it ends if that is known, since a guess gives up a
// login that works. Nothing that renews it leaves this server, and a refusal says nothing of its disk.
func TestWhatABorrowerIsTold(t *testing.T) {
	const codex, claude = accounts.ProviderCodex, accounts.ProviderClaude
	planKey := accounts.StoredCodexAccount{Email: "qwen-token:work", Provider: accounts.ProviderQwenToken, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "plan-key"}}
	ends := time.Now().Add(37 * time.Minute).UTC().Truncate(time.Second)
	jwt := proxyTestCodexJWT("ann@example.com", "jti", ends)
	stored := func(token string) accounts.StoredCodexAccount {
		return accounts.StoredCodexAccount{Email: "ann@example.com", Provider: codex, OAuthCredentialOrigin: accounts.CodexOAuthOriginServerAttested, Auth: accounts.CodexAuthFile{AuthMode: "chatgpt",
			Tokens: &accounts.CodexTokens{AccessToken: token, RefreshToken: "a-secret-that-renews", IDToken: "a-secret-of-the-person", AccountID: "the-workspace"}}}
	}
	for _, row := range []struct {
		name      string
		login     any
		provider  accounts.Provider
		token     string
		ends      time.Time
		workspace string
	}{
		{"a login of Codex, whose token says when it ends", stored(jwt), codex, jwt, ends, "the-workspace"},
		{"one that does not say it", stored("opaque"), codex, "opaque", time.Time{}, "the-workspace"},
		{"a login of Claude, whose file says it", agentclaude.CredentialInfo{AccessToken: "claude-access", RefreshToken: "a-secret-that-renews", ExpiresAt: ends.UnixMilli()}, claude, "claude-access", ends, ""},
		{"a key of a plan with two protocols", planKey, accounts.ProviderQwenAnthropic, "plan-key", time.Time{}, ""},
		{"the same by its other name", planKey, accounts.ProviderQwenToken, "plan-key", time.Time{}, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			registry := tenant.NewRegistry(t.TempDir())
			team, key, err := registry.Create("team")
			if err != nil {
				t.Fatal(err)
			}
			folder := filepath.Join(registry.Dir(team.ID), "codex")
			if stored, ok := row.login.(accounts.StoredCodexAccount); ok {
				err = accounts.CodexStore{Dir: filepath.Join(folder, "accounts")}.SaveStored(stored)
			} else {
				err = agentclaude.Store{Dir: folder}.ImportProfileCredential("ann", row.login.(agentclaude.CredentialInfo))
			}
			if err != nil {
				t.Fatal(err)
			}
			base := Server{Sessions: newSessionStore(t), MaxBodyBytes: 1024, RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil }}
			handler, said := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler()), ""
			client := borrower(t, key, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				answer := httptest.NewRecorder()
				handler.ServeHTTP(answer, r)
				said = answer.Body.String()
				maps.Copy(w.Header(), answer.Header())
				w.WriteHeader(answer.Code)
				_, _ = w.Write(answer.Body.Bytes())
			}))
			ask := broker.LeaseRequest{Provider: row.provider, SessionID: "chat"}
			lent, err := client.Lease(t.Context(), ask)
			if err != nil || lent.Account.Token != row.token || lent.Account.Provider != row.provider || lent.Account.AccountID != row.workspace || !lent.CredentialExpiresAt.Equal(row.ends) {
				t.Fatalf("lent %+v, %v", lent, err)
			}
			if strings.Contains(said, "a-secret") || strings.Contains(said, "credentialExpiresAt") == row.ends.IsZero() || time.Until(lent.ExpiresAt) > loanTTL {
				t.Errorf("the answer lends for longer than %s, or a secret with it, or says when the login ends though nobody knows: %s", loanTTL, said)
			}
			if err := client.Report(t.Context(), lent.ID, broker.LeaseReport{Outcome: broker.LeaseSuccess, StatusCode: http.StatusOK}); err != nil {
				t.Errorf("a turn that went well cannot be reported: %v", err)
			}
			for _, file := range []string{"sessions.json", "sessions.json.lock"} { // whatever the disk has against it
				path := filepath.Join(registry.Dir(team.ID), file)
				if err := errors.Join(os.RemoveAll(path), os.Mkdir(path, 0o700)); err != nil {
					t.Fatal(err)
				}
			}
			ask.SessionID = "another chat"
			if _, err := client.Lease(t.Context(), ask); err == nil || strings.Contains(said, registry.Dir(team.ID)) {
				t.Errorf("with a disk that takes nothing: %v %s", err, said)
			}
		})
	}
}

package proxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/klauspost/compress/zstd"
)

// A lease is what a sandbox has in the place of a login: a token for one chat on one account with one model. Who may ask for one stands
// in testdata/callers.txt, under the letter S.

func newSessionLeaseRequest(t *testing.T, provider, model string) *http.Request {
	t.Helper()
	body, err := json.Marshal(sessionLeaseRequest{
		OrganizationID: "organization-1", WorkspaceID: "workspace-1", ConversationID: "conversation-1", InvocationID: "invocation-1",
		AgentSessionID: "agent-session-1", Agent: "pi", Provider: provider, Model: model, ProxyBaseURL: "http://subrouter:31415",
	})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://subrouter:31415/internal/v1/session-leases", bytes.NewReader(body))
	r.RemoteAddr = "100.64.0.2:12345"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer service-admin-token")
	return r
}

func askForLease(t *testing.T, handler http.Handler, r *http.Request) (code int, lease sessionLeaseResponse, body string) {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &lease); err != nil || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("the lease is no answer that nobody keeps: %v, %v", err, w.Header())
		}
	}
	return w.Code, lease, w.Body.String()
}

func issueSessionLease(t *testing.T, handler http.Handler, provider, model string) (sessionLeaseResponse, string) {
	t.Helper()
	code, lease, body := askForLease(t, handler, newSessionLeaseRequest(t, provider, model))
	if code != http.StatusOK {
		t.Fatalf("lease status = %d, body = %s", code, body)
	}
	return lease, body
}

// changeLease renews a lease with a token of it, or gives it back.
func changeLease(t *testing.T, handler http.Handler, method, path, token string) (int, sessionLeaseResponse) {
	t.Helper()
	r := httptest.NewRequest(method, "http://subrouter:31415/internal/v1/session-leases/"+path, nil)
	r.RemoteAddr = "100.64.0.2:12345"
	r.Header.Set("Authorization", "Bearer service-admin-token")
	r.Header.Set("X-Subrouter-Lease", token)
	code, lease, _ := askForLease(t, handler, r)
	return code, lease
}

func tokenOf(lease sessionLeaseResponse) string {
	return lease.Environment[lease.Pi.APIKeyEnvironmentVariable]
}

// turnByLease is a request from a sandbox.
func turnByLease(handler http.Handler, token, url, body string, more ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(more); i += 2 {
		r.Header.Set(more[i], more[i+1])
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

// leases is a server that gives leases for its accounts.
func leases(t *testing.T, s Server, pool ...accounts.Account) Server {
	t.Helper()
	if s.Sessions == nil {
		s.Sessions = newSessionStore(t)
	}
	if s.SchedulerRef == nil {
		s.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	}
	for _, at := range []**url.URL{&s.CodexUpstream, &s.ClaudeUpstream} {
		if *at == nil {
			*at = mustParseURL(t, "https://provider.test")
		}
	}
	s.Accounts, s.AdminToken, s.MaxBodyBytes = pool, "service-admin-token", 1<<20
	return s
}

// What the answer to a request for a lease says is all that Pi and the other CLIs in the sandbox get, and with it their turns arrive: at
// the right door, with the login of the right account, and with nothing of the lease. No login is in the answer.
func TestALeaseOpensTheTurnsOfItsProvider(t *testing.T) {
	const codex, claude = accounts.ProviderCodex, accounts.ProviderClaude
	chatGPT := login("ann@example.com", codex)
	chatGPT.AccountID = "the-real-workspace"
	for _, row := range []struct {
		name            string
		pool            []accounts.Account
		provider, model string
		api, pi         string // how Pi speaks, and what it puts behind the address
		cli, behind     string // the variables of the other CLIs, and what those put behind
		arrives, with   string
		closed          string
	}{
		{"Codex, on a login and not on the key beside it", []accounts.Account{apiKey("apikey:openai", codex), chatGPT}, "codex", "openai/gpt-5.4",
			"openai-codex-responses", "/codex/responses", "OPENAI", "/responses", "/backend-api/codex/responses", "token-ann@example.com", "/backend-api/accounts/check"},
		{"a key of Anthropic", []accounts.Account{apiKey("claude:team", claude)}, "claude", "anthropic/claude-sonnet-4-5",
			"anthropic-messages", "/v1/messages", "ANTHROPIC", "/v1/messages", "/v1/messages", "key-claude:team", "/v1/messages/batches"},
		{"Fable on a key of the pool", []accounts.Account{apiKey("claude:team", claude)}, "claude", "claude-fable-5",
			"anthropic-messages", "/v1/messages", "ANTHROPIC", "/v1/messages", "/v1/messages", "key-claude:team", "/v1/messages/batches"},
		{"Kimi, which speaks as Anthropic does", []accounts.Account{apiKey("kimi:main", accounts.ProviderKimi)}, "kimi", "kimi-for-coding",
			"anthropic-messages", "/v1/messages", "ANTHROPIC", "/v1/messages", "/kimi/v1/messages", "key-kimi:main", "/kimi/v1/files"},
		{"Z.AI, which speaks as OpenAI does", []accounts.Account{apiKey("zai:main", accounts.ProviderZAI)}, "zai", "glm-5.2",
			"openai-completions", "/chat/completions", "OPENAI", "/chat/completions", "/zai/chat/completions", "key-zai:main", "/zai/files"},
		{"OpenRouter, whose models have a maker's name before them", []accounts.Account{apiKey("openrouter:main", accounts.ProviderOpenRouter)}, "openrouter", "anthropic/claude-opus-5",
			"openai-completions", "/chat/completions", "OPENAI", "/chat/completions", "/openrouter/chat/completions", "key-openrouter:main", "/openrouter/files"},
		{"a model of Qwen where only its other plan is there", []accounts.Account{apiKey("qwen-token:only", accounts.ProviderQwenToken)}, "", "qwen3-coder-plus",
			"openai-completions", "/chat/completions", "OPENAI", "/chat/completions", "/qwen-token/chat/completions", "key-qwen-token:only", "/qwen-token/files"},
	} {
		t.Run(row.name, func(t *testing.T) {
			var arrived []string
			token := "not given yet"
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				arrived = append(arrived, r.URL.Path+" "+cmp.Or(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.Header.Get("X-Api-Key"))+" "+r.Header.Get("ChatGPT-Account-ID"))
				for name, value := range r.Header {
					if strings.HasPrefix(name, "X-Subrouter") || strings.Contains(strings.Join(value, ""), token) {
						t.Errorf("the provider sees %s: %s", name, value)
					}
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer provider.Close()
			keyed := providers.Set{}
			for _, name := range []string{"kimi", "zai", "openrouter", "qwen-token"} {
				keyed[name] = mustParseURL(t, provider.URL+"/"+name)
			}
			if row.provider == "kimi" {
				keyed["kimi"] = mustParseURL(t, provider.URL+"/kimi/v1")
			}
			handler := leases(t, Server{CodexUpstream: mustParseURL(t, provider.URL+"/backend-api/codex"), ClaudeUpstream: mustParseURL(t, provider.URL),
				ProviderUpstreams: keyed, ClaudeFableAPIKey: "another-key"}, row.pool...).Handler()
			lease, answer := issueSessionLease(t, handler, row.provider, row.model)
			token = tokenOf(lease)
			account := row.pool[len(row.pool)-1]
			payload, err := base64.RawStdEncoding.DecodeString(strings.Split(token, ".")[1]) // as Pi reads it, for an account of ChatGPT
			if err != nil || !strings.Contains(string(payload), `"chatgpt_account_id":"`) {
				t.Errorf("Pi cannot read the token: %s, %v", payload, err)
			}
			if all := answer + string(payload); strings.Contains(all, account.Token) || strings.Contains(all, chatGPT.AccountID) {
				t.Errorf("the answer names a login: %s", all)
			}
			if lease.Assignment.AccountID != account.ID || lease.Assignment.AuthMode != string(account.AuthMode) || lease.Pi.API != row.api {
				t.Errorf("got %+v and %+v", lease.Assignment, lease.Pi)
			}
			body := `{"model":"` + lease.Pi.Model + `"}`
			asPi := turnByLease(handler, token, lease.Pi.BaseURL+row.pi, body, "ChatGPT-Account-ID", syntheticChatGPTAccountID) // which it reads in the token
			shown := []string{"Authorization", "Bearer " + lease.Environment["OPENAI_API_KEY"]}
			if row.cli == "ANTHROPIC" {
				shown = []string{"Authorization", "", "X-Api-Key", lease.Environment["ANTHROPIC_API_KEY"]}
				if lease.Environment["ANTHROPIC_AUTH_TOKEN"] != token {
					t.Error("Claude Code would look for a login of its own")
				}
			}
			asCLI := turnByLease(handler, "", lease.Environment[row.cli+"_BASE_URL"]+row.behind, body, shown...)
			if want := row.arrives + " " + row.with + " " + account.AccountID; !slices.Equal(arrived, []string{want, want}) {
				t.Errorf("Pi's turn = %d %s, another's = %d %s, and %q arrived, want twice %s", asPi.Code, asPi.Body, asCLI.Code, asCLI.Body, arrived, want)
			}
			if got := turnByLease(handler, token, "http://subrouter:31415"+row.closed, body); got.Code != http.StatusForbidden || len(arrived) != 2 {
				t.Errorf("what is no turn = %d %s, and %q arrived", got.Code, got.Body, arrived)
			}
		})
	}
	for _, ask := range [][2]string{{"codex", "anthropic/claude-sonnet-4-5"}, {"claude", "openai/gpt-5"}} {
		if code, _, body := askForLease(t, leases(t, Server{}, chatGPT, login("claude", claude)).Handler(), newSessionLeaseRequest(t, ask[0], ask[1])); code != http.StatusBadRequest {
			t.Errorf("%s with %s = %d %s", ask[0], ask[1], code, body)
		}
	}
	if code, _, body := askForLease(t, leases(t, Server{}, apiKey("apikey:openai", codex)).Handler(), newSessionLeaseRequest(t, "codex", "gpt-5.4")); code != http.StatusServiceUnavailable {
		t.Errorf("Codex where there is nothing but a key = %d %s, and Pi speaks to ChatGPT alone", code, body)
	}
}

// What opens this server is no provider's business: neither a lease nor a team's key goes on to one, in whichever header it came. A turn of
// Codex takes X-Api-Key along, and until 2026-12-29 a lease went to OpenAI in it. A provider that somebody adds to the table is asked too.
func TestNoProviderSeesWhatOpensThisServer(t *testing.T) {
	const codex, claude = accounts.ProviderCodex, accounts.ProviderClaude
	pool := []accounts.Account{login("codex", codex), apiKey("apikey:codex", codex), login("claude", claude), apiKey("claude:key", claude)}
	doors, models, addresses := map[accounts.Provider]string{codex: "/v1/responses", claude: "/v1/messages"}, map[accounts.Provider]string{codex: "gpt-5.4", claude: "claude-opus-4-8"}, providers.Set{}
	for _, p := range providers.All() {
		pool = append(pool, apiKey(string(p.Name)+":key", p.Name))
		doors[p.Name], models[p.Name], addresses[p.Doors[0].Setting(false)] = p.Doors[0].Turns(), "a-model", mustParseURL(t, "https://provider.test")
	}
	for _, account := range pool {
		var arrived []http.Header
		at := mustParseURL(t, "https://provider.test")
		base := Server{CodexUpstream: at, APIUpstream: at, ClaudeUpstream: at, ProviderUpstreams: addresses, MaxBodyBytes: 1 << 20, Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/usage") {
				return usageOKResponse(), nil
			}
			arrived = append(arrived, r.Header.Clone())
			return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		})}
		turns := func(whose string, handler http.Handler, path, secret string, places ...[]string) {
			for _, headers := range places {
				arrived = nil
				r := httptest.NewRequest(http.MethodPost, path+doors[account.Provider], strings.NewReader(`{"model":"`+models[account.Provider]+`","messages":[]}`))
				r.Header.Set("Content-Type", "application/json")
				for _, name := range headers {
					r.Header.Set(name, map[bool]string{true: "Bearer "}[name == "Authorization"]+secret)
				}
				w := httptest.NewRecorder()
				if handler.ServeHTTP(w, r); len(arrived) != 1 || strings.Contains(fmt.Sprint(arrived), secret) {
					t.Errorf("%s for %s, in %q: %d %s, and the provider got %v", whose, account.ID, headers, w.Code, w.Body, arrived)
				}
			}
		}
		if account.ID != "apikey:codex" { // Pi speaks to ChatGPT alone
			handler := leases(t, base, account).Handler()
			lease, _ := issueSessionLease(t, handler, string(account.Provider), models[account.Provider])
			turns("a lease", handler, "", tokenOf(lease), []string{"Authorization"}, []string{"X-Api-Key"}, []string{"X-Subrouter-Lease"}, []string{"Authorization", "X-Api-Key", "X-Subrouter-Lease"})
		}
		registry := tenant.NewRegistry(t.TempDir())
		team, key, err := registry.Create("team")
		folder := filepath.Join(registry.Dir(team.ID), "codex")
		stored := proxyStoredOAuthAccount("ann@example.com", "ann", time.Now().Add(time.Hour))
		if account.AuthMode == accounts.AuthModeAPIKey {
			stored = accounts.StoredCodexAccount{Email: account.ID, Provider: account.Provider, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: account.Token}}
		}
		if account.ID == "claude" {
			err = errors.Join(err, agentclaude.Store{Dir: folder}.ImportProfileCredential("ann", agentclaude.CredentialInfo{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}))
		} else {
			err = errors.Join(err, accounts.CodexStore{Dir: filepath.Join(folder, "accounts")}.SaveStored(stored))
		}
		if err != nil {
			t.Fatal(err)
		}
		handler := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
		turns("a team's key", handler, "", key, []string{"Authorization"}, []string{"X-Api-Key"}, []string{"Authorization", "X-Api-Key"})
		turns("a team's key in the address too", handler, "/t/"+key, key, nil, []string{"Authorization", "X-Api-Key"})
	}
}

// The model of a lease is the one that the provider reads, whatever a header of ours says of it, and however the body is packed. A body
// that names it arrives as it was sent.
func TestALeaseIsForOneModel(t *testing.T) {
	var arrived []string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		arrived = append(arrived, string(body))
	}))
	defer provider.Close()
	handler := leases(t, Server{CodexUpstream: mustParseURL(t, provider.URL)}, login("ann@example.com", accounts.ProviderCodex)).Handler()
	lease, _ := issueSessionLease(t, handler, "codex", "openai/gpt-5.4")
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	packed := func(body string) string { return string(encoder.EncodeAll([]byte(body), nil)) }
	const its = `{"model":"gpt-5.4","input":"hello"}`
	for _, row := range []struct {
		name, query, body string
		header            []string
	}{
		{"another model", "", `{"model":"gpt-5.4-mini"}`, nil},
		{"no model", "", `{"input":"hello"}`, nil},
		{"two models", "", `{"model":"gpt-5.4","model":"gpt-5.4-mini"}`, nil},
		{"another model in the address", "?model=gpt-5.4-mini", its, nil},
		{"a body that does not say that it is JSON", "", its, []string{"Content-Type", "text/plain"}},
		{"two models, packed", "", packed(`{"model":"gpt-5.4","model":"gpt-5.4-mini"}`), []string{"Content-Encoding", "zstd"}},
		{"not packed as it says", "", its, []string{"Content-Encoding", "zstd"}},
		{"too long once it is unpacked", "", packed(`{"model":"gpt-5.4","input":"` + strings.Repeat("x", replayablePostMaxBodyBytes) + `"}`), []string{"Content-Encoding", "zstd"}},
	} {
		got := turnByLease(handler, tokenOf(lease), lease.Pi.BaseURL+"/codex/responses"+row.query, row.body, append(row.header, "X-Subrouter-Model", "gpt-5.4")...)
		if got.Code != http.StatusForbidden || len(arrived) != 0 {
			t.Errorf("%s = %d %s, and %d turns arrived", row.name, got.Code, got.Body, len(arrived))
		}
	}
	for body, header := range map[string][]string{its: nil, packed(its): {"Content-Encoding", "zstd"}} {
		if got := turnByLease(handler, tokenOf(lease), lease.Pi.BaseURL+"/codex/responses", body, header...); got.Code != http.StatusOK || !slices.Contains(arrived, body) {
			t.Errorf("its own model, %v = %d %s, and %q arrived", header, got.Code, got.Body, arrived)
		}
	}
}

// A host renews a lease for as long as its sandbox works, and asks again when an answer got lost or two of its workers ask at once.
func TestALeaseIsRenewedAndEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := leases(t, Server{Lifecycle: NewLifecycle(), Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		})}, login("ann@example.com", accounts.ProviderCodex))
		handler := server.Handler()
		opens := func(want bool, token, when string) {
			t.Helper()
			got := turnByLease(handler, token, "http://subrouter:31415/backend-api/codex/responses", `{"model":"gpt-5.4"}`)
			if (got.Code == http.StatusOK) != want || !want && got.Code != http.StatusUnauthorized {
				t.Errorf("%s a turn is answered with %d %s", when, got.Code, got.Body)
			}
		}
		renew := func(id, token string, want int) sessionLeaseResponse {
			t.Helper()
			code, lease := changeLease(t, handler, http.MethodPost, id+"/renew", token)
			if code != want {
				t.Errorf("a renewal is answered with %d, want %d", code, want)
			}
			return lease
		}
		first, _ := issueSessionLease(t, handler, "codex", "gpt-5.4")
		if again, _ := issueSessionLease(t, handler, "codex", "gpt-5.4"); again.LeaseID != first.LeaseID || tokenOf(again) != tokenOf(first) {
			t.Error("the same request again gets another lease")
		}
		// Two teams whose names run into each other are two.
		var seen []string
		for _, team := range [][2]string{{"a", "bc"}, {"ab", "c"}, {"a", "b\x00c"}, {"a\x00b", "c"}, {"a", "1:c"}, {"a1:", "c"}} {
			r := newSessionLeaseRequest(t, "codex", "gpt-5.4")
			body, _ := json.Marshal(sessionLeaseRequest{OrganizationID: team[0], WorkspaceID: team[1], ConversationID: "c", InvocationID: "i", AgentSessionID: "s", Agent: "pi", Model: "gpt-5.4"})
			r.Body = io.NopCloser(bytes.NewReader(body))
			if code, lease, _ := askForLease(t, handler, r); code != http.StatusOK || slices.Contains(seen, lease.LeaseID) {
				t.Errorf("team %q = %d, with the lease of another", team, code)
			} else {
				seen = append(seen, lease.LeaseID)
			}
		}

		time.Sleep(10 * time.Minute)
		tokens, asked := make([]string, 8), sync.WaitGroup{}
		for i := range tokens {
			asked.Go(func() { tokens[i] = tokenOf(renew(first.LeaseID, tokenOf(first), http.StatusOK)) })
		}
		asked.Wait()
		second := renew(first.LeaseID, tokenOf(first), http.StatusOK) // whose answer got lost
		if tokens = slices.Compact(append(tokens, tokenOf(second))); len(tokens) != 1 || tokens[0] == tokenOf(first) {
			t.Errorf("renewals at once and once more gave %d tokens, or the old one", len(tokens))
		}
		if second.SessionKey != first.SessionKey || second.Assignment != first.Assignment || second.Pi != first.Pi {
			t.Errorf("renewed, %+v became %+v", first, second)
		}
		opens(true, tokenOf(first), "just after the renewal, with the token before,")
		time.Sleep(time.Minute)
		opens(false, tokenOf(first), "a minute after the renewal, with the token before,")
		if late := renew(first.LeaseID, tokenOf(first), http.StatusOK); tokenOf(late) != tokenOf(second) {
			t.Error("a minute later the token before does not lead to the one that counts")
		}
		renew(first.LeaseID, "no-token-of-a-lease", http.StatusUnauthorized)
		renew("lease_missing", tokenOf(second), http.StatusNotFound)
		until, err := time.Parse(time.RFC3339Nano, second.ExpiresAt)
		if err != nil || until.Before(time.Now().Add(5*time.Minute)) {
			t.Fatalf("the renewed lease ends at %s", second.ExpiresAt)
		}
		time.Sleep(time.Until(until) - time.Second)
		opens(true, tokenOf(second), "a second before its end")
		time.Sleep(time.Second)
		opens(false, tokenOf(second), "at its end")

		last, _ := issueSessionLease(t, handler, "codex", "gpt-5.4")
		third := renew(last.LeaseID, tokenOf(last), http.StatusOK)
		for range 2 {
			if code, _ := changeLease(t, handler, http.MethodDelete, last.LeaseID, ""); code != http.StatusNoContent {
				t.Errorf("a lease is given back: %d", code)
			}
		}
		opens(false, tokenOf(last), "given back, with the token before,")
		opens(false, tokenOf(third), "given back")
		renew(last.LeaseID, tokenOf(third), http.StatusNotFound)
		server.Lifecycle.Drain()
		if code, _, body := askForLease(t, handler, newSessionLeaseRequest(t, "codex", "gpt-5.4")); code != http.StatusServiceUnavailable {
			t.Errorf("a worker that leaves gives a lease: %d %s", code, body)
		}
	})
}

// A lease for a chat whose login cannot be renewed goes to another account, and the chat with it: a dead login, and an account that
// Anthropic has put on hold (PATCHES §35.2). Whatever comes in between, the lease that the sandbox has goes on.
func TestALeaseWhoseAccountCannotBeRenewed(t *testing.T) {
	const codex, claude = accounts.ProviderCodex, accounts.ProviderClaude
	ended := &accounts.CodexStoredRefreshFailureError{Failure: accounts.CodexRefreshFailure{StatusCode: http.StatusUnauthorized, ProviderCode: "refresh_token_reused"}}
	for _, row := range []struct {
		name     string
		provider accounts.Provider
		model    string
		refused  error
		between  func(sessions *session.Store, file, chat string) error
		movedTo  string // by somebody else
		want     int
	}{
		{name: "a dead login", provider: codex, model: "gpt-5.4", refused: ended, want: http.StatusOK},
		{name: "an account on hold", provider: claude, model: "claude-sonnet-4-5", want: http.StatusOK,
			refused: errors.New(`Claude OAuth refresh failed: 403 Forbidden: {"error": {"type": "account_on_hold"}}`)},
		{name: "nobody answers", provider: codex, model: "gpt-5.4", refused: errors.New("dial tcp: connection refused"), want: http.StatusServiceUnavailable},
		{name: "the disk takes nothing", provider: codex, model: "gpt-5.4", refused: ended, want: http.StatusInternalServerError,
			between: func(_ *session.Store, file, _ string) error {
				return errors.Join(os.Remove(file), os.Mkdir(file, 0o700))
			}},
		{name: "the chat was moved meanwhile", provider: codex, model: "gpt-5.4", refused: ended, movedTo: "third", want: http.StatusConflict,
			between: func(sessions *session.Store, _, chat string) error {
				_, err := sessions.Put("pi", chat, "third", "")
				return err
			}},
	} {
		t.Run(row.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "sessions.json")
			sessions, err := session.NewStore(file)
			if err != nil {
				t.Fatal(err)
			}
			refused, asked := false, []string{}
			between := func() {}
			server := leases(t, Server{Sessions: sessions,
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
					{AccountID: "first", Provider: row.provider, Headroom: 1, ShortHeadroom: 1}, {AccountID: "second", Provider: row.provider, Headroom: 0.5, ShortHeadroom: 0.5}})),
				RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
					asked = append(asked, account.ID)
					if refused && account.ID == "first" {
						between()
						return account, row.refused
					}
					return account, nil
				},
				Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
				}),
			}, login("first", row.provider), login("second", row.provider))
			handler := server.Handler()
			before, _ := issueSessionLease(t, handler, string(row.provider), row.model)
			if before.Assignment.AccountID != "first" {
				t.Fatalf("the chat begins on %s", before.Assignment.AccountID)
			}
			if row.between != nil {
				between = func() {
					if err := row.between(sessions, file, before.SessionKey); err != nil {
						t.Fatal(err)
					}
				}
			}
			refused, asked = true, nil
			code, after, body := askForLease(t, handler, newSessionLeaseRequest(t, string(row.provider), row.model))
			if code != row.want {
				t.Fatalf("the next lease = %d %s, want %d", code, body, row.want)
			}
			tried := slices.Clone(asked)
			chat, _ := sessions.Get("pi", before.SessionKey)
			refused = false
			door := map[accounts.Provider]string{claude: "/v1/messages", codex: "/backend-api/codex/responses"}[row.provider]
			turn := turnByLease(handler, tokenOf(before), "http://subrouter:31415"+door, `{"model":"`+row.model+`"}`)
			if code != http.StatusOK {
				if on := cmp.Or(row.movedTo, "first"); turn.Code == http.StatusUnauthorized || chat.AccountID != on {
					t.Errorf("the lease before = %d %s, and the chat is on %s, want %s", turn.Code, turn.Body, chat.AccountID, on)
				}
				if code == http.StatusServiceUnavailable && !slices.Equal(tried, []string{"first"}) {
					t.Errorf("nobody answers, and %v were tried", tried)
				}
				return
			}
			if after.Assignment.AccountID != "second" || chat.AccountID != "second" || turn.Code != http.StatusUnauthorized {
				t.Errorf("the lease is of %s, the chat on %s, and the lease before = %d", after.Assignment.AccountID, chat.AccountID, turn.Code)
			}
			if !server.SchedulerRef.Get().Exhausted(row.provider, "first") {
				t.Error("the next chat is given the account again")
			}
		})
	}
}

// A sandbox pays with the account of its lease and with nothing else: no other account, no paid way of the operator's, and none that it
// names itself.
func TestATurnByALeaseStaysOnItsAccount(t *testing.T) {
	const fable, sonnet = "claude-fable-5", "claude-sonnet-4-5"
	for _, row := range []struct {
		name, model string
		answers     []int // of the provider, and then 200
		gone        bool
		want        int
		asked       []string
	}{
		{"its account is at its limit", sonnet, []int{http.StatusTooManyRequests}, false, http.StatusTooManyRequests, []string{"key-claude:first"}},
		{"a moment's failure", sonnet, []int{http.StatusRequestTimeout}, false, http.StatusOK, []string{"key-claude:first", "key-claude:first"}},
		{"Fable, which the operator serves from AWS", fable, nil, false, http.StatusOK, []string{"key-claude:first"}},
		{"its account is gone", fable, nil, true, http.StatusServiceUnavailable, nil},
	} {
		t.Run(row.name, func(t *testing.T) {
			var asked []string
			answers := row.answers
			store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
			for _, id := range []string{"claude:first", "claude:second"} {
				if err := store.SaveStored(accounts.StoredCodexAccount{Email: id, Provider: accounts.ProviderClaude, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "key-" + id}}); err != nil {
					t.Fatal(err)
				}
			}
			ref, err := OpenAccountRef(store, agentclaude.Store{Dir: t.TempDir()}, nil)
			if err != nil {
				t.Fatal(err)
			}
			handler := leases(t, Server{AccountRef: ref, ClaudeUpstream: mustParseURL(t, "https://provider.test"), ClaudeFableAPIKey: "the-operators", FableBedrockPrimary: true,
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
					{AccountID: "claude:first", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1}, {AccountID: "claude:second", Provider: accounts.ProviderClaude, Headroom: 0.2, ShortHeadroom: 0.2}})),
				Bedrock: &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					asked = append(asked, "aws")
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
				})},
				Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					asked = append(asked, r.Header.Get("X-Api-Key"))
					status := http.StatusOK
					if len(answers) > 0 {
						status, answers = answers[0], answers[1:]
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"no more"}}`)), Request: r}, nil
				})}).Handler()
			r := newSessionLeaseRequest(t, "claude", row.model)
			r.Header.Set("X-Subrouter-Account-ID", "claude:second")
			_, lease, body := askForLease(t, handler, r)
			if lease.Assignment.AccountID != "claude:first" {
				t.Fatalf("the lease is of %q: %s", lease.Assignment.AccountID, body)
			}
			if row.gone {
				w := httptest.NewRecorder()
				remove := httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts?account=claude:first&confirm=claude:first", nil)
				remove.Header.Set("Authorization", "Bearer service-admin-token")
				if handler.ServeHTTP(w, remove); w.Code != http.StatusOK {
					t.Fatalf("the account is taken out: %d %s", w.Code, w.Body)
				}
			}
			got := turnByLease(handler, tokenOf(lease), "http://subrouter:31415/v1/messages", `{"model":"`+row.model+`","max_tokens":8,"messages":[]}`, "X-Subrouter-Account-ID", "claude:second")
			if got.Code != row.want || !slices.Equal(asked, row.asked) {
				t.Errorf("%d %s, and %v were asked; want %d and %v", got.Code, got.Body, asked, row.want, row.asked)
			}
		})
	}
}

// Nor with the operator's Azure, which answers for a login of Codex that is spent, or where a turn asks for it.
func TestATurnByALeaseGoesToNoAzure(t *testing.T) {
	var asked []string
	says := func(who string, status int) http.RoundTripper {
		return proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			asked = append(asked, who)
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"usage_limit_reached","message":"quota"}}`)), Request: r}, nil
		})
	}
	handler := leases(t, Server{Transport: says("OpenAI", http.StatusTooManyRequests), AzureCodex: &AzureCodexConfig{Transport: says("Azure", http.StatusOK),
		Endpoints: []AzureCodexEndpoint{{Name: "the-operators", BaseURL: mustParseURL(t, "https://azure.example.com/openai/v1"), APIKey: "the-operators"}}}}, login("ann@example.com", accounts.ProviderCodex)).Handler()
	lease, _ := issueSessionLease(t, handler, "codex", "gpt-5.4")
	for header, want := range map[string]int{"X-Nothing": http.StatusTooManyRequests, azureCodexForceHeader: http.StatusServiceUnavailable} {
		if got := turnByLease(handler, tokenOf(lease), lease.Pi.BaseURL+"/codex/responses", `{"model":"gpt-5.4"}`, header, "1"); got.Code != want || slices.Contains(asked, "Azure") {
			t.Errorf("with %s: %d %s, and %v were asked, want %d", header, got.Code, got.Body, asked, want)
		}
	}
}

// A subrouter before another one (ForwardSessionHeaders) tells it the chat of the lease, or the other would place each turn anew.
func TestAnotherSubrouterHearsTheChatOfALease(t *testing.T) {
	var heard string
	handler := leases(t, Server{Upstream: mustParseURL(t, "https://other.test"), ForwardSessionHeaders: true, Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		heard = r.Header.Get("X-Subrouter-Agent") + " " + r.Header.Get("X-Subrouter-Session")
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})}, login("ann@example.com", accounts.ProviderCodex)).Handler()
	lease, _ := issueSessionLease(t, handler, "codex", "gpt-5.4")
	if got := turnByLease(handler, tokenOf(lease), lease.Pi.BaseURL+"/codex/responses", `{"model":"gpt-5.4"}`); heard != "pi "+lease.SessionKey {
		t.Errorf("%d %s, and the other subrouter hears %q, want pi %s", got.Code, got.Body, heard, lease.SessionKey)
	}
}

// While the chat of one lease is written to a slow disk, that lease goes on, and others are made.
func TestASlowDiskHoldsUpNoOtherLease(t *testing.T) {
	store := newSessionLeaseStore()
	lease := sessionLease{ScopeKey: "scope", SessionKey: "chat", Provider: accounts.ProviderCodex, AccountID: "a"}
	first, err := store.put(lease, nil)
	if err != nil {
		t.Fatal(err)
	}
	lease.AccountID = "b"
	moved, err := store.put(lease, func() error { // the disk: what needs the store in here would wait for ever
		if _, err := store.resolve(first.Token); err != nil {
			t.Errorf("the lease before stops: %v", err)
		}
		if renewed, err := store.renew(first.ID, first.Token); err != nil || renewed.Token == first.Token {
			t.Errorf("the lease before is not renewed: %v", err)
		}
		if _, err := store.put(sessionLease{ScopeKey: "other", SessionKey: "other", Provider: accounts.ProviderCodex, AccountID: "a"}, nil); err != nil {
			t.Errorf("another chat gets no lease: %v", err)
		}
		return nil
	})
	if err != nil || moved.ID == first.ID || moved.AccountID != "b" {
		t.Errorf("after it the chat has the lease %+v, %v", moved, err)
	}
	if again, err := store.put(lease, func() error { return errors.New("written twice") }); err != nil || again.ID != moved.ID {
		t.Errorf("the same request again gets %+v, %v; want the lease that is there", again, err)
	}
}

func newSessionStore(t *testing.T) *session.Store {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func mustParseURL(t *testing.T, value string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

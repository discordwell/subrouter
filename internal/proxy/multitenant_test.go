package proxy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
	"github.com/discordwell/subrouter/internal/stackauth"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// hosted is a server of teams. The made-up provider answers a turn with the credential that it came with, and renews the logins of Codex.
type hosted struct {
	t        *testing.T
	registry *tenant.Registry
	handler  http.Handler
	renewsAs func(refresh string) (whose string) // as whom OpenAI gives a login back

	mu     sync.Mutex
	turns  []http.Header // that reached the provider
	tokens []string      // with which it was asked for a new login
}

func newHosted(t *testing.T) *hosted {
	h := &hosted{t: t, registry: tenant.NewRegistry(t.TempDir())}
	base := Server{
		Upstream: mustParseURL(t, "https://provider.test"), Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 4096,
		Accounts:   []accounts.Account{{ID: "operator@example.com", AuthMode: accounts.AuthModeOAuth, Token: "operators-login"}},
		AdminToken: "operators-admin-token", AccountImportToken: "operators-import-token", Transport: proxyRoundTripFunc(h.provider),
	}
	h.handler = (&MultiTenant{Base: base, Registry: h.registry}).Handler(base.Handler())
	return h
}

func (h *hosted) provider(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	answer := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r}
	switch body := r.Header.Get("Authorization"); {
	case strings.HasSuffix(r.URL.Path, "/oauth/token"):
		var asked struct {
			Token string `json:"refresh_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		h.tokens = append(h.tokens, asked.Token)
		jwt := h.renewsAs(asked.Token)
		if strings.Contains(jwt, "@") {
			jwt = proxyTestCodexJWT(jwt, "renewed", time.Now().Add(time.Hour))
		}
		body = fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"id_token":%q}`, jwt, "after-"+asked.Token, jwt)
		answer.Body = io.NopCloser(strings.NewReader(body))
	case strings.HasSuffix(r.URL.Path, "/usage"):
		return usageOKResponse(), nil
	default:
		h.turns = append(h.turns, r.Header.Clone())
		answer.Body = io.NopCloser(strings.NewReader(body))
	}
	return answer, nil
}

// team makes one with a key that may do everything.
func (h *hosted) team(name string) (id, key string) {
	h.t.Helper()
	created, key, err := h.registry.Create(name)
	if err != nil {
		h.t.Fatal(err)
	}
	return created.ID, key
}

func (h *hosted) codex(team string) accounts.CodexStore {
	return accounts.CodexStore{Dir: filepath.Join(h.registry.Dir(team), "codex", "accounts")}
}

// ask is a request from elsewhere.
func (h *hosted) ask(method, path, body string, header ...string) (int, string) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func newMultiTenantFixture(t *testing.T) (*tenant.Registry, http.Handler, func() string) {
	h := newHosted(t)
	return h.registry, h.handler, func() string { return h.turns[len(h.turns)-1].Get("Authorization") }
}

func writeTenantAPIKeyAccount(t *testing.T, registry *tenant.Registry, tenantID, email, apiKey string) {
	t.Helper()
	if err := (accounts.CodexStore{Dir: filepath.Join(registry.Dir(tenantID), "codex", "accounts")}).SaveStored(accounts.StoredCodexAccount{
		Email: email, Provider: accounts.ProviderCodex, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: apiKey}}); err != nil {
		t.Fatal(err)
	}
}

func doProxyRequest(t *testing.T, handler http.Handler, path, sessionID string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := requestFromHere(http.MethodPost, path, strings.NewReader(`{}`))
	if sessionID != "" {
		req.Header.Set("X-Subrouter-Session", sessionID)
	}
	for _, fn := range mutate {
		fn(req)
	}
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	return resp
}

// Two teams whose chats have one name share nothing. The operator makes them, each brings its own keys, and its turns go out on those
// alone, however it shows the team's key, which goes to no provider. A key that is given up ends at once, and another goes on.
func TestEachTeamHasItsOwnPool(t *testing.T) {
	h := newHosted(t)
	operator := []string{"Authorization", "Bearer operators-admin-token"}
	if code, body := h.ask("POST", "/_subrouter/tenants", `{"name":"stranger"}`); code != http.StatusUnauthorized {
		t.Fatalf("a stranger makes a team: %d %s", code, body)
	}
	made := func(path, name string) (id, key string) {
		t.Helper()
		code, body := h.ask("POST", path, `{"name":"`+name+`"}`, operator...)
		var answer struct {
			Tenant struct{ ID string }
			Key    string
		}
		if err := json.Unmarshal([]byte(body), &answer); code != http.StatusOK || err != nil || !tenant.ValidKeyFormat(answer.Key) {
			t.Fatalf("%s = %d %s", path, code, body)
		}
		return answer.Tenant.ID, answer.Key
	}
	ann, annsKey := made("/_subrouter/tenants", "ann")
	bob, bobsKey := made("/_subrouter/tenants", "bob")
	if code, list := h.ask("GET", "/_subrouter/tenants", "", operator...); code != http.StatusOK || !strings.Contains(list, ann) || !strings.Contains(list, bob) || strings.Contains(list, annsKey) {
		t.Errorf("the list of teams = %d %s, want both and no key", code, list)
	}
	for _, sent := range [][3]string{
		{annsKey, "/_subrouter/accounts", `{"provider":"openai-apikey","label":"one","apiKey":"sk-ann"}`},
		{annsKey, "/_subrouter/accounts", `{"provider":"openai-apikey","label":"two","apiKey":"sk-ann-2"}`},
		{bobsKey, "/_subrouter/account-import", `{"provider":"codex","codex":{"email":"apikey:bob","provider":"codex","auth":{"auth_mode":"apikey","OPENAI_API_KEY":"sk-bob"}}}`},
	} {
		if code, body := h.ask("POST", "/t/"+sent[0]+sent[1], sent[2]); code != http.StatusOK {
			t.Fatalf("a key is sent to %s: %d %s", sent[1], code, body)
		}
	}
	_, first := h.ask("POST", "/t/"+annsKey+"/v1/responses", `{}`, "X-Subrouter-Session", "a-chat")
	for range 3 {
		for _, turn := range []struct{ name, path, want, header, value string }{
			{"ann, by her address", "/t/" + annsKey, first, "X-Nothing", ""},
			{"bob, by his address", "/t/" + bobsKey, "Bearer sk-bob", "X-Nothing", ""},
			{"ann, as Claude Code shows it", "", first, "Authorization", "Bearer " + annsKey},
			{"bob, as a key", "", "Bearer sk-bob", "X-Api-Key", bobsKey},
			{"ann, twice", "/t/" + annsKey, first, "X-Api-Key", annsKey},
		} {
			if code, got := h.ask("POST", turn.path+"/v1/responses", `{}`, "X-Subrouter-Session", "a-chat", turn.header, turn.value); code != http.StatusOK || got != turn.want || !strings.HasPrefix(first, "Bearer sk-ann") {
				t.Errorf("%s = %d on %q, want %q", turn.name, code, got, turn.want)
			}
		}
	}
	for _, header := range h.turns {
		if all := fmt.Sprint(header); strings.Contains(all, annsKey) || strings.Contains(all, bobsKey) {
			t.Fatalf("the provider sees a team's key: %s", all)
		}
	}
	if code, body := h.ask("POST", "/t/"+annsKey+"/_subrouter/accounts", `{"provider":"anthropic-apikey","label":"claude","apiKey":"sk-ant-ann"}`); code != http.StatusOK {
		t.Fatalf("a key of Anthropic is sent: %d %s", code, body)
	}
	if code, body := h.ask("POST", "/t/"+annsKey+"/v1/messages", `{"model":"claude-opus-4-8","messages":[]}`); code != http.StatusOK || h.turns[len(h.turns)-1].Get("X-Api-Key") != "sk-ant-ann" {
		t.Errorf("ann's turn of Claude = %d %s, by %v", code, body, h.turns[len(h.turns)-1])
	}
	if code, body := h.ask("GET", "/t/"+bobsKey+"/_subrouter/accounts", ""); code != http.StatusOK || !strings.Contains(body, "apikey:bob") || !strings.Contains(body, `"auth_mode": "apikey"`) || strings.Contains(body, "openai-apikey") {
		t.Errorf("bob's accounts = %d %s", code, body)
	}
	if code, body := h.ask("GET", "/t/"+bobsKey+"/_subrouter/whoami", ""); code != http.StatusOK || !strings.Contains(body, bob) {
		t.Errorf("bob asks who he is = %d %s", code, body)
	}

	for _, there := range []bool{true, false} { // a page that was read a moment ago
		if code, body := h.ask("GET", "/t/"+bobsKey+"/_subrouter/usage-status", ""); code != http.StatusOK || strings.Contains(body, "apikey:bob") != there {
			t.Errorf("bob's page = %d %s, want his key on it: %v", code, body, there)
		}
		if code, body := h.ask("DELETE", "/t/"+bobsKey+"/_subrouter/accounts/apikey:bob", ""); (code == http.StatusOK) != there {
			t.Errorf("bob removes his key = %d %s", code, body)
		}
	}

	_, next := made("/_subrouter/tenants/"+ann+"/keys", "")
	teams, err := h.registry.List()
	if err != nil {
		t.Fatal(err)
	}
	prefix := teams[slices.IndexFunc(teams, func(team tenant.Tenant) bool { return team.ID == ann })].Keys[0].Prefix
	if code, body := h.ask("DELETE", "/_subrouter/tenants/"+ann+"/keys/"+prefix, "", operator...); code != http.StatusOK {
		t.Fatalf("ann's first key is given up: %d %s", code, body)
	}
	if code, body := h.ask("POST", "/t/"+annsKey+"/v1/responses", `{}`); code != http.StatusUnauthorized {
		t.Errorf("the key that was given up = %d %s", code, body)
	}
	if code, got := h.ask("POST", "/t/"+next+"/v1/responses", `{}`, "X-Subrouter-Session", "a-chat"); code != http.StatusOK || got != first {
		t.Errorf("the next key = %d on %q", code, got)
	}

	for _, id := range []string{"a-team", "b-team"} { // at Stack two may have one name
		key := "srt_" + strings.Repeat(id[:1], 32)
		if _, err := h.registry.EnsureExternal(id, "Acme", key, []tenant.Capability{tenant.CapabilityUse}); err != nil {
			t.Fatal(err)
		}
		writeTenantAPIKeyAccount(t, h.registry, id, "apikey:"+id, "sk-"+id)
		if code, got := h.ask("POST", "/t/"+key+"/v1/responses", `{}`); code != http.StatusOK || got != "Bearer sk-"+id {
			t.Errorf("a turn of the team %s = %d on %q", id, code, got)
		}
	}
}

// What a team's chat took waits a minute for the disk, and an update ends the server sooner than that.
func TestWhatATeamsChatTookOutlastsAnUpdate(t *testing.T) {
	h := newHosted(t)
	id, key := h.team("ann")
	writeTenantAPIKeyAccount(t, h.registry, id, "apikey:ann", "sk-ann")
	server := func() *MultiTenant {
		return &MultiTenant{Registry: h.registry, Base: Server{Upstream: mustParseURL(t, "https://provider.test"), Sessions: newSessionStore(t), MaxBodyBytes: 4096,
			Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
					Body: io.NopCloser(strings.NewReader(`{"id":"r","object":"response","status":"completed","model":"gpt-5.6-sol","output":[],"usage":{"input_tokens":1234,"output_tokens":5}}`))}, nil
			})}}
	}
	before := server()
	h.handler = before.Handler(before.Base.Handler())
	if code, body := h.ask("POST", "/t/"+key+"/v1/responses", `{"model":"gpt-5.6-sol","input":[]}`, "X-Subrouter-Session", "a-chat"); code != http.StatusOK {
		t.Fatalf("a turn: %d %s", code, body)
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	after := server()
	h.handler = after.Handler(after.Base.Handler())
	if code, body := h.ask("GET", "/t/"+key+"/_subrouter/sessions?session_id=a-chat", ""); code != http.StatusOK || !strings.Contains(body, `"input_tokens": 1234`) {
		t.Errorf("after an update the chat took: %d %s", code, body)
	}
}

// A key that opens nothing is refused, and its turn does not go to the operator's pool, also where there is no team yet and none any more.
func TestMultiTenantRejectsUnknownKeys(t *testing.T) {
	for _, teams := range []string{"none yet", "one", "the last one is deleted"} {
		h := newHosted(t)
		keys := []string{"srt_00000000000000000000000000000000"}
		if teams != "none yet" {
			id, key := h.team("alpha")
			if teams != "one" {
				_, retired := h.registry.RetireExternal(id)
				if _, err := h.registry.DeleteRetired(id); errors.Join(retired, err) != nil {
					t.Fatal(retired, err)
				}
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			inPath, _ := h.ask("POST", "/t/"+key+"/v1/responses", `{}`)
			inHeader := doProxyRequest(t, h.handler, "/v1/responses", "s", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }).Code
			if inPath != http.StatusUnauthorized || inHeader != http.StatusUnauthorized {
				t.Errorf("teams: %s. A key that opens nothing is answered with %d in the path and %d in the header, want 401", teams, inPath, inHeader)
			}
		}
		if code, _ := h.ask("POST", "/t/not-a-key/v1/responses", `{}`); code != http.StatusUnauthorized {
			t.Errorf("teams: %s. What is no key is answered with %d, want 401", teams, code)
		}
	}
}

// A build that takes no team's key is no good, and that a person ends the keys, or that strangers guess some, says nothing about it. A
// refused key was counted nowhere, so of a build that refused every team its supervisor heard that nobody had asked (2026-12-29).
func TestABuildThatRefusesEveryTeam(t *testing.T) {
	h := newHosted(t)
	keys, strangers := []string{}, []string{"srt_" + strings.Repeat("0", 32), "srt_" + strings.Repeat("1", 32)}
	for _, name := range []string{"alpha", "beta"} {
		id, key := h.team(name)
		writeTenantAPIKeyAccount(t, h.registry, id, "apikey:"+name, "sk-"+name)
		keys = append(keys, key)
	}
	// says is what a build that reads this list of teams says of itself, once two chats of each key have asked it three times.
	says := func(registry *tenant.Registry, keys []string, meanwhile func()) SettingsReport {
		base := Server{Upstream: mustParseURL(t, "https://provider.test"), Transport: proxyRoundTripFunc(h.provider), MaxBodyBytes: 1024, Traffic: NewTrafficStats(time.Now()), Lifecycle: NewLifecycle()}
		h.handler = (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
		time.Sleep(20 * time.Millisecond) // a file's time is that of the last tick
		meanwhile()
		for range 3 {
			for _, key := range keys {
				h.ask("POST", "/t/"+key+"/v1/responses", `{}`, "X-Subrouter-Session", "one")
				h.ask("POST", "/v1/responses", `{}`, "X-Subrouter-Session", "two", "Authorization", "Bearer "+key)
			}
		}
		return SettingsReport{Callers: base.Traffic.Callers()}
	}
	nothing := func() {}
	before := says(h.registry, keys, nothing)
	for _, row := range []struct {
		name      string
		registry  *tenant.Registry
		keys      []string
		meanwhile func()
		bad       bool
	}{
		{"a good build", h.registry, keys, nothing, false},
		{"a build that finds no team", tenant.NewRegistry(t.TempDir()), keys, nothing, true},
		{"strangers with made-up keys", h.registry, strangers, nothing, false},
		{"a person has ended every key", h.registry, keys, func() {
			for _, key := range keys {
				team, _, _, err := h.registry.ResolveCredential(key)
				if _, gone := h.registry.RevokeKey(team.ID, key); err != nil || gone != nil {
					t.Fatal(err, gone)
				}
			}
		}, false},
	} {
		is := Judge(before, ServedBy(before.Callers, nil), says(row.registry, row.keys, row.meanwhile), time.Minute)
		if (is.Fault != nil) != row.bad || row.name == "a good build" && !is.Serves {
			t.Errorf("%s: %v (it %s)", row.name, is.Fault, is.Says)
		}
	}
}

// A team hands out keys that may only use its pool, and one that may only manage it. A status line asks with the first which account
// serves its own chat, and gets no other chat of the team, since those hold email addresses. A POST for the states of the accounts renews
// every login (PATCHES §29).
func TestWhatATeamsKeyMay(t *testing.T) {
	const use, manage = "srt_11111111111111111111111111111111", "srt_22222222222222222222222222222222"
	const team = "6f0c2b1e-7d5a-4c1b-9e57-0a1b2c3d4e5f" // as Stack names one
	h := newHosted(t)
	// The list as the build before wrote it. A right that this one reads by another name would be none, and a key without any opens everything.
	list := fmt.Sprintf(`{"tenants":[{"id":%q,"name":"Team","keys":[{"hash":"%x","prefix":"srt_11111111","restricted":true,"capabilities":["use"]},`+
		`{"hash":"%x","prefix":"srt_22222222","restricted":true,"capabilities":["manage_accounts"]}]}]}`, team, sha256.Sum256([]byte(use)), sha256.Sum256([]byte(manage)))
	if err := os.WriteFile(h.registry.Path(), []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, h.registry, team, "apikey:a", "sk-team")
	chats, err := session.NewStore(filepath.Join(h.registry.Dir(team), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"chat-1", "chat-2"} {
		if _, err := chats.Put("claude", id, "account-of-"+id, id+"@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	const refused = http.StatusForbidden
	for _, row := range []struct {
		method, path, body string
		use, manage        int
	}{
		{"POST", "/v1/responses", `{}`, 200, refused},
		{"POST", "/_subrouter/leases", `{"provider":"codex","sessionId":"s"}`, 200, refused},
		{"POST", "/_subrouter/leases/lease_missing/events", `{"outcome":"success"}`, 404, refused},
		{"POST", "/internal/v1/session-leases", `{}`, 400, refused},
		{"POST", "/internal/v1/session-leases/lease_missing/renew", "", 401, refused}, // with no lease in it
		{"GET", "/_subrouter/accounts", "", 200, 200},
		{"GET", "/_subrouter/usage-status", "", 200, 200},
		{"GET", "/_subrouter/account-status", "", 200, 200},
		{"POST", "/_subrouter/account-status", "", refused, 200},
		{"POST", "/_subrouter/usage-status", "", refused, 405},
		{"POST", "/_subrouter/reload-accounts", "", refused, 200},
		{"POST", "/_subrouter/accounts", `{"provider":"openai-apikey","label":"work","apiKey":"sk-test"}`, refused, 200},
		{"DELETE", "/_subrouter/accounts/missing", "", refused, 404},
		{"POST", "/_subrouter/account-import", `{}`, refused, 400},
		{"POST", "/_subrouter/qwen-console", `{`, refused, 400},
		{"GET", "/_subrouter/sessions?agent_type=claude&session_id=chat-1", "", 200, 200},
		{"GET", "/_subrouter/sessions?agent_type=claude&session_id=", "", refused, 200},
		{"GET", "/_subrouter/sessions", "", refused, 200},
		{"DELETE", "/_subrouter/sessions?agent_type=claude&session_id=chat-1", "", refused, 204},
		{"GET", "/_subrouter/transcripts", "", 404, 404},
		{"GET", "/_subrouter/dashboard", "", 404, 404},
	} {
		for key, want := range map[string]int{use: row.use, manage: row.manage} {
			code, body := h.ask(row.method, "/t/"+key+row.path, row.body)
			if code != want {
				t.Errorf("%s %s with the key %.6s = %d %s, want %d", row.method, row.path, key, code, body, want)
			}
			if strings.HasSuffix(row.path, "session_id=chat-1") && row.method == "GET" && (!strings.Contains(body, "chat-1") || strings.Contains(body, "chat-2")) {
				t.Errorf("who asks for one chat gets %s", body)
			}
		}
	}
}

// What a team sends of its logins. Its server renews one of Codex as it takes it, so it alone has it from then on and knows whose it is.
// It asks for that only when it will take the login, since the token is good once. A name that is part of another account's name is not
// that account: "team" can be added beside "team-2", and a repair of ann@example.com does not touch joann@example.com (found 2026-12-28).
func TestATeamSendsALoginOfCodex(t *testing.T) {
	const ann, bob, joann = "ann@example.com", "bob@example.com", "joann@example.com"
	jwt := func(whose string) string {
		if !strings.Contains(whose, "@") {
			return whose
		}
		return proxyTestCodexJWT(whose, "sent", time.Now().Add(time.Hour))
	}
	stored := func(id, whose string) accounts.StoredCodexAccount {
		return accounts.StoredCodexAccount{Email: id, Provider: accounts.ProviderCodex, OAuthCredentialOrigin: accounts.CodexOAuthOriginServerAttested, Auth: accounts.CodexAuthFile{AuthMode: "chatgpt",
			Tokens: &accounts.CodexTokens{AccessToken: jwt(whose), RefreshToken: "old", IDToken: jwt(whose), AccountID: "workspace"}}}
	}
	for _, row := range []struct {
		name             string
		there, whose     string // the account that is there, and whose it is
		id, who, repairs string // what is sent
		back             string // as whom OpenAI renews it, if not as who it was
		want             int
		asked            bool   // whether OpenAI was
		has              string // the login that is there then: under which name, whose, and whether it is the new one
	}{
		{name: "a new one", id: "hosted#blue", who: ann, want: 200, asked: true, has: "hosted#blue " + ann + " after-sent"},
		{name: "one that is there", there: "blue", whose: ann, id: "blue", who: ann, want: 409, has: "blue " + ann + " old"},
		{name: "one that is there under another name", there: "blue", whose: ann, who: ann, want: 409, has: "blue " + ann + " old"},
		{name: "a repair", there: "blue", whose: ann, id: "blue", repairs: "blue", who: ann, want: 200, asked: true, has: "blue " + ann + " after-sent"},
		{name: "a repair with somebody else's", there: "blue", whose: ann, id: "blue", repairs: "blue", who: bob, want: 409, has: "blue " + ann + " old"},
		{name: "another name that is longer", there: "team-2", whose: bob, id: "team", who: ann, want: 200, asked: true, has: "team " + ann + " after-sent"},
		{name: "another login under the same name", there: "team", whose: bob, id: "team", who: ann, want: 409, has: "team " + bob + " old"},
		{name: "a repair of a part of a name", there: joann, whose: joann, id: ann, repairs: ann, who: joann, want: 409, has: joann + " " + joann + " old"},
		{name: "a repair in other capitals", there: joann, whose: joann, id: "JoAnn@example.com", repairs: "JoAnn@example.com", who: joann, want: 200, asked: true, has: joann + " " + joann + " after-sent"},
		{name: "a repair of another than it names", there: "blue", whose: ann, id: "blue", repairs: "green", who: ann, want: 409, has: "blue " + ann + " old"},
		{name: "one that does not say whose it is", id: "blue", who: "nobody", want: 400},
		{name: "one that comes back so", id: "blue", who: ann, back: "nobody", want: 400, asked: true},
		{name: "one that comes back as somebody else's", id: "blue", who: ann, back: bob, want: 400, asked: true},
	} {
		h := newHosted(t)
		h.renewsAs = func(string) string { return cmp.Or(row.back, row.who) }
		team, key := h.team("team")
		if row.there != "" {
			if err := h.codex(team).SaveStored(stored(row.there, row.whose)); err != nil {
				t.Fatal(err)
			}
		}
		body, _ := json.Marshal(map[string]any{"provider": "codex", "accountId": row.id, "targetAccountID": row.repairs, "label": "Ours", "oauthCredentialOrigin": "interactive-import",
			"tokens": map[string]string{"accessToken": "a", "refreshToken": "sent", "idToken": jwt(row.who), "accountID": "workspace"}})
		code, answer := h.ask("POST", "/t/"+key+"/_subrouter/accounts", string(body))
		all, err := h.codex(team).ListStored()
		has := []string{}
		for _, account := range all {
			has = append(has, account.Email+" "+account.LoginEmail()+" "+account.Auth.Tokens.RefreshToken)
			if account.OAuthCredentialOrigin != accounts.CodexOAuthOriginServerAttested {
				t.Errorf("%s: the server believes a login to be %s", row.name, account.OAuthCredentialOrigin)
			}
		}
		if code != row.want || err != nil || row.has != "" && !slices.Contains(has, row.has) || row.has == "" && len(has) != 0 || (len(h.tokens) > 0) != row.asked {
			t.Errorf("%s: %d %s; the team has %q (%v) and OpenAI was asked with %q, want %d and %q", row.name, code, answer, has, err, h.tokens, row.want, row.has)
		}
		if row.name == "a new one" {
			if code, list := h.ask("GET", "/t/"+key+"/_subrouter/accounts", ""); code != 200 || !strings.Contains(list, `"hosted#blue"`) || !strings.Contains(list, `"Ours"`) || !strings.Contains(list, ann) {
				t.Errorf("the list of accounts = %d %s, want its id, its label and its address", code, list)
			}
			if code, got := h.ask("POST", "/t/"+key+"/v1/responses", `{}`); code != 200 || got == "Bearer a" {
				t.Errorf("a turn on it = %d with %q, want the renewed login", code, got)
			}
		}
	}
	// By the other door, from somebody who signed in on their own machine.
	h := newHosted(t)
	h.renewsAs = func(string) string { return ann }
	team, key := h.team("team")
	sent := stored(ann, ann)
	sent.OAuthCredentialOrigin, sent.Auth.Tokens.RefreshToken = accounts.CodexOAuthOriginInteractiveImport, "sent"
	body, _ := json.Marshal(map[string]any{"provider": "codex", "codex": sent})
	code, answer := h.ask("POST", "/t/"+key+"/_subrouter/account-import", string(body))
	if all, err := h.codex(team).ListStored(); code != 200 || err != nil || len(all) != 1 || all[0].Auth.Tokens.RefreshToken != "after-sent" || all[0].OAuthCredentialOrigin != accounts.CodexOAuthOriginServerAttested {
		t.Errorf("an import = %d %s, and %+v is there (%v)", code, answer, all, err)
	}
}

// What a team calls an account is printed in terminals and stands in the names of files, and a field that this server does not know may
// hold a secret that nobody expects here.
func TestWhatATeamMaySendOfAKey(t *testing.T) {
	h := newHosted(t)
	team, key := h.team("team")
	for _, row := range []struct {
		name, id, label, more string
		want                  int
	}{
		{"a label with an escape code", "safe", "unsafe\\u001b[31m", "}", 400},
		{"a name with a line break", "unsafe\\nname", "work", "}", 400},
		{"a label of too many bytes", "safe", strings.Repeat("é", 161), "}", 400},
		{"an unknown field", "safe", "work", `,"refreshToken":"secret"}`, 400},
		{"two at once", "safe", "work", "}{}", 400},
		{"a repair of another", "safe", "work", `,"targetAccountID":"other"}`, 409},
		{"as many bytes as there may be", "safe", strings.Repeat("é", 160), "}", 200},
		{"a repair", "safe", "work", `,"targetAccountID":"safe"}`, 200},
	} {
		before, _ := h.codex(team).ListStored()
		code, body := h.ask("POST", "/t/"+key+"/_subrouter/accounts", `{"provider":"openai-apikey","accountId":"`+row.id+`","label":"`+row.label+`","apiKey":"sk-test"`+row.more)
		if after, err := h.codex(team).ListStored(); code != row.want || err != nil || code != 200 && len(after) != len(before) {
			t.Errorf("%s = %d %s, want %d, and %d accounts are there (%v)", row.name, code, body, row.want, len(after), err)
		}
	}
}

// A team's logins lie in its own folder, those of Kimi and at Alibaba too. One may be of the person that runs the daemon: its renewal is the team's, the
// login of their own Codex stays, and the one of their own Kimi serves nobody. A team's logins come before its keys from the first chat on.
func TestATeamsLoginsAreNotThoseOfTheDaemonsUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	const ann = "ann@example.com"
	token := func(name string, lasts time.Duration) string {
		return proxyTestCodexJWT(ann, name, time.Now().Add(lasts))
	}
	own := map[string]string{
		".codex/auth.json":                 fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"refresh_token":"own","id_token":%q,"account_id":"workspace"}}`, token("own", time.Hour), token("id", time.Hour)),
		".kimi/credentials/kimi-code.json": `{"access_token":"own","refresh_token":"own","expires_at":4102444800}`,
	}
	for file, body := range own {
		path := filepath.Join(home, file)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	h := newHosted(t)
	h.renewsAs = func(string) string { return ann }
	team, key := h.team("team")
	writeTenantAPIKeyAccount(t, h.registry, team, "apikey:a", "sk-team")
	if err := h.codex(team).SaveStored(accounts.StoredCodexAccount{Email: ann, Provider: accounts.ProviderCodex, OAuthCredentialOrigin: accounts.CodexOAuthOriginServerAttested, Auth: accounts.CodexAuthFile{AuthMode: "chatgpt",
		Tokens: &accounts.CodexTokens{AccessToken: token("old", -time.Hour), RefreshToken: "old", IDToken: token("id", time.Hour), AccountID: "workspace"}}}); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.ask("GET", "/t/"+key+"/_subrouter/accounts", ""); code != 200 || len(h.tokens) != 0 {
		t.Errorf("a look at the accounts = %d, and it renews %v", code, h.tokens)
	}
	if code, got := h.ask("POST", "/t/"+key+"/v1/responses", `{}`); code != 200 || got == "Bearer sk-team" {
		t.Errorf("the first chat = %d on %q, want the login", code, got)
	}
	if now, _, err := h.codex(team).FindStoredKey(ann); err != nil || now.Auth.Tokens == nil || now.Auth.Tokens.RefreshToken != "after-old" {
		t.Fatalf("the team's login was not renewed: %+v, %v", now.Auth.Tokens, err)
	}
	if code, body := h.ask("POST", "/t/"+key+"/_subrouter/account-import", `{"provider":"kimi","kimi":{"label":"work","credential":{"access_token":"a","refresh_token":"r","expires_at":"2100-01-01T00:00:00Z","oauth_device_id":"d"}}}`); code != 200 {
		t.Fatalf("a login of Kimi = %d %s", code, body)
	}
	if code, body := h.ask("POST", "/t/"+key+"/_subrouter/account-import", `{"provider":"qwen-token","codex":{"email":"qwen-token:work","auth":{"auth_mode":"apikey","OPENAI_API_KEY":"sk-sp"}}}`); code != 200 {
		t.Fatalf("a key of Qwen = %d %s", code, body)
	}
	if code, body := h.ask("POST", "/t/"+key+"/_subrouter/qwen-console", `{"account_id":"qwen-token:work","credential":{"access_token":"a"}}`); code != http.StatusNoContent {
		t.Fatalf("a sign-in at Alibaba = %d %s", code, body)
	}
	if there, err := agentqwen.HasConsoleCredentialIn(agentqwen.ConsoleRootForStore(h.codex(team)), "qwen-token:work"); err != nil || !there {
		t.Errorf("the team's sign-in at Alibaba is not in its folder: %v", err)
	}
	if files, err := os.ReadDir(filepath.Join(h.registry.Dir(team), "kimi")); err != nil || len(files) == 0 {
		t.Errorf("the team's login of Kimi is not in its folder: %v", err)
	}
	if _, list := h.ask("GET", "/t/"+key+"/_subrouter/accounts", ""); !strings.Contains(list, "kimi-subscription:work") || strings.Contains(list, `"kimi-code"`) {
		t.Errorf("the team's accounts are %s", list)
	}
	for file, body := range own {
		if now, err := os.ReadFile(filepath.Join(home, file)); err != nil || string(now) != body {
			t.Errorf("%s of the daemon's user is now %s, %v", file, now, err)
		}
	}
}

// Until 2026-12-29 a tenant's server was a copy of the operator's with some fields cleared. So a shared proxy token refused every
// turn of every tenant, a tenant's key spent the operator's AWS, Azure and Fable keys, and the health page named the operator's
// account. And a tenant's turn ended at the first bad answer of the provider, where the operator's waits. The operator here has
// everything that serve can give.
func TestATenantHasNothingOfTheOperators(t *testing.T) {
	var mu sync.Mutex
	spent, stumble := map[string]int{}, true
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		spent[r.Header.Get("X-Api-Key")+r.Header.Get("Authorization")]++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case stumble:
			stumble = false
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"upstream connect error"}}`)
		case strings.Contains(string(body), "fable"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"no more"}}`)
		default:
			_, _ = io.WriteString(w, `{"input_tokens":1}`)
		}
	}))
	t.Cleanup(provider.Close)
	operators := func(name string) http.RoundTripper {
		return proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			spent[name]++
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})
	}
	named, _ := namedTokenServer(t)
	base := Server{
		ClaudeUpstream: mustParseURL(t, provider.URL), CodexUpstream: mustParseURL(t, provider.URL), Sessions: newSessionStore(t),
		Scheduler: selectacct.NewScheduler(nil), MaxBodyBytes: 1 << 20,
		Accounts:        []accounts.Account{{ID: "operator@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "operators-key"}},
		LocalProxyToken: "shared-proxy-token", AdminToken: "shared-admin-token", AccessTokens: named.AccessTokens,
		IdentityAccountID: "operator@example.com", IdentityPinRequired: true,
		ClaudeFableAPIKey: "operators-fable-key", FableBedrockPrimary: true,
		Bedrock: &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: operators("aws")},
		AzureCodex: &AzureCodexConfig{Transport: operators("azure"), Endpoints: []AzureCodexEndpoint{
			{Name: "operators-azure", BaseURL: mustParseURL(t, "https://azure.example.com/openai/v1"), APIKey: "operators-azure-key"},
		}},
	}
	waitsFor(time.Second).on(&base)
	base.AutoResetStateDir = t.TempDir() // where it also stands which account the operator put first, by its name alone
	if err := base.keepFirst(selectacct.ScoreKey(accounts.ProviderClaude, "claude-key"), &First{By: "operator", Until: time.Now().Add(time.Hour)}, time.Now()); err != nil {
		t.Fatal(err)
	}
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := (accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}).SaveStored(accounts.StoredCodexAccount{
		Email: "claude-key", Provider: accounts.ProviderClaude, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-tenant"},
	}); err != nil {
		t.Fatal(err)
	}
	multi := &MultiTenant{Base: base, Registry: registry}
	handler := multi.Handler(base.Handler())
	ask := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/t/"+key+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if path != "/v1/responses" {
			r.Header.Set("X-Claude-Code-Session-Id", "a-chat")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	if got := ask(http.MethodPost, "/v1/messages/count_tokens", `{"model":"claude-sonnet-4-5","messages":[]}`); got.Code != http.StatusOK {
		t.Errorf("a turn at a bad moment of the provider = %d %q", got.Code, got.Body)
	}
	for _, page := range []string{"/_subrouter/health", "/_subrouter/usage-status"} {
		if got := ask(http.MethodGet, page, ""); got.Code != http.StatusOK || strings.Contains(got.Body.String(), "operator") {
			t.Errorf("%s = %d %s", page, got.Code, got.Body)
		}
	}
	ask(http.MethodPost, "/bedrock/model/anthropic.claude/invoke", `{}`)
	ask(http.MethodPost, "/v1/messages", `{"model":"claude-fable-5-2","max_tokens":1,"messages":[]}`)
	ask(http.MethodPost, "/v1/responses", `{"model":"gpt-5.4","input":[]}`)
	mu.Lock()
	if stumble || spent["sk-tenant"] < 2 {
		t.Errorf("the provider was asked %d times on the tenant's key", spent["sk-tenant"])
	}
	for with := range spent {
		if with != "sk-tenant" {
			t.Errorf("a tenant's request went out on %q", with)
		}
	}
	mu.Unlock()
	// Whether an operator ever made an administrator's token says nothing about a tenant's passes.
	if got := ask(http.MethodPost, "/internal/v1/session-leases", `{}`); got.Code != http.StatusBadRequest {
		t.Errorf("an empty question for a pass = %d %q", got.Code, got.Body)
	}
}

// What the operator has set for the whole server holds for its teams. With --require-session-leases none has a turn without a lease. And a
// worker that leaves for an update gives a team's sandbox no lease, which would end with it, nor does it end before a renewal of a team's
// login is written down, which would end that login: both go by the operator's Lifecycle.
func TestWhatHoldsForTheServerHoldsForItsTeams(t *testing.T) {
	leaves := NewLifecycle()
	leaves.Drain()
	for path, row := range map[string]struct {
		base Server
		want int
	}{
		"/v1/responses":               {Server{RequireSessionLease: true}, http.StatusUnauthorized},
		"/internal/v1/session-leases": {Server{Lifecycle: leaves}, http.StatusServiceUnavailable},
	} {
		h := newHosted(t)
		_, key := h.team("team")
		h.handler = (&MultiTenant{Base: row.base, Registry: h.registry}).Handler(row.base.Handler())
		if code, body := h.ask("POST", "/t/"+key+path, `{}`); code != row.want {
			t.Errorf("%s = %d %s, want %d", path, code, body, row.want)
		}
	}
}

const (
	testStackKeySecret         = "0123456789abcdef0123456789abcdef"
	testStackTenantDeleteToken = "0123456789abcdef0123456789abcdef-delete"
)

type fakeStackVerifier struct {
	claims stackauth.Claims
	err    error
}

func (f fakeStackVerifier) Verify(context.Context, string) (stackauth.Claims, error) {
	return f.claims, f.err
}

type fakeStackTeams struct {
	teams []stackauth.Team
	err   error
}

func (f fakeStackTeams) ListTeams(context.Context, string) ([]stackauth.Team, error) {
	return f.teams, f.err
}

type signalLogWriter struct {
	match string
	seen  chan struct{}
}

func (w signalLogWriter) Write(body []byte) (int, error) {
	if strings.Contains(string(body), w.match) {
		select {
		case w.seen <- struct{}{}:
		default:
		}
	}
	return len(body), nil
}

// Sign-in and deletion let the same people in: the service with the control token, for somebody who is in the team. A sign-in gives the
// same key each time, which may do what was asked for and no more.
func TestWhoMaySignInOrDeleteATeam(t *testing.T) {
	member := fakeStackVerifier{claims: stackauth.Claims{Subject: "ann", ProjectID: "project", SelectedTeamID: "team"}}
	elsewhere := fakeStackVerifier{claims: stackauth.Claims{Subject: "ann", ProjectID: "project", SelectedTeamID: "other"}}
	both := fakeStackTeams{teams: []stackauth.Team{{ID: "other"}, {ID: "team", DisplayName: "The Team"}}}
	for _, row := range []struct {
		name            string
		person          fakeStackVerifier
		teams           fakeStackTeams
		body            string
		control         string
		bearer          string
		signIn, deletes int
		called          string
	}{
		{name: "a member", person: member, body: `{"teamId":"team","teamName":"Acme"}`, signIn: http.StatusOK, deletes: http.StatusOK, called: "Acme"},
		{name: "a member who may use it alone", person: member, body: `{"teamId":"team","capabilities":["use"]}`, signIn: http.StatusOK, deletes: http.StatusOK, called: "team"},
		{name: "a right that nobody knows", person: member, body: `{"teamId":"team","capabilities":["use","root"]}`, signIn: http.StatusBadRequest, deletes: http.StatusOK},
		{name: "without the service", person: member, control: "somebody", signIn: http.StatusUnauthorized, deletes: http.StatusUnauthorized},
		{name: "without a person", person: member, bearer: "Bearer ", signIn: http.StatusUnauthorized, deletes: http.StatusUnauthorized},
		{name: "a token that Stack does not know", person: fakeStackVerifier{err: errors.New("bad token")}, signIn: http.StatusUnauthorized, deletes: http.StatusUnauthorized},
		{name: "of another team", person: elsewhere, teams: fakeStackTeams{teams: both.teams[:1]}, signIn: http.StatusForbidden, deletes: http.StatusForbidden},
		{name: "of both teams", person: elsewhere, teams: both, signIn: http.StatusOK, deletes: http.StatusOK, called: "The Team"},
		{name: "Stack does not answer", person: elsewhere, teams: fakeStackTeams{err: errors.New("no answer")}, signIn: http.StatusServiceUnavailable, deletes: http.StatusServiceUnavailable},
		{name: "a team's id that is a path", person: member, body: `{"teamId":"../other"}`, signIn: http.StatusBadRequest, deletes: http.StatusBadRequest},
		{name: "a name with a line break", person: member, body: `{"teamId":"team","teamName":"Acme\nroot"}`, signIn: http.StatusBadRequest, deletes: http.StatusOK},
		{name: "a name without an end", person: member, body: `{"teamId":"team","teamName":"` + strings.Repeat("x", 321) + `"}`, signIn: http.StatusBadRequest, deletes: http.StatusOK},
	} {
		t.Run(row.name, func(t *testing.T) {
			server := func(team bool) (*tenant.Registry, func(method, path, header string) *httptest.ResponseRecorder) {
				registry, base := tenant.NewRegistry(t.TempDir()), Server{MaxBodyBytes: 1024, AdminToken: "the-operators"}
				if team {
					if _, err := registry.EnsureExternal("team", "Acme", "srt_"+testStackKeySecret, []tenant.Capability{tenant.CapabilityUse}); err != nil {
						t.Fatal(err)
					}
				}
				handler := (&MultiTenant{
					Base: base, Registry: registry, PublicURL: "https://sr.example.com", StackVerifier: row.person, StackTeams: row.teams,
					StackTenantKeySecret: []byte(testStackKeySecret), StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
				}).Handler(base.Handler())
				return registry, func(method, path, header string) *httptest.ResponseRecorder {
					request := httptest.NewRequest(method, path, strings.NewReader(cmp.Or(row.body, `{"teamId":"team"}`)))
					request.Header.Set("Authorization", cmp.Or(row.bearer, "Bearer stack-access"))
					request.Header.Set(header, cmp.Or(row.control, testStackTenantDeleteToken))
					answer := httptest.NewRecorder()
					handler.ServeHTTP(answer, request)
					return answer
				}
			}
			there := func(registry *tenant.Registry) bool {
				_, there, err := registry.Find("team")
				if err != nil {
					t.Fatal(err)
				}
				return there
			}
			registry, ask := server(false)
			signIn := func() (key string) {
				answer := ask(http.MethodPost, "/_subrouter/auth/stack", "X-Subrouter-Stack-Control-Token")
				if answer.Code != row.signIn || there(registry) != (answer.Code == http.StatusOK) {
					t.Errorf("a sign-in is answered with %d, want %d; the team is there: %v", answer.Code, row.signIn, there(registry))
				}
				var got struct{ TenantName, TenantKey, ProxyURL string }
				if answer.Code == http.StatusOK && (json.Unmarshal(answer.Body.Bytes(), &got) != nil || got.TenantName != row.called || got.ProxyURL != "https://sr.example.com/t/"+got.TenantKey || answer.Header().Get("Cache-Control") != "no-store") {
					t.Errorf("a sign-in gives %s (%v)", answer.Body, answer.Header())
				}
				return got.TenantKey
			}
			// A team has its key in its settings, so each build has to make the same of the secret, the project, the rights and the team.
			if key := signIn(); key != signIn() || strings.Contains(row.body, `["use"]`) && key != "srt_d9de14c54208581d05a635bc4cfafec1" {
				t.Errorf("the next sign-in gives another key than %s, or this build another one than those before", key)
			} else if key != "" {
				manages := map[bool]int{false: http.StatusOK, true: http.StatusForbidden}[strings.Contains(row.body, "capabilities")]
				if got := ask(http.MethodPost, "/t/"+key+"/_subrouter/reload-accounts", "X-Nothing").Code; got != manages {
					t.Errorf("a command of its key is answered with %d, want %d", got, manages)
				}
				if got := ask(http.MethodGet, "/t/"+key+"/_subrouter/accounts", "X-Nothing").Code; got != http.StatusOK {
					t.Errorf("its key reads the accounts: %d", got)
				}
			}
			registry, ask = server(true)
			if answer := ask(http.MethodDelete, "/_subrouter/auth/stack/tenant", "X-Subrouter-Tenant-Delete-Token"); answer.Code != row.deletes || there(registry) != (answer.Code != http.StatusOK) {
				t.Errorf("a deletion is answered with %d, want %d; the team is there: %v", answer.Code, row.deletes, there(registry))
			}
		})
	}
}

// Until August 2026 upstream gave a team a key that named no rights. A server from then may still have such keys on its list. They open
// nothing, unless its operator lets them (--stack-legacy-key-grace): then everything of the team until one day, which no later start
// puts off.
func TestAStackKeyThatNamesNoRightsOpensNothingWithoutItsGrace(t *testing.T) {
	key, err := tenant.DeriveKey([]byte(testStackKeySecret), "project", "team")
	if err != nil {
		t.Fatal(err)
	}
	const day = 24 * time.Hour
	for name, row := range map[string]struct {
		began time.Duration // before now, was the first start with a grace of 30 days
		opens bool
	}{"no grace": {}, "within the grace": {29 * day, true}, "after it": {31 * day, false}} {
		dir := t.TempDir()
		list := `{"tenants":[{"id":"team","name":"Acme","keys":[{"hash":"` + tenant.HashKey(key) + `","prefix":"` + key[:12] + `"}]}]}` // as upstream wrote it then
		if err := os.WriteFile(filepath.Join(dir, "tenants.json"), []byte(list), 0o600); err != nil {
			t.Fatal(err)
		}
		registry, base := tenant.NewRegistry(dir), Server{MaxBodyBytes: 1024}
		tenants := &MultiTenant{Base: base, Registry: registry, StackProjectID: "project", StackTenantKeySecret: []byte(testStackKeySecret)}
		if row.began > 0 {
			_, first := registry.LegacyKeysUntil(time.Now().Add(-row.began), 30*day)
			if tenants.LegacyKeysUntil, err = registry.LegacyKeysUntil(time.Now(), 60*day); err != nil || first != nil {
				t.Fatal(first, err)
			}
		}
		handler := tenants.Handler(base.Handler())
		for _, path := range []string{"/_subrouter/whoami", "/_subrouter/accounts", "/_subrouter/sessions"} { // the last one is for who manages the team
			want := map[bool]int{true: http.StatusOK, false: http.StatusUnauthorized}[row.opens]
			if code := serveCode(handler, http.MethodGet, "/t/"+key+path, "198.51.100.7:5555", nil); code != want {
				t.Errorf("%s: %s answers the key with %d, want %d", name, path, code, want)
			}
		}
	}
	if _, err := tenant.NewRegistry(t.TempDir()).LegacyKeysUntil(time.Now(), 91*day); err == nil {
		t.Error("a grace of more than 90 days is taken")
	}
}

// Upstream's own service moves a team's keys here in three steps: they count all together or not at all, whatever is in between, a
// restart too, and can be taken out again without touching what the team had. A login does not come this way.
func TestATeamsKeysMoveInTogetherOrNotAtAll(t *testing.T) {
	registry, server := tenant.NewRegistry(t.TempDir()), Server{MaxBodyBytes: 1 << 16}
	handler := (&MultiTenant{Base: server, Registry: registry}).Handler(server.Handler())
	team, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	ask := func(method, path, body string) (int, string) {
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, httptest.NewRequest(method, "/t/"+key+"/_subrouter/accounts"+path, strings.NewReader(body)))
		return answer.Code, answer.Body.String()
	}
	has := func() string {
		code, body := ask(http.MethodGet, "", "")
		var rows []AccountStatus
		if err := json.Unmarshal([]byte(body), &rows); err != nil {
			t.Fatalf("%d %s: %v", code, body, err)
		}
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		slices.Sort(ids)
		return strings.Join(ids, " ")
	}
	if code, body := ask(http.MethodPost, "", `{"provider":"openai-apikey","accountId":"theirs","label":"Theirs","apiKey":"sk-theirs"}`); code != http.StatusOK {
		t.Fatalf("a key of the team: %d %s", code, body)
	}
	oneKey := func(id string) string {
		return `{"provider":"anthropic-apikey","accountId":"` + id + `","label":"Shared","apiKey":"sk-` + id + `"}`
	}
	for _, step := range []struct {
		path, body string
		code       int
		says       string // a part of the answer
		has        string
	}{
		{"stage", `{"migrationId":"m1","accounts":[` + oneKey("a") + `,` + oneKey("b") + `]}`, 200, `"accountIds"`, "theirs"},
		{"stage", `{"migrationId":"m1","accounts":[` + oneKey("a") + `,` + oneKey("c") + `]}`, 200, `"c"`, "theirs"}, // in place of the first
		{"stage", `{"migrationId":"m2","accounts":[` + oneKey("a") + `]}`, 409, "stage migration accounts", "theirs"},
		{"stage", `{"migrationId":"m2","accounts":[` + oneKey("theirs") + `]}`, 409, "stage migration accounts", "theirs"},
		{"stage", `{"migrationId":"../m2","accounts":[` + oneKey("d") + `]}`, 409, "stage migration accounts", "theirs"},
		{"stage", `{"migrationId":"m2","accounts":[{"provider":"codex","accountId":"d","label":"Theirs","tokens":{"accessToken":"a","refreshToken":"r","idToken":"i"}}]}`, 400, "server-attested", "theirs"},
		{"activate", `{"migrationId":"m1","accountIds":["a"]}`, 409, "activate migration accounts", "theirs"},
		{"activate", `{"migrationId":"m1","accountIds":["c","a"]}`, 200, `"activated"`, "a c theirs"},
		{"activate", `{"migrationId":"m1","accountIds":["c","a"]}`, 200, `"activated"`, "a c theirs"}, // the answer to the first was lost
		{"stage", `{"migrationId":"m1","accounts":[` + oneKey("a") + `]}`, 409, "stage migration accounts", "a c theirs"},
		{"rollback", `{"migrationId":"m1"}`, 200, `"rolledBack": true`, "theirs"},
		{"rollback", `{"migrationId":"m1"}`, 200, `"rolledBack": true`, "theirs"},
	} {
		code, body := ask(http.MethodPost, "/migration/"+step.path, step.body)
		if code != step.code || !strings.Contains(body, step.says) || has() != step.has {
			t.Fatalf("%s %s: %d %s, and the team has %q, want %d and %q", step.path, step.body, code, body, has(), step.code, step.has)
		}
		handler = (&MultiTenant{Base: server, Registry: registry}).Handler(server.Handler()) // another worker goes on
	}
	left, _ := os.ReadDir(filepath.Join(registry.Dir(team.ID), "codex", "accounts", ".migration-batches"))
	if len(left) != 0 {
		t.Errorf("a migration that was taken back leaves %v", left)
	}
}

// Whatever is in the way, a tenant that is to be deleted goes as soon as it is out of the way, also after a new start.
func TestATenantGoesOnceNothingIsInTheWay(t *testing.T) {
	inTheWay := func(t *testing.T, path string, unreadable bool) (clear func()) {
		aside := path + ".aside"
		there := os.Rename(path, aside) == nil
		put := func() error { return os.WriteFile(path, []byte("in the way"), 0o600) }
		if unreadable {
			put = func() error { return os.Symlink(t.TempDir(), path) }
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), put()); err != nil {
			t.Fatal(err)
		}
		return func() {
			back := func() error { return os.Remove(path) }
			if there { // in one step, or the daemon may look while there is no list, and finds no tenant to delete (2026-12-29)
				back = func() error { return os.Rename(aside, path) }
			}
			if err := back(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, row := range []struct {
		name    string
		way     string // in the state folder
		restart bool
	}{
		{name: "the list of tenants", way: "tenants.json"},
		{name: "the list of tenants, which cannot be read", way: "tenants.json"},
		{name: "the mark of the deletion", way: "retiring-tenants"},
		{name: "the lock", way: "tenant-use-locks"},
		{name: "the transcripts", way: "transcripts/tenants"},
		{name: "the list of tenants at the start", way: "tenants.json", restart: true},
		{name: "the transcripts at the start", way: "transcripts/tenants", restart: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			state := t.TempDir()
			registry := tenant.NewRegistry(state)
			if _, err := registry.EnsureExternal("ann", "Ann", "srt_"+testStackKeySecret, []tenant.Capability{tenant.CapabilityUse}); err != nil {
				t.Fatal(err)
			}
			writeTenantAPIKeyAccount(t, registry, "ann", "apikey:openai-apikey:work", "sk-test")
			if row.restart {
				if _, err := registry.RetireExternal("ann"); err != nil {
					t.Fatal(err)
				}
			}
			clear := inTheWay(t, filepath.Join(state, row.way), strings.HasSuffix(row.name, "cannot be read"))
			failed := make(chan struct{}, 1)
			base := Server{MaxBodyBytes: 1024, Transcripts: transcript.NewRecorder(filepath.Join(state, "transcripts")),
				Logger: slog.New(slog.NewTextHandler(signalLogWriter{match: "a tenant is not deleted yet", seen: failed}, nil))}
			multi := &MultiTenant{
				Base: base, Registry: registry, StackVerifier: fakeStackVerifier{claims: stackauth.Claims{Subject: "ann", ProjectID: "project"}},
				StackTenantKeySecret: []byte(testStackKeySecret), StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
			}
			deletionsEnd(t, multi)
			handler := multi.Handler(base.Handler())
			if !row.restart {
				request := httptest.NewRequest(http.MethodDelete, "/_subrouter/auth/stack/tenant", strings.NewReader(`{"teamId":"ann"}`))
				request.Header.Set("Authorization", "Bearer stack-access")
				request.Header.Set("X-Subrouter-Tenant-Delete-Token", testStackTenantDeleteToken)
				answer := httptest.NewRecorder()
				handler.ServeHTTP(answer, request)
				if answer.Code != http.StatusInternalServerError {
					t.Fatalf("the deletion is answered with %d %s, want a 500", answer.Code, answer.Body.String())
				}
			}
			select {
			case <-failed:
			case <-time.After(5 * time.Second):
				t.Fatal("nobody tries it again")
			}
			if _, err := os.Stat(registry.Dir("ann")); (err == nil) == strings.HasPrefix(row.way, "transcripts") {
				t.Fatalf("the logins go before the transcripts, and not before the keys: %v", err)
			}
			clear()
			for until := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				_, there, err := registry.Find("ann")
				if _, gone := os.Stat(registry.Dir("ann")); errors.Is(gone, os.ErrNotExist) && err == nil && !there {
					return
				}
				if time.Now().After(until) {
					t.Fatalf("the tenant is still there: on the list %v, %v", there, err)
				}
			}
		})
	}
}

// deletionsEnd has the test wait at its end for each deletion that m goes on with after its answer: it writes the list of teams last,
// into a folder that goes with the test.
func deletionsEnd(t *testing.T, m *MultiTenant) {
	t.Cleanup(func() {
		eventually(t, "every deletion is over", func() bool {
			m.deletionMu.Lock()
			defer m.deletionMu.Unlock()
			return len(m.deletions) == 0
		})
	})
}

// teamsToDelete is a server with two teams, ann and bob, that each have a login and a key, and the request that deletes one.
func teamsToDelete(t *testing.T, base Server, forget func(context.Context, string) error) (registry *tenant.Registry, handler http.Handler, whoami func(team string) int, remove func(team string) *httptest.ResponseRecorder) {
	t.Helper()
	registry = tenant.NewRegistry(t.TempDir())
	keys, teams := map[string]string{}, []stackauth.Team{}
	for _, team := range []string{"ann", "bob"} {
		keys[team] = "srt_" + strings.Repeat(team[:1], 32)
		if _, err := registry.EnsureExternal(team, team, keys[team], []tenant.Capability{tenant.CapabilityUse, tenant.CapabilityManageAccounts}); err != nil {
			t.Fatal(err)
		}
		writeTenantAPIKeyAccount(t, registry, team, "apikey:openai-apikey:work", "sk-test")
		teams = append(teams, stackauth.Team{ID: team})
	}
	base.MaxBodyBytes = 1024
	multi := &MultiTenant{
		Base: base, Registry: registry, ForgetTranscripts: forget, PublicURL: "https://sr.example.com",
		StackVerifier: fakeStackVerifier{claims: stackauth.Claims{Subject: "cid", ProjectID: "project"}}, StackTeams: fakeStackTeams{teams: teams},
		StackTenantKeySecret: []byte(testStackKeySecret), StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
	}
	handler = multi.Handler(base.Handler())
	deletionsEnd(t, multi)
	ask := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer stack-access")
		request.Header.Set("X-Subrouter-Tenant-Delete-Token", testStackTenantDeleteToken)
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, request)
		return answer
	}
	return registry, handler, func(team string) int {
			return ask(http.MethodGet, "/t/"+keys[team]+"/_subrouter/whoami", "").Code
		}, func(team string) *httptest.ResponseRecorder {
			return ask(http.MethodDelete, "/_subrouter/auth/stack/tenant", `{"teamId":"`+team+`"}`)
		}
}

// eventually waits for what another goroutine does.
func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for until := time.Now().Add(10 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("after ten seconds it is still not so that %s", what)
		}
	}
}

// Until 2026-12-29 one team was deleted at a time, keys and all, and a cloud can take half an hour over the copies of one.
func TestADeletedTeamsKeyEndsWhileAnotherDeletionWaits(t *testing.T) {
	waiting, cloud := make(chan string, 2), make(chan struct{})
	registry, _, whoami, remove := teamsToDelete(t, Server{Transcripts: transcript.NewRecorder(t.TempDir())}, func(_ context.Context, folder string) error {
		waiting <- folder
		<-cloud
		return nil
	})
	var deletions sync.WaitGroup
	defer deletions.Wait()
	defer close(cloud)
	deletions.Go(func() { remove("ann") })
	if folder := <-waiting; folder != "tenants/ann" {
		t.Errorf("the copies of %q are deleted for ann", folder)
	}
	if code := whoami("bob"); code != http.StatusOK {
		t.Fatalf("before the deletion bob's key is answered with %d", code)
	}
	deletions.Go(func() { remove("bob") })
	eventually(t, "bob's key opens nothing", func() bool { return whoami("bob") == http.StatusUnauthorized })
	eventually(t, "bob's logins are gone", func() bool { _, err := os.Stat(registry.Dir("bob")); return errors.Is(err, os.ErrNotExist) })
	if _, there, err := registry.Find("ann"); !there || err != nil {
		t.Errorf("ann's deletion did not wait for the cloud: %v", err)
	}
}

// Until 2026-12-29 the copies in the clouds went first. A cloud that was gone, or a credential that may not list there, kept the
// logins of a deleted team on the disk for good.
func TestATeamsLoginsGoThoughTheCloudRefuses(t *testing.T) {
	var allowed atomic.Bool
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !allowed.Load() {
			http.Error(w, "AuthorizationPermissionMismatch", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "<EnumerationResults></EnumerationResults>")
	}))
	t.Cleanup(cloud.Close) // after the deletions, which go on asking it
	container, err := transcript.NewAzureBlobClient(transcript.AzureBlobClientConfig{Destination: cloud.URL + "/box", SASToken: "sp=racw&sig=secret"})
	if err != nil {
		t.Fatal(err)
	}
	folder, named := t.TempDir(), make(chan struct{}, 1)
	here := filepath.Join(folder, "tenants", "ann", "chat.jsonl")
	if err := errors.Join(os.MkdirAll(filepath.Dir(here), 0o700), os.WriteFile(here, []byte("what ann wrote"), 0o600)); err != nil {
		t.Fatal(err)
	}
	registry, _, whoami, remove := teamsToDelete(t, Server{
		Transcripts: transcript.NewRecorder(folder),
		Logger:      slog.New(slog.NewTextHandler(signalLogWriter{match: cloud.URL + "/box", seen: named}, nil)),
	}, transcript.NewCopier(transcript.CopierConfig{Dir: folder, Clouds: []transcript.Cloud{container}}).Forget)
	if answer := remove("ann"); answer.Code != http.StatusAccepted {
		t.Errorf("the deletion is answered with %d %s, want a 202, for what the cloud still has", answer.Code, answer.Body.String())
	}
	for what, path := range map[string]string{"logins": registry.Dir("ann"), "transcripts on this machine": here} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the %s are still there: %v", what, err)
		}
	}
	if code := whoami("ann"); code != http.StatusUnauthorized {
		t.Errorf("the key is answered with %d", code)
	}
	select {
	case <-named:
	case <-time.After(10 * time.Second):
		t.Error("the log does not name the cloud that refuses")
	}
	allowed.Store(true)
	eventually(t, "the team is gone once the cloud allows it", func() bool { return remove("ann").Code == http.StatusOK })
}

// Found on 2026-12-29: what goes on without its request was not waited for when a team was deleted, and made the team's folder anew
// once the provider had answered. A login whose renewal was refused lay there for good, or the names and limits of the accounts. Nor does the
// chat of a moment ago come back, which the recorder has not written down yet.
func TestNothingOfADeletedTeamComesBack(t *testing.T) {
	const ann = "/t/srt_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, row := range []struct {
		name, path string
		lasts      time.Duration // the login
		stale      time.Duration // after which a turn has the limits read again, beside itself
		stays      bool          // the caller, until it has its answer
	}{
		{name: "a turn has the limits read", path: ann + "/v1/responses", lasts: time.Hour, stale: time.Nanosecond},
		{name: "an agent leaves during a renewal", path: ann + "/v1/responses", lasts: -time.Hour, stale: time.Hour},
		{name: "somebody of the team leaves during a reload", path: ann + "/_subrouter/reload-accounts", lasts: time.Hour, stale: time.Hour},
		{name: "the operator reloads every team", path: "/_subrouter/reload-accounts", lasts: time.Hour, stale: time.Hour, stays: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				asked, answer, chats := false, make(chan struct{}), t.TempDir()
				registry, handler, whoami, remove := teamsToDelete(t, Server{UsageScoreTTL: row.stale, AdminToken: "operator", Upstream: mustParseURL(t, "https://provider.test"), Transcripts: transcript.NewRecorder(chats), Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					status, body := http.StatusOK, `{}`
					switch r.URL.Path {
					case "/backend-api/wham/usage":
						status, body = http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`
					case "/oauth/token":
						status, body = http.StatusUnauthorized, `{"error":{"code":"refresh_token_reused","message":"already used"}}`
					}
					if status != http.StatusOK {
						asked = true
						<-answer
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}, nil)
				login := proxyStoredOAuthAccount("ann@example.com", "ann", time.Now().Add(row.lasts))
				if err := (accounts.CodexStore{Dir: filepath.Join(registry.Dir("ann"), "codex", "accounts")}).SaveStored(login); err != nil {
					t.Fatal(err)
				}
				if whoami("ann") != http.StatusOK || whoami("bob") != http.StatusOK {
					t.Error("the teams' keys open nothing")
				}
				time.Sleep(time.Second) // the limits are stale
				caller, leaves := context.WithCancel(t.Context())
				defer leaves()
				go doProxyRequest(t, handler, row.path, "chat", func(r *http.Request) {
					*r = *r.WithContext(caller)
					if row.path[0:3] != "/t/" {
						r.Header.Set(adminTokenHeader, "operator")
					}
				})
				synctest.Wait()
				if !asked {
					t.Error("the provider is not asked for anything that it takes long over")
				}
				if !row.stays {
					leaves()
					synctest.Wait()
				}
				remove("ann")
				if turn := doProxyRequest(t, handler, "/t/srt_"+strings.Repeat("b", 32)+"/v1/responses", "chat"); turn.Code != http.StatusOK {
					t.Errorf("bob's turn = %d %s", turn.Code, turn.Body)
				}
				remove("bob")
				close(answer)
				time.Sleep(3 * time.Minute) // longer than the front of a test lives
				synctest.Wait()
				if left, err := registry.PendingDeletionIDs(); err != nil || len(left) > 0 {
					t.Errorf("not deleted: %v %v", left, err)
				}
				for _, folder := range []string{registry.TenantsDir(), chats} {
					_ = filepath.WalkDir(folder, func(path string, entry os.DirEntry, err error) error {
						if err == nil && !entry.IsDir() {
							t.Errorf("the teams are deleted, and %s is there", strings.TrimPrefix(path, folder))
						}
						return nil
					})
				}
			})
		})
	}
}

// A deletion takes the key at once, and the rest once the turn that runs has its whole answer. Nobody gets the team back by signing in.
func TestADeletionWaitsForTheTurnThatRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrived, answer := make(chan struct{}), make(chan struct{})
		registry, handler, whoami, remove := teamsToDelete(t, Server{Upstream: mustParseURL(t, "https://provider.test"), Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			close(arrived)
			<-answer
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("whole")), Request: r}, nil
		})}, nil)
		turn := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			turn <- doProxyRequest(t, handler, "/t/srt_"+strings.Repeat("a", 32)+"/v1/responses", "chat")
		}()
		<-arrived
		if got := remove("ann"); got.Code != http.StatusAccepted || !strings.Contains(got.Body.String(), `"deletionPending": true`) {
			t.Errorf("the deletion is answered with %d %s", got.Code, got.Body)
		}
		if code := whoami("ann"); code != http.StatusUnauthorized {
			t.Errorf("the key still opens the server: %d", code)
		}
		time.Sleep(time.Minute)
		if _, err := os.Stat(registry.Dir("ann")); err != nil {
			t.Errorf("the login goes while a turn runs on it: %v", err)
		}
		close(answer)
		if got := <-turn; got.Code != http.StatusOK || got.Body.String() != "whole" {
			t.Errorf("the turn that ran = %d %s", got.Code, got.Body)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if _, err := os.Stat(registry.Dir("ann")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a minute after the turn the login is still there: %v", err)
		}
		signIn := httptest.NewRequest(http.MethodPost, "/_subrouter/auth/stack", strings.NewReader(`{"teamId":"ann"}`))
		signIn.Header.Set("Authorization", "Bearer stack-access")
		signIn.Header.Set("X-Subrouter-Stack-Control-Token", testStackTenantDeleteToken)
		back := httptest.NewRecorder()
		if handler.ServeHTTP(back, signIn); back.Code != http.StatusGone {
			t.Errorf("a sign-in to the deleted team = %d %s", back.Code, back.Body)
		}
		if got := remove("ann"); got.Code != http.StatusOK {
			t.Errorf("the same deletion again = %d %s", got.Code, got.Body)
		}
	})
}

// One way takes an account out of a pool, the operator's and a tenant's. The account goes in all its parts, and the worker of a
// deploy that is under way stops using it. Until 2026-12-29 a name that was gone took the next one that contains it: the second
// delete of ann@example.com deleted joann@example.com.
func TestAnAccountIsRemovedWholeAndByItsWholeName(t *testing.T) {
	const secret = "a-secret-of-the-account"
	key := func(id string, provider accounts.Provider) func(*testing.T, *AccountRef) {
		return func(t *testing.T, ref *AccountRef) {
			if err := ref.store.SaveStored(accounts.StoredCodexAccount{Email: id, Provider: provider, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: secret}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	claude := func(t *testing.T, ref *AccountRef) {
		if err := ref.claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{AccessToken: secret, RefreshToken: secret}); err != nil {
			t.Fatal(err)
		}
	}
	// A sign-in at Alibaba that broke off, with the old token and the key that it was lent.
	console := func(id string) func(*testing.T, *AccountRef) {
		return func(t *testing.T, ref *AccountRef) {
			if err := agentqwen.SaveConsoleCredentialIn(ref.qwenRoot(), id, agentqwen.ConsoleCredential{AccessToken: secret}); err != nil {
				t.Fatal(err)
			}
			if err := agentqwen.PrepareConsoleLoginIn(ref.qwenRoot(), id, secret, "https://example.test/v1"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		what, name string
		parts      []func(*testing.T, *AccountRef)
	}{
		{"a key", "apikey:work", []func(*testing.T, *AccountRef){key("apikey:work", accounts.ProviderCodex)}},
		{"a key by its label", "work", []func(*testing.T, *AccountRef){key("apikey:work", accounts.ProviderCodex)}},
		{"a key by an email", "ann@example.com", []func(*testing.T, *AccountRef){key("ann@example.com", accounts.ProviderClaude)}},
		{"a Claude login", "work", []func(*testing.T, *AccountRef){claude}},
		{"a Claude login that is torn", "work", []func(*testing.T, *AccountRef){claude, func(t *testing.T, ref *AccountRef) {
			if err := os.WriteFile(filepath.Join(ref.claudeStore.ClaudeConfigDir("work"), ".credentials.json"), []byte("{"+secret), 0o600); err != nil {
				t.Fatal(err)
			}
		}}},
		{"a Qwen key with its sign-in, and a Claude login of the same name", "work", []func(*testing.T, *AccountRef){key("work", accounts.ProviderQwenToken), console("work"), claude}},
	} {
		for _, whose := range []string{"a tenant's", "the operator's"} {
			t.Run(whose+", "+c.what, func(t *testing.T) {
				root := t.TempDir()
				open := func() *AccountRef {
					ref, err := OpenAccountRef(accounts.CodexStore{Dir: filepath.Join(root, "accounts")}, agentclaude.Store{Dir: root}, nil)
					if err != nil {
						t.Fatal(err)
					}
					return ref
				}
				first := open()
				key("joann@example.com", accounts.ProviderClaude)(t, first)
				for _, add := range c.parts {
					add(t, first)
				}
				ref, sibling := open(), open()
				before := len(sibling.All())
				server := Server{AccountRef: ref, tenantControlAuthorized: true, tenantAccountImportAuthorized: true}
				remove := func(ctx context.Context) int {
					w := httptest.NewRecorder()
					if whose == "a tenant's" {
						handleTenantAccountDelete(&server, w, httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts/"+c.name, nil).WithContext(ctx))
					} else {
						name := url.QueryEscape(c.name)
						server.handleAccountDelete(w, httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts?account="+name+"&confirm="+name, nil).WithContext(ctx))
					}
					return w.Code
				}
				// Whoever adds or repairs a login holds this, and a removal waits for it.
				held, err := lockAccountImportTransaction(t.Context(), ref.store.StoreDir())
				if err != nil {
					t.Fatal(err)
				}
				short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer cancel()
				if code := remove(short); code == http.StatusOK || len(savedAccounts(t, root)) != before {
					t.Errorf("beside an import it answers %d, and %d of %d accounts are left", code, len(savedAccounts(t, root)), before)
				}
				if err := held.Close(); err != nil {
					t.Fatal(err)
				}
				if code := remove(t.Context()); code != http.StatusOK {
					t.Fatalf("the removal answers %d", code)
				}
				if code := remove(t.Context()); code != http.StatusNotFound {
					t.Errorf("the same removal again answers %d", code)
				}
				if _, _, err := sibling.reloadIfDiskGenerationChanged(t.Context()); err != nil {
					t.Fatal(err)
				}
				for who, ref := range map[string]*AccountRef{"this worker": ref, "the other worker": sibling} {
					if left := ref.All(); len(left) != 1 || left[0].ID != "joann@example.com" {
						t.Errorf("%s goes on with %+v", who, left)
					}
				}
				_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, _ error) error {
					if body, err := os.ReadFile(path); err == nil && strings.Contains(string(body), secret) && !strings.Contains(path, "joann") {
						t.Errorf("a secret of the account is still in %s", path)
					}
					return nil
				})
			})
		}
	}
}

// savedAccounts is what a daemon that starts now would serve, read without a lock.
func savedAccounts(t *testing.T, root string) []accounts.Account {
	t.Helper()
	loaded, err := loadAccountRefAccounts(accounts.CodexStore{Dir: filepath.Join(root, "accounts")}, agentclaude.Store{Dir: root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

// An account whose sign-in at Alibaba cannot be deleted stays whole, so that somebody can try it again.
func TestARemovalThatCannotGoThroughRemovesNothing(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	if err := store.SaveStored(accounts.StoredCodexAccount{Email: "qwen-token:work", Provider: accounts.ProviderQwenToken, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "key"}}); err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(store, nil, nil)
	if err := errors.Join(os.MkdirAll(ref.qwenRoot(), 0o700), os.Symlink(t.TempDir(), agentqwen.ConsoleConfigDirIn(ref.qwenRoot(), "qwen-token:work"))); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handleTenantAccountDelete(&Server{AccountRef: ref}, w, httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts/qwen-token:work", nil))
	if _, there, err := store.FindStored("qwen-token:work"); w.Code != http.StatusInternalServerError || err != nil || !there {
		t.Errorf("%d %s, and the account is there: %v (%v)", w.Code, w.Body, there, err)
	}
}

// A removal by a build from before 2026-12-29 that was cut short left the login set aside, and a journal that stopped every account
// when it could not be read (2026-12-26).
func TestWhatAnOlderBuildsRemovalLeftIsCleared(t *testing.T) {
	root := t.TempDir()
	store, claudeStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}, agentclaude.Store{Dir: root}
	if err := claudeStore.ImportProfileCredential("work", agentclaude.CredentialInfo{AccessToken: "access", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	qwen := agentqwen.ConsoleRootForStore(store)
	left := []string{
		filepath.Join(store.StoreDir(), ".account-rollback-active"), filepath.Join(store.Dir, "gone.json.delete-staged"),
		filepath.Join(qwen, "gone.delete-staged", "config.json"), filepath.Join(qwen, "gone.delete-journal.json"),
	}
	for _, path := range left {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("{"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := OpenAccountRef(store, claudeStore, nil)
	if err != nil || len(ref.All()) != 1 {
		t.Fatalf("the daemon starts with %+v (%v), want its account", ref.All(), err)
	}
	for _, path := range left {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s is still there", path)
		}
	}
}

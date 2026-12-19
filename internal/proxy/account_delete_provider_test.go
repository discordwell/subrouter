package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// providerDeleteServer holds a Claude profile "work" and Codex records whose
// emails contain "work", so a loose Codex match on the Claude name has
// something to take.
func providerDeleteServer(t *testing.T, codexEmails ...string) (http.Handler, accounts.CodexStore, agentclaude.Store) {
	t.Helper()
	claudeStore := agentclaude.Store{Dir: t.TempDir()}
	if _, err := claudeStore.CreateProfile("work"); err != nil {
		t.Fatal(err)
	}
	codexStore := accounts.CodexStore{Dir: t.TempDir()}
	for _, email := range codexEmails {
		if err := codexStore.SaveStored(accounts.StoredCodexAccount{
			Email: email, Provider: accounts.ProviderCodex,
			Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-" + email},
		}); err != nil {
			t.Fatal(err)
		}
	}
	ref := NewAccountRef(codexStore, nil, nil)
	ref.claudeStore = claudeStore
	server := Server{AccountRef: ref, AdminToken: "admin-secret",
		LocalProxyToken: "proxy-secret", AccountImportToken: "import-secret"}
	return server.Handler(), codexStore, claudeStore
}

type accountDeleteReply struct {
	Account     string   `json:"account"`
	RemovedFrom []string `json:"removed_from"`
	CodexLabel  string   `json:"codex_label"`
}

// deleteAs sends the DELETE a client of this build sends: confirm repeats the
// account, as "<provider>:<account>" when a provider is named.
func deleteAs(t *testing.T, h http.Handler, token, account, provider string) (*httptest.ResponseRecorder, accountDeleteReply) {
	t.Helper()
	confirm := account
	if provider != "" {
		confirm = provider + ":" + account
	}
	return deleteConfirming(t, h, token, account, provider, confirm)
}

func deleteConfirming(t *testing.T, h http.Handler, token, account, provider, confirm string) (*httptest.ResponseRecorder, accountDeleteReply) {
	t.Helper()
	query := url.Values{"account": {account}, "confirm": {confirm}}
	if provider != "" {
		query.Set("provider", provider)
	}
	req := httptest.NewRequest(http.MethodDelete, "/_subrouter/accounts?"+query.Encode(), nil)
	req.RemoteAddr = "100.64.0.20:4321"
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var reply accountDeleteReply
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
	}
	return rec, reply
}

func requireCodexStored(t *testing.T, store accounts.CodexStore, emails ...string) {
	t.Helper()
	all, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, account := range all {
		got = append(got, account.Email)
	}
	slices.Sort(got)
	want := slices.Clone(emails)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("Codex store holds %v, want %v", got, want)
	}
}

// PATCHES §136. `sr claude remove work --server` asks for the Claude account
// only. The unscoped route removed a Codex record whose email merely contains
// "work" first, and a name two Codex emails contain failed the whole request
// with a 500 before the Claude registry was read.
func TestAccountDeleteForClaudeLeavesCodexAccountsAlone(t *testing.T) {
	for _, codex := range [][]string{
		{"worker@example.com"},
		{"worker@example.com", "coworker@example.com"},
	} {
		handler, codexStore, claudeStore := providerDeleteServer(t, codex...)
		rec, reply := deleteAs(t, handler, "import-secret", "work", "claude")
		if rec.Code != http.StatusOK {
			t.Fatalf("%v: delete = %d, want 200 (%s)", codex, rec.Code, rec.Body.String())
		}
		if !slices.Equal(reply.RemovedFrom, []string{"claude"}) || reply.CodexLabel != "" {
			t.Fatalf("%v: reply = %+v, want removed_from [claude] and no codex_label", codex, reply)
		}
		if _, ok := claudeStore.FindProfile("work"); ok {
			t.Fatalf("%v: the Claude profile survived a 200", codex)
		}
		requireCodexStored(t, codexStore, codex...)
	}
}

// provider=codex touches only the stored-credential store, and only the record
// the whole name finds: a fragment is not found, and the Claude profile of
// that name stays. codex_label says which record went, by the name views
// print, so a caller that named it by its key need not print the key.
func TestAccountDeleteForCodexMatchesOnlyAWholeName(t *testing.T) {
	handler, codexStore, claudeStore := providerDeleteServer(t, "worker@example.com", "work@example.com")

	if rec, _ := deleteAs(t, handler, "import-secret", "work", "codex"); rec.Code != http.StatusNotFound {
		t.Fatalf("a Claude name sent to the Codex store = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	if rec, _ := deleteAs(t, handler, "import-secret", "worker", "codex"); rec.Code != http.StatusNotFound {
		t.Fatalf("a fragment = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	requireCodexStored(t, codexStore, "worker@example.com", "work@example.com")
	if _, ok := claudeStore.FindProfile("work"); !ok {
		t.Fatal("a provider=codex delete removed the Claude profile")
	}

	rec, reply := deleteAs(t, handler, "import-secret", "WORKER@example.com", "codex")
	if rec.Code != http.StatusOK {
		t.Fatalf("whole name = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if !slices.Equal(reply.RemovedFrom, []string{"codex"}) || reply.CodexLabel != "worker@example.com" || reply.Account != "WORKER@example.com" {
		t.Fatalf("reply = %+v, want removed_from [codex], codex_label worker@example.com", reply)
	}
	requireCodexStored(t, codexStore, "work@example.com")
}

// A name two Codex records answer to removes neither, and the answer does not
// list them: the import token that may delete must not enumerate.
func TestAccountDeleteForCodexRefusesAnAmbiguousName(t *testing.T) {
	handler, codexStore, _ := providerDeleteServer(t)
	for _, key := range []string{"codex-owner-aaaa", "codex-owner-bbbb"} {
		if err := codexStore.SaveStored(accounts.StoredCodexAccount{
			Email: key, Provider: accounts.ProviderCodex, Label: "shared@example.com",
			Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-" + key},
		}); err != nil {
			t.Fatal(err)
		}
	}
	rec, _ := deleteAs(t, handler, "import-secret", "shared@example.com", "codex")
	if rec.Code != http.StatusConflict {
		t.Fatalf("ambiguous name = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); slices.ContainsFunc([]string{"codex-owner-aaaa", "codex-owner-bbbb"}, func(key string) bool {
		return strings.Contains(body, key)
	}) {
		t.Fatalf("the refusal listed the accounts it matched: %s", body)
	}
	requireCodexStored(t, codexStore, "codex-owner-aaaa", "codex-owner-bbbb")
}

// Without provider the route is what it was: both stores, the Codex one by
// its loose match. An unknown provider is refused and removes nothing.
func TestAccountDeleteWithoutProviderKeepsItsUnscopedMatch(t *testing.T) {
	handler, codexStore, claudeStore := providerDeleteServer(t, "worker@example.com")
	if rec, _ := deleteAs(t, handler, "admin-secret", "work", "grok"); rec.Code != http.StatusBadRequest {
		t.Fatalf("provider=grok = %d, want 400", rec.Code)
	}
	requireCodexStored(t, codexStore, "worker@example.com")

	rec, reply := deleteAs(t, handler, "admin-secret", "work", "")
	if rec.Code != http.StatusOK || !slices.Equal(reply.RemovedFrom, []string{"codex", "claude"}) {
		t.Fatalf("unscoped delete = %d %+v, want both stores", rec.Code, reply)
	}
	if _, ok := claudeStore.FindProfile("work"); ok {
		t.Fatal("the unscoped delete left the Claude profile")
	}
	requireCodexStored(t, codexStore)
}

// provider=codex means Codex accounts: an OAuth login or an OpenAI API key.
// Another provider's key shares the stored-credential store, but this route
// removes only the stored record, and a Qwen Token key keeps a console
// credential beside it that would be left behind, so the route does not
// reach those keys.
func TestAccountDeleteForCodexLeavesOtherProvidersKeys(t *testing.T) {
	handler, codexStore, _ := providerDeleteServer(t, "apikey:paid")
	if _, _, err := codexStore.AddProviderAPIKey(accounts.ProviderQwenToken, "plan", "qwen-plan-key"); err != nil {
		t.Fatal(err)
	}
	if rec, _ := deleteAs(t, handler, "import-secret", "qwen-token:plan", "codex"); rec.Code != http.StatusNotFound {
		t.Fatalf("a Qwen Token key = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	requireCodexStored(t, codexStore, "apikey:paid", "qwen-token:plan")

	rec, reply := deleteAs(t, handler, "import-secret", "paid", "codex")
	if rec.Code != http.StatusOK || reply.CodexLabel != "apikey:paid" {
		t.Fatalf("an OpenAI API key by its label = %d %+v (%s)", rec.Code, reply, rec.Body.String())
	}
	requireCodexStored(t, codexStore, "qwen-token:plan")
}

// A provider=codex removal that finds no Codex account says what the name is
// held as instead, so the client can name the command that removes it
// (PATCHES §136): "claude" for a Claude profile of that exact name, another
// provider's id for its key. A name nothing answers to is held as nothing.
func TestAccountDeleteForCodexSaysWhatTheNameIsHeldAs(t *testing.T) {
	handler, codexStore, _ := providerDeleteServer(t, "worker@example.com")
	if _, _, err := codexStore.AddProviderAPIKey(accounts.ProviderQwenToken, "plan", "qwen-plan-key"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"work", []string{"claude"}},
		{"qwen-token:plan", []string{"qwen-token"}},
		{"worker", []string{}},
	} {
		rec, _ := deleteAs(t, handler, "import-secret", tc.name, "codex")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404 (%s)", tc.name, rec.Code, rec.Body.String())
		}
		var body struct {
			HeldAs []string `json:"held_as"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !slices.Equal(body.HeldAs, tc.want) || body.HeldAs == nil {
			t.Fatalf("%s: body %s (%v), want held_as %v", tc.name, rec.Body.String(), err, tc.want)
		}
	}
	requireCodexStored(t, codexStore, "worker@example.com", "qwen-token:plan")
}

// A provider-scoped removal confirms as "<provider>:<account>", and the
// unscoped route still takes only the bare account. That second rule is the
// check every build before §136 makes before it touches a store, and it is
// what keeps a scoped request from such a build: the build ignores provider,
// so it would remove from both stores by the loose match, but it refuses the
// tagged confirm first.
func TestAccountDeleteForAProviderTakesOnlyItsTaggedConfirm(t *testing.T) {
	handler, codexStore, claudeStore := providerDeleteServer(t, "worker@example.com")
	for _, tc := range []struct{ account, provider, confirm string }{
		{"worker@example.com", "codex", "worker@example.com"},
		{"worker@example.com", "codex", "claude:worker@example.com"},
		{"work", "claude", "work"},
		{"work", "claude", "codex:work"},
		{"work", "", "claude:work"},
		{"worker@example.com", "", "codex:worker@example.com"},
	} {
		rec, _ := deleteConfirming(t, handler, "import-secret", tc.account, tc.provider, tc.confirm)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("account=%s provider=%q confirm=%s: %d, want 400 (%s)", tc.account, tc.provider, tc.confirm, rec.Code, rec.Body.String())
		}
	}
	requireCodexStored(t, codexStore, "worker@example.com")
	if _, ok := claudeStore.FindProfile("work"); !ok {
		t.Fatal("a refused confirm removed the Claude profile")
	}
	if rec, _ := deleteConfirming(t, handler, "import-secret", "work", "", "claude:work"); !strings.Contains(rec.Body.String(), "confirm must repeat the account id") {
		t.Fatalf("the unscoped refusal changed its words, which clients read to know an older build: %s", rec.Body.String())
	}
}

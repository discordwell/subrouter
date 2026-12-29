package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
)

// What becomes of a turn whose key is refused is on the tape of the story what-each-answer-does-to-a-turn-by-key. These have what no
// story has.

// A request that cannot be sent twice gets the refusal, and the next one a better key: one for all models when the key is refused,
// and for the model alone when the plan lacks that.
func TestARefusedRequestThatCannotBeRepeatedStillTeaches(t *testing.T) {
	for name, c := range map[string]struct {
		provider     accounts.Provider
		path, model  string
		says         string
		forAll, goes bool
	}{
		"the key is refused":       {accounts.ProviderOpenRouter, "/openrouter/models", "", `{"error":{"type":"authentication_error"}}`, true, false},
		"the plan lacks the model": {accounts.ProviderKimi, "/kimi/v1/messages", "kimi-k3", `{"error":{"message":"Your current subscription does not have access to k3. Upgrade to an Moderato plan or above."}}`, false, true},
	} {
		asked := 0
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			asked++
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, c.says)
		}))
		key := func(id string) accounts.Account {
			return accounts.Account{ID: id, Provider: c.provider, AuthMode: accounts.AuthModeAPIKey, Token: "key-" + id}
		}
		server := Server{
			Accounts: []accounts.Account{key("first"), key("second")}, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
			ProviderUpstreams: providers.Set{string(c.provider): mustParseURL(t, upstream.URL+"/v1")}, MaxBodyBytes: 1024,
		}
		if _, err := server.Sessions.Put(string(c.provider), "s1", "first", ""); err != nil {
			t.Fatal(err)
		}
		request := requestFromHere(http.MethodGet, c.path, nil)
		request.Header = http.Header{"X-Subrouter-Agent": {string(c.provider)}, "X-Subrouter-Session": {"s1"}, "X-Subrouter-Model": {c.model}}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, request)
		upstream.Close()
		_, forIt := server.SchedulerRef.ExplicitBlockedUntilFor(c.provider, "first", c.model, time.Now())
		_, forAll := server.SchedulerRef.ExhaustedUntilFor(c.provider, "first", "")
		if w.Code != http.StatusUnauthorized || asked != 1 || forAll != c.forAll || !forAll && !forIt {
			t.Errorf("%s: %d after %d tries; the key is held back for all %v, for the model %v", name, w.Code, asked, forAll, forIt)
		}
		if chat, _ := server.Sessions.Get(string(c.provider), "s1"); (chat.AccountID == "second") != c.goes {
			t.Errorf("%s: the chat is on %s", name, chat.AccountID)
		}
	}
}

// Somebody gave a key a new value while a turn with the old one was under way. That one's refusal says nothing of the new.
func TestLateKeyedUnauthorizedDoesNotPoisonRotatedCredentialGeneration(t *testing.T) {
	old := accounts.Account{ID: "openrouter:rotating", Provider: accounts.ProviderOpenRouter, AuthMode: accounts.AuthModeAPIKey, Token: "old-key"}
	rotated, healthy := old, old
	rotated.Token, healthy.ID, healthy.Token = "rotated-key", "openrouter:healthy", "healthy-key"
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{old, healthy}, nil)
	var asked []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked = append(asked, bearerToken(r.Header.Get("Authorization"))); len(asked) == 1 {
			ref.replace(rotated)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer upstream.Close()
	server := Server{
		AccountRef: ref, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		ProviderUpstreams: providers.Set{"openrouter": mustParseURL(t, upstream.URL+"/v1")}, MaxBodyBytes: 1024,
	}
	if _, err := server.Sessions.Put("openrouter", "s1", old.ID, ""); err != nil {
		t.Fatal(err)
	}
	turn := requestFromHere(http.MethodPost, "/openrouter/chat/completions", strings.NewReader(`{"model":"test"}`))
	turn.Header = http.Header{"X-Subrouter-Agent": {"openrouter"}, "X-Subrouter-Session": {"s1"}}
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, turn)
	if w.Code != http.StatusOK || strings.Join(asked, " ") != "old-key healthy-key" {
		t.Fatalf("calibration: %d after %q", w.Code, asked)
	}
	if server.SchedulerRef.Get().Exhausted(accounts.ProviderOpenRouter, rotated.ID) {
		t.Error("the refusal of the old key holds back the new one")
	}
}

package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// Nobody checks an API key as a login is checked, and the box's row of one says so.
// So a chat that a box serves with its key stays there, where its cache is warm, also
// when the laptop has room again.
func TestAChatStaysOnTheAPIKeyOfABox(t *testing.T) {
	for name, beside := range map[string]string{
		"the key alone": "",
		"a spent plan beside it": `{"id":"plan","provider":"codex","auth_mode":"oauth","auth_checked":true,"auth_valid":true,
			"normalized":{"fresh":true,"new_session":{"eligible":false,"reason":"exhausted","evicted":true}}},`,
	} {
		t.Run(name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"id":"resp","served_by":"the box"}`)
			}))
			t.Cleanup(provider.Close)
			logins := accounts.CodexStore{Dir: t.TempDir()}
			if err := logins.SaveStored(accounts.StoredCodexAccount{Email: "key", Provider: accounts.ProviderCodex,
				Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-key"}}); err != nil {
				t.Fatal(err)
			}
			stored, err := logins.List()
			if err != nil {
				t.Fatal(err)
			}
			ref := NewAccountRef(logins, stored, provider.Client())
			ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
			sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			at := mustURL(t, provider.URL)
			box := Server{AccountRef: ref, Upstream: at, CodexUpstream: at, APIUpstream: at, Sessions: sessions, ActiveSessions: NewActiveSessions(),
				AdminToken: "admin", MaxBodyBytes: 1 << 20, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}.Handler()
			door := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != remotePoolUsagePath {
					box.ServeHTTP(w, r)
					return
				}
				r.Header.Del("Accept-Encoding")
				page := httptest.NewRecorder()
				box.ServeHTTP(page, r)
				_, _ = io.WriteString(w, strings.Replace(page.Body.String(), "[", "["+beside, 1))
			}))
			t.Cleanup(door.Close)
			pool := boxOf(config.Box{Name: "box", Address: door.URL, Token: "admin"})
			laptop, _, _ := codexCrossPoolLaptop(t, pool, nil)
			empty := laptop
			empty.AccountRef = nil
			e2ePrime(t, pool)
			for n, server := range []Server{empty, empty, laptop, laptop} {
				if status, by := postCodexResponses(t, server.Handler(), "s1"); status != http.StatusOK || by != "the box" {
					t.Fatalf("turn %d got %d from %q, want the box's key", n+1, status, by)
				}
			}
		})
	}
}

//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

// An update is through once the next worker says that it is ready. From ten
// minutes after the last reading of the Codex pages none said so until the
// running one read them again, so an update waited up to ten minutes for that
// (2026-12-24, and the owner on 2026-12-28: "why is it waiting for a routine
// check of the Codex accounts"). It is ready within seconds and has read them,
// and while they are refused or silent it knows what the last worker knew, also
// where nobody ever looked at that one's page.
func TestTheNextWorkerIsReadyWithinSeconds(t *testing.T) {
	t.Parallel()
	var spent atomic.Value
	var refused, silent atomic.Bool
	openai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if silent.Load() {
			<-r.Context().Done()
			return
		}
		if refused.Load() || r.URL.Path != "/backend-api/wham/usage" {
			http.Error(w, "not now", http.StatusServiceUnavailable)
			return
		}
		time.Sleep(300 * time.Millisecond) // a chat before the reading would show
		used := 20
		if r.Header.Get("ChatGPT-Account-ID") == "acct_"+spent.Load().(string) {
			used = 100
		}
		_, _ = fmt.Fprintf(w, `{"plan_type":"pro","rate_limit":{"limit_reached":%v,"secondary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_at":%d}}}`,
			used == 100, used, time.Now().Add(72*time.Hour).Unix())
	}))
	t.Cleanup(openai.Close)
	provider, program, home := friendlyProvider(t), serveProgram(t), startFilesHome(t)
	withoutBoxes(t, home)

	chats := 0
	start := func(when, room string, looked bool) {
		t.Helper()
		want, err := accounts.CodexOAuthIdentifier(codexAuthValidFor(room+"@example.com", "acct_"+room, time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		child, stopped := serveIn(t, program, home, provider.URL, func(c *serveChild) {
			c.cmd.Env = append(c.cmd.Env, serveChildChatGPTEnv+"="+openai.Listener.Addr().String())
		})
		if stopped {
			t.Fatalf("%s: serve does not start:\n%s", when, child.output.String())
		}
		get := func(path string) int {
			resp, err := http.Get(child.base + path)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
			return resp.StatusCode
		}
		for began := time.Now(); get("/_subrouter/ready") != http.StatusOK; time.Sleep(50 * time.Millisecond) {
			if time.Since(began) > 15*time.Second {
				t.Errorf("%s: the next worker is not ready; serve's output:\n%s", when, child.output.String())
				break
			}
		}
		for range 4 {
			chats++
			if _, _, account := child.turn(t, codexTurns, fmt.Sprintf("11111111-2222-3333-4444-%012d", chats)); account != want {
				t.Errorf("%s: chat %d goes to %s, want %s: the other one's week is used up; serve's output:\n%s", when, chats, account, want, child.output.String())
			}
		}
		if looked {
			get("/_subrouter/usage-status?refresh=1")
		}
		child.stop(t, syscall.SIGTERM, time.Minute)
	}
	twentyMinutesLater := func() { // a page of under fifteen minutes counts as a reading
		t.Helper()
		file, then := filepath.Join(home, "state/codex/.usage-status-snapshot.json"), time.Now().Add(-20*time.Minute)
		var page struct {
			SavedAt        time.Time `json:"saved_at"`
			SchemaVersion  int       `json:"schema_version"`
			DiskGeneration string    `json:"disk_generation"`
			AccountKey     string    `json:"account_key"`
			Rows           []struct {
				ID            string         `json:"id"`
				Provider      string         `json:"provider"`
				CredentialKey string         `json:"credential_key"`
				Status        map[string]any `json:"status"`
			} `json:"rows"`
		}
		body, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(body, &page)
		}
		if err == nil {
			page.SavedAt = then
			for _, row := range page.Rows {
				row.Status["usage_fetched_at"] = then
			}
			body, err = json.Marshal(page)
		}
		if err == nil {
			err = os.WriteFile(file, body, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	spent.Store("copper")
	start("the first", "tin", true)
	twentyMinutesLater()
	refused.Store(true)
	start("twenty minutes after the last reading, while the pages are refused", "tin", true)
	twentyMinutesLater()
	silent.Store(true)
	start("twenty minutes after that, while the pages are silent", "tin", false)
	twentyMinutesLater()
	refused.Store(false)
	silent.Store(false)
	spent.Store("tin")
	start("twenty minutes after the last reading", "copper", false)
	twentyMinutesLater()
	refused.Store(true)
	start("while the pages are refused, after a worker whose page nobody looked at", "copper", false)
}

// A login that can't be renewed, or a Keychain that says nothing, can hold the
// first reading for as long as it likes. The supervisor gives a new worker half a
// minute, so an update that waited for the reading would never go through.
func TestAnUpdateWaitsForNoReadingThatDoesNotEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := accounts.Account{ID: "tin", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "token"}
		fetch, never := true, make(chan struct{})
		w := &worker{}
		w.fetchUsage = &fetch
		w.accountRef = proxy.NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{account}, nil)
		w.server = proxy.Server{ReadyCheck: w.firstReading.check, ScoreAccounts: func(context.Context, []accounts.Account) ([]selectacct.Score, int) {
			<-never
			return nil, 0
		}}
		w.prepareScores()
		w.startScores(t.Context())
		ready := func() int {
			answer := httptest.NewRecorder()
			w.server.Handler().ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/_subrouter/ready", nil))
			return answer.Code
		}
		synctest.Wait()
		if code := ready(); code != http.StatusServiceUnavailable {
			t.Errorf("before the reading has ended /_subrouter/ready answers %d", code)
		}
		time.Sleep(30 * time.Second)
		if code := ready(); code != http.StatusOK {
			t.Errorf("after half a minute of a reading that does not end /_subrouter/ready still answers %d", code)
		}
		close(never)
		synctest.Wait() // it writes into the folder of the test once more
	})
}

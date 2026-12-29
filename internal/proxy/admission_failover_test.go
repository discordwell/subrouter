package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// The gate turns a chat's account away: because it is paused after a rate limit, or because its
// queue is full. The turn is served elsewhere at once and the error log says why (on 2026-10-14
// 1,393 were refused in 19 minutes while other accounts had room), and the chat stays with the
// account that has its cache, however often this happens (PATCHES §20, §35.1 P8).
func TestAdmissionRejectionFailsOverToAnotherAccount(t *testing.T) {
	const pinned, busy, free = "pinned@example.com", "busy@example.com", "free@example.com"
	paused := func(t *testing.T, control *admissionControl, account string) {
		control.pause(admissionKeyFor(accounts.ProviderClaude, account, "claude-opus"), time.Now().Add(time.Hour))
	}
	full := func(t *testing.T, control *admissionControl, account string) {
		if _, err := control.acquire(context.Background(), admissionKeyFor(accounts.ProviderClaude, account, "claude-opus")); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name  string
		on    map[string]func(*testing.T, *admissionControl, string)
		class string
	}{
		{"paused after a rate limit", map[string]func(*testing.T, *admissionControl, string){pinned: paused}, "admission_paused"},
		{"queue full", map[string]func(*testing.T, *admissionControl, string){pinned: full}, "admission_queue_full"},
		// free sits under the new-session floor, so the failover tries busy first.
		{"paused, and the queue of the next one is full", map[string]func(*testing.T, *admissionControl, string){pinned: paused, busy: full}, "admission_paused"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			var served []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				mu.Lock()
				served = append(served, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-"))
				mu.Unlock()
				_, _ = w.Write([]byte(`{"id":"msg_ok","type":"message"}`))
			}))
			defer upstream.Close()
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Put("claude", "session-pinned", pinned, ""); err != nil {
				t.Fatal(err)
			}
			control := testAdmissionControl(1, 0)
			var list []accounts.Account
			var scores []selectacct.Score
			for id, headroom := range map[string]float64{pinned: 1, busy: 1, free: 0.2} {
				if id == busy && test.on[busy] == nil {
					continue
				}
				if stop := test.on[id]; stop != nil {
					stop(t, control, id)
				}
				list = append(list, accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
				scores = append(scores, selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Headroom: headroom, ShortHeadroom: headroom})
			}
			events := NewErrorEventLog("", nil)
			subrouter := httptest.NewServer(Server{
				ClaudeUpstream: mustParseURL(t, upstream.URL),
				Accounts:       list,
				Sessions:       store,
				SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
				MaxBodyBytes:   1 << 20,
				ErrorEvents:    events,
				admission:      control,
			}.Handler())
			defer subrouter.Close()

			for turn := 1; turn <= 3; turn++ {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, subrouter.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5-5","messages":[]}`))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Subrouter-Agent", "claude")
				req.Header.Set("X-Subrouter-Session", "session-pinned")
				response, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("turn %d did not complete: %v", turn, err)
				}
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				if response.StatusCode != http.StatusOK {
					t.Fatalf("turn %d: status = %d body=%.200s, want 200 from the free account", turn, response.StatusCode, body)
				}
				if assignment, ok := store.Get("claude", "session-pinned"); !ok || assignment.AccountID != pinned {
					t.Fatalf("after turn %d the chat is on %+v (found %v), want it kept on %s", turn, assignment, ok, pinned)
				}
			}
			if !slices.Equal(served, []string{free, free, free}) {
				t.Fatalf("served by %v, want only the free account", served)
			}
			report := events.Query(ErrorEventQuery{Provider: "claude"})
			if !slices.ContainsFunc(report.Events, func(e ErrorEvent) bool { return e.ErrorClass == test.class && e.Account == pinned }) {
				t.Fatalf("error log = %+v, want a %s event on %s", report.Events, test.class, pinned)
			}
		})
	}
}

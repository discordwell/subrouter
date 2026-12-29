package proxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// The gate turns a chat's account away: because it is paused after a rate limit, or because its
// queue is full. The turn is served elsewhere at once and the error log says why (on 2026-10-14
// 1,393 were refused in 19 minutes while other accounts had room), and the chat stays with the
// account that has its cache, however often this happens (PATCHES §20, §35.1 P8).
func TestAdmissionRejectionFailsOverToAnotherAccount(t *testing.T) {
	const home, busy, free = "home@example.com", "busy@example.com", "free@example.com"
	for _, row := range []struct {
		name         string
		paused, full string // accounts
		class        string // in the error log
	}{
		{"paused after a rate limit", home, "", "admission_paused"},
		{"its queue is full", "", home, "admission_queue_full"},
		{"paused, and the queue of the next one is full", home, busy, "admission_paused"},
	} {
		t.Run(row.name, func(t *testing.T) {
			gate, store, events := testAdmissionControl(1, 0), newSessionStore(t), NewErrorEventLog("", nil)
			var served []string
			server := Server{ClaudeUpstream: mustURL(t, "https://api.example.com"), Sessions: store, MaxBodyBytes: 1 << 20, ErrorEvents: events, admission: gate,
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					served = append(served, r.Header.Get("Authorization"))
					return paidAnswer(200, "application/json", []byte(`{"id":"msg_ok","type":"message"}`)), nil
				})}
			key := func(account string) admissionKey {
				return admissionKeyFor(accounts.ProviderClaude, account, "claude-opus")
			}
			var scores []selectacct.Score
			for id, left := range map[string]float64{home: 1, busy: 1, free: 0.2} { // of which the failover tries busy first
				if id == busy && row.full != busy {
					continue
				}
				server.Accounts = append(server.Accounts, accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: id})
				scores = append(scores, selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Headroom: left, ShortHeadroom: left})
			}
			server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
			if row.paused != "" {
				gate.pause(key(row.paused), time.Now().Add(time.Hour))
			}
			if row.full != "" {
				if _, err := gate.acquire(t.Context(), key(row.full)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.Put("claude", "chat", home, ""); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				client := httptest.NewRecorder()
				server.Handler().ServeHTTP(client, opusHandlerRequest(t, "chat", `{"model":"claude-opus-5-5","messages":[]}`))
				if chat, _ := store.Get("claude", "chat"); client.Code != http.StatusOK || chat.AccountID != home {
					t.Fatalf("%d %s, and the chat lives on %s", client.Code, client.Body, chat.AccountID)
				}
			}
			if !slices.Equal(served, slices.Repeat([]string{"Bearer " + free}, 3)) {
				t.Errorf("served by %q, want the free account", served)
			}
			if said := events.Query(ErrorEventQuery{Provider: "claude"}).Events; !slices.ContainsFunc(said, func(e ErrorEvent) bool { return e.ErrorClass == row.class && e.Account == home }) {
				t.Errorf("the error log has %+v, want %s of %s", said, row.class, home)
			}
		})
	}
}

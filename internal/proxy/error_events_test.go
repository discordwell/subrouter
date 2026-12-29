package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// /_subrouter/errors has each refusal of a provider, also those that a turn got past: which account it was, what the provider said, a
// page of a gateway by its title, and what every account had at that moment. A busy account is not shown as a spent one. The client
// gets the page as it came. The next process reads the same from the file.
func TestErrorEventsRecordFailedAttemptsWithPoolState(t *testing.T) {
	const page = `<!doctype html><html><head><title>Only HTML requests are supported here</title></head><body><h1>406</h1></body></html>`
	var gateway atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case gateway.Load():
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotAcceptable)
			_, _ = io.WriteString(w, page)
		case strings.Contains(r.Header.Get("Authorization"), "tok-cooked"):
			w.Header().Set("Retry-After", "3600")
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"Please try again later."}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"msg_ok","type":"message"}`)
		}
	}))
	defer upstream.Close()
	account := func(name string) accounts.Account {
		return accounts.Account{ID: name + "@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + name}
	}
	server := Server{
		ClaudeUpstream: mustParseURL(t, upstream.URL),
		Accounts:       []accounts.Account{account("cooked"), account("fresh")},
		Sessions:       newSessionStore(t),
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "cooked@example.com", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
			{AccountID: "fresh@example.com", Provider: accounts.ProviderClaude, Headroom: 0.6, ShortHeadroom: 0.6},
		})),
		MaxBodyBytes: 1 << 20,
	}
	if _, err := server.Sessions.Put("claude", "chat", "cooked@example.com", ""); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		defer server.SchedulerRef.BeginInflight(accounts.ProviderClaude, "fresh@example.com")()
	}
	file := filepath.Join(t.TempDir(), "error-events.jsonl")
	// starts is a process of the daemon, up to the call of leaves.
	starts := func() (handler http.Handler, leaves func()) {
		ctx, end := context.WithCancel(t.Context())
		gone := make(chan struct{})
		server.ErrorEvents = NewErrorEventLog(file, nil)
		go func() { server.ErrorEvents.Run(ctx); close(gone) }()
		return server.Handler(), func() { end(); <-gone }
	}
	report := func(handler http.Handler) (report ErrorEventReport) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, loopbackAdminRequest(http.MethodGet, ErrorEventsPath+"?provider=claude&since=1h", nil))
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", ErrorEventsPath, w.Code, w.Body)
		}
		return report
	}
	turn := func(handler http.Handler) (int, string) {
		r, w := requestFromHere(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`)), httptest.NewRecorder()
		r.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"chat"}}
		handler.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}

	handler, leaves := starts()
	if status, body := turn(handler); status != http.StatusOK {
		t.Fatalf("the turn that finds another account is answered %d %s", status, body)
	}
	lies := func(refusals int) {
		t.Helper()
		waitUntil(t, "the file to have them", func() bool { said, _ := os.ReadFile(file); return strings.Count(string(said), `"status":`) == refusals })
	}
	lies(1)
	gateway.Store(true)
	for n := range 2 {
		if status, body := turn(handler); status != http.StatusNotAcceptable || body != page {
			t.Errorf("the page of the gateway reaches the client as %d %q", status, body)
		}
		lies(2 + n)
	}
	for _, process := range []string{"this process", "the next one"} {
		waitUntil(t, process+" to have all", func() bool { return len(report(handler).Events) == 3 })
		got := report(handler)
		if e := got.Events[0]; e.Status != http.StatusNotAcceptable || e.Account != "fresh@example.com" ||
			e.ErrorType != "non_json" || e.Message != "Only HTML requests are supported here" {
			t.Errorf("%s has of the gateway %+v", process, e)
		}
		e := got.Events[2]
		if e.Status != http.StatusTooManyRequests || e.Account != "cooked@example.com" || e.ErrorType != "rate_limit_error" || e.ErrorClass != "rate_limited" ||
			e.RetryAfter != "3600" || e.RateLimit["anthropic-ratelimit-unified-status"] != "rejected" {
			t.Errorf("%s has of the limit %+v", process, e)
		}
		if s := got.Summary; s.Total != 3 || s.ByStatus["429"] != 1 || s.ByStatus["406"] != 2 {
			t.Errorf("%s counts %+v", process, s)
		}
		pool := got.Snapshots[fmt.Sprint(e.SnapshotID)]
		if pool.Total != 2 || len(pool.Accounts) != 2 {
			t.Fatalf("%s has of the pool then %+v", process, pool)
		}
		for _, state := range pool.Accounts {
			if state.Account == "fresh@example.com" && (!state.Known || state.Headroom != 0.6 || !state.UsableNew || state.Blocked || state.Inflight != 6) {
				t.Errorf("%s has of the busy account %+v", process, state)
			}
		}
		if process == "this process" {
			leaves()
			handler, leaves = starts()
		}
	}
	leaves()
}

package proxy

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §127. On a Claude account whose week the usage endpoint reads as
// 100%, Anthropic answered Haiku 200 ("allowed_warning", 7d utilization 0.99)
// and Opus and Sonnet 429. A model outside the Fable, Opus and Sonnet families
// is the other pool: ranked on the same windows, a full one read as all but
// spent, so it is served there; the families' turns are still refused before
// any request reaches Anthropic.
func TestAModelOutsideTheFamiliesIsServedOnASpentWeek(t *testing.T) {
	now := time.Now()
	spent := []accounts.UsageWindow{
		sevenDay(100, now.Add(72*time.Hour)),
		{Name: agentclaude.FableWindowName, UsedPercent: 31, LimitWindowSeconds: 7 * 24 * 3600, Feature: agentclaude.FableFeature,
			ResetAt: now.Add(72 * time.Hour), ResetAfterSeconds: 72 * 3600},
	}
	var upstreamModels []string
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body := make([]byte, 4096)
		n, _ := r.Body.Read(body)
		upstreamModels = append(upstreamModels, string(body[:n]))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed_warning")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.99")
		w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-haiku-4-5","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer upstream.Close()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Sessions:       store,
		ClaudeUpstream: mustParseURL(t, upstream.URL),
		Accounts:       []accounts.Account{{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-work"}},
		SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{scoreFromUsageWindows(accounts.ProviderClaude, "work", spent)})),
		MaxBodyBytes:   1 << 20,
	}.Handler()
	turn := func(model, session string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://subrouter.local/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":5,"messages":[{"role":"user","content":"ok"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Subrouter-Agent", "claude")
		req.Header.Set("X-Subrouter-Session", session)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}

	haiku := turn("claude-haiku-4-5", "session-haiku")
	if haiku.Code != http.StatusOK || haiku.Header().Get("X-Subrouter-Account") != "work" {
		t.Fatalf("haiku: status %d account %q body %s, want 200 from work", haiku.Code, haiku.Header().Get("X-Subrouter-Account"), haiku.Body.String())
	}
	before := calls.Load()
	for _, model := range []string{"claude-opus-4-8", "claude-sonnet-4-5", "claude-fable-5"} {
		refused := turn(model, "session-"+model)
		if refused.Code != http.StatusServiceUnavailable || !strings.Contains(refused.Body.String(), "no non-exhausted claude accounts available") {
			t.Fatalf("%s: status %d body %q, want the spent pool's 503", model, refused.Code, refused.Body.String())
		}
	}
	if got := calls.Load() - before; got != 0 {
		t.Fatalf("the families' refused turns sent %d requests to Anthropic, want none", got)
	}
}

// A family's rejection marks the account as a whole until its reset. That mark
// holds every family but not the other pool, which Anthropic still admits; a
// rejection of an other-pool turn holds it.
func TestAnAccountWideMarkHoldsTheFamiliesButNotTheOtherPool(t *testing.T) {
	now := time.Now()
	server := Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		scoreFromUsageWindows(accounts.ProviderClaude, "work", []accounts.UsageWindow{sevenDay(60, now.Add(72*time.Hour))}),
	}))}
	account := accounts.Account{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}
	rejected := http.Header{}
	rejected.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
	rejected.Set("Anthropic-Ratelimit-Unified-7d-Status", "rejected")
	rejected.Set("Anthropic-Ratelimit-Unified-7d-Reset", "4102444800")
	held := func(pool string) bool {
		scheduler := server.SchedulerRef.Get().ForModel(pool)
		_, blocked := server.SchedulerRef.ExplicitBlockedUntilFor(accounts.ProviderClaude, "work", pool, now)
		return scheduler.Exhausted(accounts.ProviderClaude, "work") || blocked
	}

	server.markAccountExhaustedFromResponseForAccount(account, agentclaude.OpusFeature, http.StatusTooManyRequests, rejected)
	for _, pool := range []string{agentclaude.OpusFeature, agentclaude.SonnetFeature, agentclaude.FableFeature, ""} {
		if !held(pool) {
			t.Errorf("after Opus's rejection, %q is not held", pool)
		}
	}
	if held(agentclaude.OtherFeature) {
		t.Errorf("after Opus's rejection, the other pool is held")
	}

	server.markAccountExhaustedFromResponseForAccount(account, agentclaude.OtherFeature, http.StatusTooManyRequests, rejected)
	if !held(agentclaude.OtherFeature) {
		t.Errorf("after the other pool's own rejection, it is not held")
	}
}

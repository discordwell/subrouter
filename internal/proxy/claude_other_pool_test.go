package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §130. On a Claude account whose week the usage endpoint reads as
// 100%, Anthropic answered Haiku 200 ("allowed_warning", 7d utilization 0.99)
// and Opus and Sonnet 429. A model outside the Fable, Opus and Sonnet families
// is the other pool: ranked on the same windows, a full one read as all but
// spent, so it is served there; the families' turns are still refused before
// any request reaches Anthropic, in the same session, after Haiku's answer
// reported the week at 0.99.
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
		// What Anthropic sent with Haiku's 200, measured: the week at 0.99.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed_warning")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed_warning")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.99")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(now.Add(72*time.Hour).Unix(), 10))
		w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-haiku-4-5","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer upstream.Close()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	account := accounts.Account{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-work", CredentialVersion: "v1"}
	handler := Server{
		Sessions:       store,
		ClaudeUpstream: mustParseURL(t, upstream.URL),
		// An AccountRef, so an answer's quota headers are learned, as on a daemon.
		AccountRef:   &AccountRef{accounts: []accounts.Account{account}, store: accounts.CodexStore{Dir: t.TempDir()}},
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{scoreFromUsageWindows(accounts.ProviderClaude, "work", spent)})),
		MaxBodyBytes: 1 << 20,
		RefreshAccountFn: func(_ context.Context, candidate accounts.Account) (accounts.Account, error) {
			return candidate, nil
		},
	}.Handler()
	turn := func(model, session string) *httptest.ResponseRecorder {
		req := requestFromHere(http.MethodPost, "http://subrouter.local/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":5,"messages":[{"role":"user","content":"ok"}]}`))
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
		refused := turn(model, "session-haiku")
		if refused.Code != http.StatusServiceUnavailable || !strings.Contains(refused.Body.String(), "no non-exhausted claude accounts available") {
			t.Fatalf("%s: status %d body %q, want the spent pool's 503", model, refused.Code, refused.Body.String())
		}
	}
	if got := calls.Load() - before; got != 0 {
		t.Fatalf("the families' refused turns sent %d requests to Anthropic, want none", got)
	}
}

// The same, where there is a choice. Until 2026-12-28 the budget read a spent week as nothing left for Haiku too, so Haiku went
// by the names of the accounts, a paid key came first, and a daemon called a box that would have served it full.
func TestHaikuOnSpentWeeksGoesWhereItsFiveHoursHaveRoom(t *testing.T) {
	const haiku = `{"model":"claude-haiku-5","messages":[{"role":"user","content":"hi"}]}`
	now := time.Now()
	spent := func(five, week float64) string { return e2eUsage(now, five, 3*time.Hour, week, 60*time.Hour) }
	box := newE2EBox(t, map[string]string{"theirs": spent(5, 100)})
	for name, c := range map[string]struct {
		own  map[string]string
		want string
	}{
		"another of its own": {map[string]string{"a-full": spent(97, 100), "b": spent(5, 100)}, "b"},
		"a box":              {map[string]string{"a-full": spent(97, 100)}, "theirs"},
		"one with a week":    {map[string]string{"a": spent(5, 100), "b": spent(5, 60)}, "b"},
	} {
		t.Run(name, func(t *testing.T) {
			laptop := newE2ELaptop(t, c.own, box.newPool().WithName("box"))
			laptop.server.Accounts = append(laptop.server.Accounts, accounts.Account{ID: "a-key", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "tok-a-key"})
			e2ePrime(t, laptop.server.RemotePool)
			got, err := e2eDoBody(t.Context(), newProxyTestServer(t, laptop.server.Handler()).URL, "for "+c.want, haiku, nil)
			if err != nil || got.ServedBy != c.want {
				t.Errorf("it was served by %+v %v, want %s", got, err, c.want)
			}
		})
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

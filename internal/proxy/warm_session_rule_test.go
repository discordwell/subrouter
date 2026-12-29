package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// The owner's rule: a warm session takes priority over everything except a
// forced eviction -- its account hit a 5h or weekly limit or reached the
// holdout, or its side genuinely cannot serve. These tests pin the places that
// used to move a warm session for something softer.

// --- a transient token refresh serves one turn elsewhere and moves nothing ---

func postClaudeTurn(t *testing.T, handler http.Handler, sessionID string) *http.Response {
	t.Helper()
	subrouter := httptest.NewServer(handler)
	t.Cleanup(subrouter.Close)
	req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", sessionID)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	return response
}

// --- a down peer is found down for every session held on it ---

// --- peer holds survive a restart, as local assignments already do ---

// --- a failover response is attributed to the account that answered it ---

func TestFailoverResponseIsNotBlamedOnTheSessionsAccount(t *testing.T) {
	t.Parallel()
	reset := strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.Header.Get("Authorization"), "tok-warm"):
			// A bare 429: fails this attempt over, marks nothing.
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`)
		default:
			// The failover account's genuine limit, with a reset days away.
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Reset", reset)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"weekly limit"}}`)
		}
	}))
	defer upstream.Close()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("claude", "s1", "warm", ""); err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "warm", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
		{AccountID: "spent", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
	}))
	handler := Server{
		ClaudeUpstream: mustURL(t, upstream.URL),
		Accounts: []accounts.Account{
			{ID: "warm", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-warm"},
			{ID: "spent", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-spent"},
		},
		Sessions:     store,
		SchedulerRef: schedulerRef,
		MaxBodyBytes: 1 << 20,
	}.Handler()

	response := postClaudeTurn(t, handler, "s1")
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want the failover account's 429 passed through", response.StatusCode)
	}
	opus := schedulerRef.Get().ForModel(agentclaude.OpusFeature)
	if !opus.Exhausted(accounts.ProviderClaude, "spent") {
		t.Fatal("calibration: the account that hit its limit was not marked")
	}
	if opus.Exhausted(accounts.ProviderClaude, "warm") {
		t.Fatal("another account's weekly-limit 429 was blamed on the warm session's account")
	}
}

// The owner, 2026-12-23: "It shouldn't switch immediately if it was going to do a reset." The week of the chat's account reads
// as spent, its saved reset is used at the next refusal, and a pause of a moment comes first. Until 2026-12-28 the chat left for good.
func TestAPauseLeavesAChatWhoseResetIsNext(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{
		"held":  {week: 100, fable: 20, grants: []bool{false}, ends: time.Now().Add(48 * time.Hour), roll: 72 * time.Hour},
		"spare": {week: 40, fable: 10},
	})
	d := f.daemon(t, "")
	d.pinSession("conversation", "held")
	for _, model := range []string{"", claudePoolModel(opusModel)} {
		d.server.admissionGate().pause(admissionKeyFor(accounts.ProviderClaude, "held", model), time.Now().Add(time.Hour))
	}
	answer := d.turn("conversation", opusModel)
	if _, served := f.counts(); answer.status != http.StatusOK || len(served) != 1 || served[0] != "spare 200" {
		t.Fatalf("the turn got %d, served %v: the pause turned nothing away, so this shows nothing", answer.status, served)
	}
	if on := d.sessionAccount("conversation"); on != "held" {
		t.Errorf("the chat has left for %s, over a pause", on)
	}
}

// --- pins cannot start a session inside the holdout ---

func TestPoolPinRefusesAHoldoutAccount(t *testing.T) {
	server := poolTestServer(t, []accounts.Account{
		{ID: "local-codex", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth},
	})
	server.Scheduler = selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "local-codex", Provider: accounts.ProviderCodex, Fresh: true, WeeklyOnly: true,
			Headroom: 0.04, ShortHeadroom: 0.04, WeeklyHeadroom: 0.04, WeeklyRemaining: 0.04, WeeklyResetAt: time.Now().Add(50 * time.Hour)},
	})
	server.AccountReserves = map[string]float64{"local-codex": 0.05}
	rec := httptest.NewRecorder()
	server.handlePoolPin(rec, loopbackRequest(http.MethodPost, "/_subrouter/pool/pin",
		`{"account_id":"local-codex","sessions":[{"agent_type":"codex","session_id":"abc"}]}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("pin into a holdout = %d, want 409: %s", rec.Code, rec.Body.String())
	}
}

// --- failover never walks a session into the holdout ---

// Both retry pickers built their scheduler from s.scheduler(), which carries no
// reserves, so a 429 failover ranked the holdout account like any other.
func TestFailoverPickSkipsAHoldoutAccount(t *testing.T) {
	roll := time.Now().Add(150 * time.Hour)
	server := Server{
		Accounts: []accounts.Account{
			{ID: "limited", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-limited"},
			{ID: "held", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-held"},
			{ID: "other", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-other"},
		},
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "limited", Provider: accounts.ProviderClaude, Fresh: true, Headroom: 0, ShortHeadroom: 0},
			// In its holdout, and rolling far sooner: on pace it outranks "other"
			// (0.04 over 30h against 0.15 over 150h). Past the final day, where
			// the holdout is lifted (PATCHES §60).
			{AccountID: "held", Provider: accounts.ProviderClaude, Fresh: true, Headroom: 0.9, ShortHeadroom: 0.9,
				WeeklyHeadroom: 0.04, WeeklyRemaining: 0.04, WeeklyResetAt: time.Now().Add(30 * time.Hour)},
			{AccountID: "other", Provider: accounts.ProviderClaude, Fresh: true, Headroom: 0.9, ShortHeadroom: 0.9,
				WeeklyHeadroom: 0.15, WeeklyRemaining: 0.15, WeeklyResetAt: roll},
		})),
		AccountReserves: map[string]float64{"held": 0.05},
	}
	for _, pick := range []struct {
		name string
		fn   func() (accounts.Account, error)
	}{
		{"oauthRetryAccount", func() (accounts.Account, error) {
			return server.oauthRetryAccount(context.Background(), accounts.ProviderClaude, "claude", "", "", "", map[string]struct{}{"limited": {}}, true)
		}},
		{"retryAccount", func() (accounts.Account, error) {
			return server.retryAccount(context.Background(), accounts.ProviderClaude, "", map[string]struct{}{"limited": {}}, false)
		}},
	} {
		got, err := pick.fn()
		if err != nil {
			t.Fatalf("%s: %v", pick.name, err)
		}
		if got.ID != "other" {
			t.Fatalf("%s failed over to %q, inside the owner's holdout", pick.name, got.ID)
		}
	}
}

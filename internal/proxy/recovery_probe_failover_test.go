package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// recoveryProbeFixture is claudeFailoverServer with both accounts reading a
// zero: cooked@example.com measured spent, fresh@example.com a zero carried
// forward (Fresh=false) after its usage fetches failed. The session is on
// cooked@. fresh's upstream answers with freshAnswer; cooked always 429s.
type recoveryProbeFixture struct {
	server     Server
	transport  usageLimitRetryTransport
	freshCalls int
}

func newRecoveryProbeFixture(t *testing.T, freshScore selectacct.Score, freshAnswer func() *http.Response) *recoveryProbeFixture {
	t.Helper()
	server, store := claudeFailoverServer(t)
	server.ScoreAccounts = nil
	freshScore.AccountID = "fresh@example.com"
	freshScore.Provider = accounts.ProviderClaude
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "cooked@example.com", Provider: accounts.ProviderClaude, Headroom: 0, ShortHeadroom: 0, Fresh: true},
		freshScore,
	}))
	if _, err := store.Put("claude", "session-probe", "cooked@example.com", ""); err != nil {
		t.Fatal(err)
	}
	f := &recoveryProbeFixture{server: server}
	stub := &stubRoundTripper{responses: func(req *http.Request) *http.Response {
		if strings.Contains(req.Header.Get("Authorization"), "tok-fresh") {
			f.freshCalls++
			return freshAnswer()
		}
		return claudeSpent429(time.Now().Add(time.Hour))
	}}
	f.transport = usageLimitRetryTransport{
		base: stub, server: &f.server, provider: accounts.ProviderClaude,
		agent: "claude", session: "session-probe", account: "cooked@example.com",
		method: http.MethodPost, path: "/v1/messages", maxAttempts: 6,
		sleep: func(context.Context, time.Duration) error { return nil },
	}
	return f
}

func claudeSpent429(reset time.Time) *http.Response {
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
	h.Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(reset.Unix(), 10))
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: h,
		Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`))}
}

func claudeOK() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":"msg_1"}`))}
}

func (f *recoveryProbeFixture) roundTrip(t *testing.T) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader([]byte(`{}`))), nil }
	req.Header.Set("Authorization", "Bearer tok-cooked")
	response, err := f.transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response.StatusCode
}

// fresh@'s mark has lapsed at the reset that the provider named, but its reading is
// an old zero that nothing has replaced. The turn is tried there once, last, and
// not where a mark still stands, where none ever stood, or where the owner keeps
// what is left, nor where its login was refused for good. held@, listed first and
// still marked, ends no search.
func TestUsageFailoverProbesAnAccountWhoseExhaustionMarkLapsed(t *testing.T) {
	lapsed, live := time.Now().Add(-time.Second), time.Now().Add(time.Hour)
	refused := func() *http.Response { return claudeSpent429(live) }
	for _, row := range []struct {
		name   string
		mark   time.Time
		score  selectacct.Score
		answer func() *http.Response
		turns  []int // what each gets
		probes int
		dead   bool // its login was refused for good
	}{
		{"it serves, once for each lapse", lapsed, selectacct.Score{}, claudeOK, []int{200, 429}, 1, false},
		{"it refuses, which ends the turn and marks it again", lapsed, selectacct.Score{}, refused, []int{429, 429}, 1, false},
		{"its mark still stands", live, selectacct.Score{}, claudeOK, []int{429}, 0, false},
		{"it never had a mark", time.Time{}, selectacct.Score{}, claudeOK, []int{429}, 0, false},
		{"its login is dead", lapsed, selectacct.Score{}, claudeOK, []int{429}, 0, true},
		{"it is in its owner's reserve", lapsed, selectacct.Score{Headroom: 0.03, WeeklyRemaining: 0.03}, claudeOK, []int{429}, 0, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newRecoveryProbeFixture(t, row.score, row.answer)
			f.server.AccountReserves = keeping(map[string]float64{"fresh@example.com": 0.05})
			f.server.Accounts = append([]accounts.Account{{ID: "held@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-held"}}, f.server.Accounts...)
			f.server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderClaude, "held@example.com", "", live)
			if !row.mark.IsZero() {
				f.server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderClaude, "fresh@example.com", "", row.mark)
			}
			if f.server = f.server.normalized(); row.dead {
				f.server.refuseLogin(accounts.Account{ID: "fresh@example.com", Provider: accounts.ProviderClaude}, loginRefusal{Kind: loginRevoked})
			}
			stages := 0
			f.transport.fableFallback = func() (*http.Response, bool) { stages++; return nil, false }
			for i, want := range row.turns {
				if got := f.roundTrip(t); got != want {
					t.Errorf("turn %d got %d, want %d", i+1, got, want)
				}
			}
			if f.freshCalls != row.probes || stages != len(row.turns) {
				t.Errorf("%d tries, want %d; the paid routes were asked %d times in %d turns", f.freshCalls, row.probes, stages, len(row.turns))
			}
		})
	}
}

// The probe is the last resort: it replaces only the 429 the client would get
// once every give-up stage has declined. A Fable fallback (Bedrock, the API
// key, Opus) or the peer pool that can serve the turn serves it, and the
// allowance is left for a request with nothing else. Before, a probe candidate
// went first, through the forced-switch peer ranking, and skipped them all: a
// Fable turn Opus would have served locally was forwarded to the box instead.
func TestUsageFailoverTriesEveryGiveUpStageBeforeAProbe(t *testing.T) {
	served := func(stage string) *http.Response {
		response := claudeOK()
		response.Header.Set("X-Test-Stage", stage)
		return response
	}
	for _, tc := range []struct {
		name  string
		stage string
		arm   func(f *recoveryProbeFixture, crossPoolCalls *int)
	}{
		{
			name:  "Opus substitution serves",
			stage: "opus",
			arm: func(f *recoveryProbeFixture, crossPoolCalls *int) {
				f.transport.opusSubstitute = func(string) (*http.Response, bool) { return served("opus"), true }
				f.transport.crossPool = func(accounts.Account, string) (*http.Response, bool) {
					*crossPoolCalls++
					return served("peer-ranking"), true
				}
			},
		},
		{
			name:  "the peer pool serves",
			stage: "remote",
			arm: func(f *recoveryProbeFixture, _ *int) {
				f.transport.remotePool = func(string) (*http.Response, bool) { return served("remote"), true }
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryProbeFixture(t, selectacct.Score{Headroom: 0, ShortHeadroom: 0}, claudeOK)
			f.server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderClaude, "fresh@example.com", "", time.Now().Add(-time.Second))
			crossPoolCalls := 0
			tc.arm(f, &crossPoolCalls)

			req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader([]byte(`{}`)))
			if err != nil {
				t.Fatal(err)
			}
			req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader([]byte(`{}`))), nil }
			response, err := f.transport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if got := response.Header.Get("X-Test-Stage"); got != tc.stage {
				t.Fatalf("served by %q (status %d, fresh calls %d, peer-ranking calls %d); want the %s stage",
					got, response.StatusCode, f.freshCalls, crossPoolCalls, tc.stage)
			}
			if f.freshCalls != 0 || crossPoolCalls != 0 {
				t.Fatalf("fresh calls = %d, peer-ranking calls = %d; want 0 and 0", f.freshCalls, crossPoolCalls)
			}
			fresh := accounts.Account{ID: "fresh@example.com", Provider: accounts.ProviderClaude}
			if !f.server.claimRecoveryProbe(fresh, "") {
				t.Fatal("the allowance was spent although a give-up stage served the turn")
			}
		})
	}
}

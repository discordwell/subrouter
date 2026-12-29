package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
)

func TestClaudeTransientAdmissionCooldown(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name, status, retryAfter string
		want                     time.Duration
	}{
		{name: "headerless", want: time.Second},
		{name: "allowed", status: "allowed", want: time.Second},
		{name: "warning with hint", status: "allowed_warning", retryAfter: "3", want: 3 * time.Second},
		{name: "http date", retryAfter: now.Add(4 * time.Second).Format(http.TimeFormat), want: now.Add(4 * time.Second).Truncate(time.Second).Sub(now)},
		{name: "malformed hint", retryAfter: "oops", want: time.Second},
		{name: "long provider hint", retryAfter: "90", want: 90 * time.Second},
		{name: "bounded pathological hint", retryAfter: "9999999", want: 8 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			control := testAdmissionControl(1, 2)
			key := admissionKeyFor(accounts.ProviderClaude, "a", "claude-opus")
			header := http.Header{}
			header.Set("Anthropic-Ratelimit-Unified-Status", tc.status)
			header.Set("Retry-After", tc.retryAfter)
			// A healthy quota window's reset is not a throttle deadline.
			header.Set("Anthropic-Ratelimit-Unified-Reset", fmt.Sprint(now.Add(7*24*time.Hour).Unix()))
			control.observe(key, http.StatusTooManyRequests, header, now)
			until := control.buckets[key].pausedTil
			if !until.Equal(now.Add(tc.want)) {
				t.Fatalf("cooldown = %v, want %v", until.Sub(now), tc.want)
			}
			if !control.paused(key, now) || control.paused(key, until) {
				t.Fatal("cooldown did not expire at its deadline")
			}
			if control.paused(admissionKeyFor(accounts.ProviderClaude, "b", "claude-opus"), now) ||
				control.paused(admissionKeyFor(accounts.ProviderClaude, "a", "claude-sonnet"), now) {
				t.Fatal("throttle escaped its account/model bucket")
			}
		})
	}
}

func transientThrottleServer(count int) Server {
	s := Server{UsageScoreTTL: time.Hour}
	var scores []selectacct.Score
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("account-%d", i)
		s.Accounts = append(s.Accounts, accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: id})
		scores = append(scores, selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1, Fresh: true})
	}
	s.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
	s.RefreshAccountFn = func(_ context.Context, a accounts.Account) (accounts.Account, error) { return a, nil }
	return s
}

func transientThrottleResponse(status string, retryAfter string) *http.Response {
	header := http.Header{}
	header.Set("Anthropic-Ratelimit-Unified-Status", status)
	header.Set("Retry-After", retryAfter)
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"rate_limit_error"}}`))}
}

// Every caller reaches the original account before its throttle is observed,
// reproducing a concurrent burst. The real physical-attempt wrapper records
// holds, releases bodies and enforces admission. Even with ample retry budget
// and eight accounts, each caller may send to at most one alternate.
func TestClaudeTransient429ConcurrentBurstIsBounded(t *testing.T) {
	s := transientThrottleServer(8)
	const callers = 16
	s.admission = testAdmissionControl(callers, callers*2)
	var entered atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := claudeOverloadRequest("account-0")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req = req.WithContext(ctx)
			seen := map[string]int{}
			base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				token := r.Header.Get("Authorization")
				seen[token]++
				if token == "Bearer account-0" {
					if entered.Add(1) == callers {
						close(start)
					}
					select {
					case <-start:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return transientThrottleResponse("allowed_warning", "10"), nil
			})
			a := &upstreamAttempt{server: &s, provider: accounts.ProviderClaude, account: s.Accounts[0],
				path: "/v1/messages", poolModel: "claude-opus", getBody: req.GetBody, budget: newAttemptBudget(20)}
			transport := upstreamLayers{usageLimit: &usageLimitRetryTransport{method: http.MethodPost, maxAttempts: 8}}.build(base, a)
			resp, err := transport.RoundTrip(req)
			if err != nil && !admissionRejected(err) {
				t.Errorf("round trip: %v", err)
			}
			if resp != nil {
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusTooManyRequests {
					t.Errorf("status=%d, want original transient 429", resp.StatusCode)
				}
			}
			if len(seen) > 2 || seen["Bearer account-0"] != 1 {
				t.Errorf("burst fanned out or retried before Retry-After: %v", seen)
			}
			for token, count := range seen {
				if count != 1 {
					t.Errorf("%s received %d attempts, want one", token, count)
				}
			}
		}()
	}
	wg.Wait()
	for _, a := range s.Accounts {
		if s.SchedulerRef.Get().ForModel("claude-opus").Exhausted(a.Provider, a.ID) {
			t.Fatalf("transient burst poisoned quota for %s", a.ID)
		}
	}
	for _, bucket := range s.admission.snapshot().Accounts {
		if bucket.Active != 0 || bucket.Queued != 0 {
			t.Fatalf("burst leaked admission leases: %+v", bucket)
		}
	}
}

func TestClaudeRetryCandidateSkipsTransientPauseWithoutQuotaExhaustion(t *testing.T) {
	s := transientThrottleServer(2)
	s.admission = testAdmissionControl(1, 2)
	key := admissionKeyFor(accounts.ProviderClaude, "account-1", "claude-opus")
	s.admission.observe(key, http.StatusTooManyRequests, http.Header{}, time.Now())
	// Upstream calls oauthRetryCandidateWithReservation (#644); the fork's
	// failover keeps NoteRouted live debits and takes no reservation.
	if _, err := s.oauthRetryCandidate(context.Background(), accounts.ProviderClaude, "claude", "s", "", "claude-opus", map[string]struct{}{"account-0": {}}, true, false); err == nil {
		t.Fatal("retry selected a throttled account")
	}
	if s.SchedulerRef.Get().ForModel("claude-opus").Exhausted(accounts.ProviderClaude, "account-1") {
		t.Fatal("transient pause was treated as quota exhaustion")
	}
	// A different model remains eligible on the same account.
	got, err := s.oauthRetryCandidate(context.Background(), accounts.ProviderClaude, "claude", "s", "", "claude-sonnet", map[string]struct{}{"account-0": {}}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "account-1" {
		t.Fatalf("picked %s, want account-1", got.ID)
	}
}

func TestClaudeTransient429AlternateBudgetSurvivesOuterReplay(t *testing.T) {
	s := transientThrottleServer(6)
	req := claudeOverloadRequest("account-0")
	a := &upstreamAttempt{server: &s, provider: accounts.ProviderClaude, account: s.Accounts[0],
		path: "/v1/messages", poolModel: "claude-opus", getBody: req.GetBody, budget: newAttemptBudget(20)}
	calls := 0
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			return &http.Response{StatusCode: http.StatusRequestTimeout, Header: http.Header{}, Body: http.NoBody}, nil
		}
		return transientThrottleResponse("allowed", "10"), nil
	})
	transport := upstreamLayers{
		usageLimit:     &usageLimitRetryTransport{method: http.MethodPost, maxAttempts: 6},
		replayablePost: &replayablePostRetryTransport{method: http.MethodPost},
	}.build(base, a)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || calls != 3 {
		t.Fatalf("status=%d calls=%d, want 429 after initial, alternate 408, one outer replay", resp.StatusCode, calls)
	}
}

// A refusal that ends by itself moves no chat to another box or model and takes no
// account from the others. Found in the review of 2026-12-28: with one account of its
// own a machine gave a warm chat to the box at the first short 429.
func TestARefusalThatPassesMovesNoChat(t *testing.T) {
	const opus = "claude-opus-5-6"
	one := map[string]string{"ann": usageRolling(0, 40*time.Hour)}
	for _, row := range []struct {
		name, model string
		own         map[string]string
		times       int32
	}{
		{"a short burst", opus, one, 1},
		{"a longer one", opus, one, 3},
		{"a longer one, and the other account is spent", opus, map[string]string{"ann": usageRolling(0, 40*time.Hour), "abe": boxUsage(100)}, 3},
		{"a longer one under a Fable chat", "claude-fable-5-2", one, 3},
	} {
		t.Run(row.name, func(t *testing.T) {
			l := newLaptopAndBox(t, row.own, map[string]string{"bee": usageRolling(0, 150*time.Hour)}, nil, nil)
			turn := func(chat string) (status int, on string) {
				t.Helper()
				header := claudeCodeHeaders()
				header.Set("X-Claude-Code-Session-Id", chat)
				got := l.post(t, l.home, "/v1/messages?beta=true", strings.Replace(claudeBody(100), opus, row.model, 1), header)
				last := l.provider.last(t)
				if !strings.Contains(last.Body, row.model) {
					t.Errorf("%s went on with another model: %.60s", chat, last.Body)
				}
				return got.status, last.Token
			}
			for _, chat := range []string{"s1", "s2"} {
				if status, on := turn(chat); status != http.StatusOK || on != "tok-ann" {
					t.Fatalf("the first turn of %s: %d on %s", chat, status, on)
				}
			}
			var refusals atomic.Int32
			l.provider.setAnswer(func(_ providerRequest, w http.ResponseWriter) bool {
				if refusals.Add(1) > row.times {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
				return true
			})
			if status, on := turn("s1"); status != http.StatusOK || on != "tok-ann" {
				t.Errorf("the refused turn: %d on %s, want its own account", status, on)
			}
			l.provider.setAnswer(nil)
			for _, chat := range []string{"s2", "s1"} {
				if status, on := turn(chat); status != http.StatusOK || on != "tok-ann" {
					t.Errorf("%s after it: %d on %s, want its own account\n%s", chat, status, on, l.logged())
				}
			}
		})
	}
}

// A plain 403 is about one request, or about an account that nobody lets in. So the
// other box is asked too, and the chat goes there only when that one serves it. A machine
// whose only account answered so gave its chat each 403, while a box had room (found by a
// check, 2026-12-29).
func TestAPlainRefusalIsTakenToTheOtherBox(t *testing.T) {
	soon, late := usageRolling(0, 40*time.Hour), usageRolling(0, 150*time.Hour)
	noFable := strings.Replace(late, "{", fmt.Sprintf(`{"seven_day_oauth_apps":{"utilization":100,"resets_at":%q},`, time.Now().Add(100*time.Hour).Format(time.RFC3339)), 1)
	for _, row := range []struct {
		name, model string
		ann, bee    string // the laptop's account, and the box's. The chat begins on the one that rolls soon
		page        bool
		refuse      string // the tokens that refuse
		status      int
		asked, then string // for the refused turn in this order, and for the next one, once nobody refuses
	}{
		{"its account refuses each turn, and the box has room", "claude-opus-5-6", soon, late, false, "tok-ann", 200, "tok-ann tok-bee", "tok-bee"},
		{"the same with a web page", "claude-opus-5-6", soon, late, true, "tok-ann", 200, "tok-ann tok-bee", "tok-bee"},
		{"the same with Fable", "claude-fable-5-2", soon, late, false, "tok-ann", 200, "tok-ann tok-bee", "tok-bee"},
		{"the same with Fable, of which the box has none", "claude-fable-5-2", soon, noFable, false, "tok-ann", 403, "tok-ann", "tok-ann"},
		{"it lives on the box, and the laptop has room", "claude-opus-5-6", late, soon, false, "tok-bee", 200, "tok-bee tok-ann", "tok-ann"},
		{"the request is refused everywhere", "claude-opus-5-6", soon, late, false, "tok-ann tok-bee", 403, "tok-ann tok-bee", "tok-ann"},
		{"the same, and it lives on the box", "claude-opus-5-6", late, soon, false, "tok-ann tok-bee", 403, "tok-bee tok-ann", "tok-bee"},
		{"the same, and the box has nothing left", "claude-opus-5-6", soon, boxUsage(100), false, "tok-ann", 403, "tok-ann", "tok-ann"},
		{"the same on the box, and the laptop has nothing left", "claude-opus-5-6", boxUsage(100), soon, false, "tok-bee", 403, "tok-bee", "tok-bee"},
	} {
		t.Run(row.name, func(t *testing.T) {
			l := newLaptopAndBox(t, map[string]string{"ann": row.ann}, map[string]string{"bee": row.bee}, nil, nil)
			turn := func(chat string) (got turnResult, asked string) {
				t.Helper()
				l.provider.mu.Lock()
				before := len(l.provider.got)
				l.provider.mu.Unlock()
				header := claudeCodeHeaders()
				header.Set("X-Claude-Code-Session-Id", chat)
				got = l.post(t, l.home, "/v1/messages?beta=true", strings.Replace(claudeBody(100), "claude-opus-5-6", row.model, 1), header)
				l.provider.mu.Lock()
				defer l.provider.mu.Unlock()
				var on []string
				for _, request := range l.provider.got[before:] {
					on = append(on, request.Token)
				}
				return got, strings.Join(on, " ")
			}
			first, _, _ := strings.Cut(row.asked, " ")
			for _, chat := range []string{"s1", "s2"} {
				if got, on := turn(chat); got.status != http.StatusOK || on != first {
					t.Fatalf("the first turn of %s: %d on %s", chat, got.status, on)
				}
			}
			l.provider.setAnswer(func(r providerRequest, w http.ResponseWriter) bool {
				if !strings.Contains(row.refuse, r.Token) {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				said := `{"type":"error","error":{"type":"forbidden","message":"Request not allowed, says ` + r.Token + `"}}`
				if row.page {
					w.Header().Set("Content-Type", "text/html")
					said = "<html>Just a moment...</html>"
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, said)
				return true
			})
			for _, chat := range []string{"s1", "one that begins now"} {
				got, asked := turn(chat)
				if got.status != row.status || asked != row.asked {
					t.Errorf("the refused turn of %s: %d, asked %s, want %d and %s\n%s", chat, got.status, asked, row.status, row.asked, l.logged())
				}
				if got.status != http.StatusOK && !strings.Contains(got.body, "says "+first) || got.header.Get(relay.ReasonHeader) != "" {
					t.Errorf("the client of %s reads %q and %q, want what its own account said", chat, got.body, got.header.Get(relay.ReasonHeader))
				}
			}
			l.provider.setAnswer(nil)
			for chat, want := range map[string]string{"s1": row.then, "s2": first, "new": first} {
				if got, on := turn(chat); got.status != http.StatusOK || on != want {
					t.Errorf("%s after it: %d on %s, want %s\n%s", chat, got.status, on, want, l.logged())
				}
			}
		})
	}
}

// A burst says nothing of the Fable that is left. A chat that began in one went on as
// Opus, though its account had all of its Fable (found by a check, 2026-12-29).
func TestABurstMakesNoFableChatOpus(t *testing.T) {
	l := newLaptopAndBox(t, map[string]string{"ann": usageRolling(0, 40*time.Hour)}, map[string]string{"bee": boxUsage(100)}, nil, nil)
	var refusals atomic.Int32
	l.provider.setAnswer(func(r providerRequest, w http.ResponseWriter) bool {
		if !strings.Contains(r.Body, "claude-fable-5-2") || refusals.Add(1) > 4 {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
		return true
	})
	header := claudeCodeHeaders()
	header.Set("X-Claude-Code-Session-Id", "f1")
	got := l.post(t, l.home, "/v1/messages?beta=true", strings.Replace(claudeBody(100), "claude-opus-5-6", "claude-fable-5-2", 1), header)
	if last := l.provider.last(t); got.status != http.StatusOK || !strings.Contains(last.Body, "claude-fable-5-2") {
		t.Errorf("a new Fable chat in a burst: %d, and the last request was %.60s", got.status, last.Body)
	}
}

// claudeOverloadRequest is a replayable Claude Messages request carrying
// token. Upstream defines it in its overload_stay_on_account_test.go, beside
// the Claude 8-minute ladder tests this fork does not carry (PATCHES §27).
func claudeOverloadRequest(token string) *http.Request {
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader([]byte(`{"model":"claude-opus-4-8"}`)))
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

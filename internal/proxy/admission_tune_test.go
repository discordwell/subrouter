package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// fill starts n requests on key and returns them.
func fill(t *testing.T, control *admissionControl, key admissionKey, n int) []*admissionLease {
	t.Helper()
	leases := make([]*admissionLease, 0, n)
	for range n {
		lease, ok := control.tryAcquire(key, admissionSessionKey{})
		if !ok {
			t.Fatalf("request %d refused on %+v", len(leases), key)
		}
		leases = append(leases, lease)
	}
	t.Cleanup(func() {
		for _, lease := range leases {
			lease.release()
		}
	})
	return leases
}

func bucketLimit(control *admissionControl, key admissionKey) int {
	control.mu.Lock()
	defer control.mu.Unlock()
	if bucket := control.buckets[key]; bucket != nil {
		return bucket.limit
	}
	return control.limits.limitFor(key)
}

// refusal is a provider's 429 with header and no word of a limit.
func refusal(header http.Header) *http.Response {
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header}
}

// throttle has the provider refuse the last of so many turns that run on key at at. Then all of them end.
func throttle(t *testing.T, control *admissionControl, key admissionKey, running int, at time.Time) {
	t.Helper()
	leases := fill(t, control, key, running)
	leases[running-1].observe(refusal(http.Header{}), at)
	for _, lease := range leases {
		lease.release()
	}
}

// A refusal that says nothing of a limit has the account run fewer turns at once, a burst of them counts once, and the account comes back
// to its number by itself, also where nobody waits for it. The owner, 2026-11-19: "I want self-tuning".
func TestAnAccountRunsFewerTurnsAfterARefusalAndMoreAgain(t *testing.T) {
	control := newAdmissionControl()
	most := defaultAdmissionLimits().Limit
	for _, provider := range []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex} {
		if got := admitted(t, control, admissionKeyFor(provider, "owner", "claude-opus")); got != most {
			t.Fatalf("%s: %d turns run at once before any refusal, want %d", provider, got, most)
		}
	}
	key, began := admissionKeyFor(accounts.ProviderClaude, "owner", "claude-opus"), time.Now().Add(-time.Hour)
	takes := func(at time.Duration) int {
		control.mu.Lock()
		defer control.mu.Unlock()
		turns, _ := control.admissionLimitLocked(control.bucketLocked(key), began.Add(at))
		return turns
	}
	const ran = 20
	throttle(t, control, key, ran, began)
	once := takes(time.Minute)
	throttle(t, control, key, ran, began.Add(time.Second))
	throttle(t, control, key, ran, began.Add(2*time.Second))
	if burst := takes(time.Minute); once >= ran || once < ran/2 || burst != once {
		t.Errorf("one refusal while %d ran leaves %d, and three within two seconds %d", ran, once, burst)
	}
	for i := range 40 {
		throttle(t, control, key, ran, began.Add(time.Duration(i+1)*2*takesHold))
	}
	last := 40 * 2 * takesHold
	low := takes(last + time.Minute)
	if low < 1 || low >= once {
		t.Errorf("after forty refusals %d turns run at once", low)
	}
	if later := takes(last + 5*time.Minute); later <= low || later >= most {
		t.Errorf("five minutes after the last refusal %d turns run at once, after %d and before %d", later, low, most)
	}
	if day := takes(last + 24*time.Hour); day != most {
		t.Errorf("a day after the last refusal %d turns run at once, want %d again", day, most)
	}
	// Whoever sets another number has it at once.
	if control.setLimits(limitOf(most - 1)); takes(last+time.Minute) != most-1 {
		t.Errorf("with a number that a person has just set %d turns run at once, want %d", takes(last+time.Minute), most-1)
	}
}

// Turns that wait for a place start as it rises, though none of those that run ends.
func TestATurnThatWaitsStartsAsTheAccountTakesMoreAgain(t *testing.T) {
	control := newAdmissionControl()
	control.setLimits(limitOf(8))
	key := admissionKeyFor(accounts.ProviderClaude, "owner", "claude-opus")
	throttle(t, control, key, 8, time.Now().Add(100*time.Millisecond-takesQuiet)) // the first more comes in a tenth of a second
	fill(t, control, key, 6)
	results := queueAttempts(t, control, key, 2)
	expectGranted(t, results, 0).release()
}

// Whoever the provider is, an account that says "too many at once" runs fewer turns from then on, and one that is spent, or whose
// provider is overloaded, does not. On 2026-12-29, when only Claude's did, 24 agents on a Kimi key that takes ten turns at once met
// 405 refusals in 40 seconds, and 78 of their 492 turns ended in one.
func TestAnAccountOfAnyProviderLearnsFromTooMany(t *testing.T) {
	for _, c := range []struct {
		name, path string
		provider   accounts.Provider
		status     int
		says       string
		fewer      bool
	}{
		{"Kimi", "/kimi/v1/messages", accounts.ProviderKimi, 429, `{"error":{"message":"max organization concurrency: 10, please try again","type":"rate_limit_reached_error"}}`, true},
		{"a Kimi plan", "/kimi/v1/messages", accounts.ProviderKimi, 403, `{"error":{"message":"You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again."}}`, true},
		{"a key", "/openrouter/v1/chat/completions", accounts.ProviderOpenRouter, 429, `{"error":{"code":429,"message":"Rate limit exceeded"}}`, true},
		{"OpenAI", "/v1/responses", accounts.ProviderCodex, 429, `{"error":{"message":"Rate limit reached for requests","code":"rate_limit_exceeded"}}`, true},
		{"Claude", "/v1/messages", accounts.ProviderClaude, 429, `{"type":"error","error":{"type":"rate_limit_error","message":"Too many requests"}}`, true},
		{"a spent Kimi plan", "/kimi/v1/messages", accounts.ProviderKimi, 403, `{"error":{"message":"You've reached your 5-hour usage limit."}}`, false},
		{"a spent OpenAI key", "/v1/responses", accounts.ProviderCodex, 429, `{"error":{"message":"You exceeded your current quota","code":"insufficient_quota"}}`, false},
		{"Kimi is overloaded", "/kimi/v1/messages", accounts.ProviderKimi, 429, `{"error":{"message":"The engine is currently overloaded, please try again later"}}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			refuses := false
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				if refuses {
					w.WriteHeader(c.status)
					_, _ = io.WriteString(w, c.says)
					return
				}
				_, _ = io.WriteString(w, `{}`)
			}))
			defer upstream.Close()
			at, key := mustParseURL(t, upstream.URL), accounts.Account{ID: "key", Provider: c.provider, AuthMode: accounts.AuthModeAPIKey, Token: "k"}
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			handler := Server{
				Sessions: store, Traffic: NewTrafficStats(time.Now()), MaxBodyBytes: 1 << 20,
				Accounts: []accounts.Account{key}, AccountRef: NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{key}, nil),
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
				APIUpstream:  at, ClaudeUpstream: at, ProviderUpstreams: providers.Set{"kimi": at, "openrouter": at},
			}.Handler()
			takesAfterATurn := func(want int) (limit int) {
				r := requestFromHere(http.MethodPost, "http://127.0.0.1"+c.path, strings.NewReader(`{"model":"some-model","messages":[]}`))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Subrouter-Session", "s")
				r.Header.Set("X-Subrouter-No-Retry", "1")
				rec := httptest.NewRecorder()
				if handler.ServeHTTP(rec, r); rec.Code != want {
					t.Fatalf("the turn got %d %s, want %d", rec.Code, rec.Body, want)
				}
				rec = httptest.NewRecorder()
				handler.ServeHTTP(rec, requestFromHere(http.MethodGet, "http://127.0.0.1/_subrouter/traffic", nil))
				var page struct {
					Admission struct{ Accounts []struct{ Limit int } }
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Admission.Accounts) != 1 {
					t.Fatalf("the traffic page: %v, %s", err, rec.Body)
				}
				return page.Admission.Accounts[0].Limit
			}
			before := takesAfterATurn(http.StatusOK)
			refuses = true
			if after := takesAfterATurn(c.status); after < before != c.fewer {
				t.Errorf("it runs %d turns at once after the refusal, and %d before", after, before)
			}
		})
	}
}

package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/selectacct"
)

// clockUsageTransport answers the sweep's usage GET with windows whose resets
// are relative to the CURRENT clock -- inside a synctest bubble that is the
// fake clock.
//
// It records when it answers each upstream usage GET, so a test can hold the
// refresh cadence to the upstream budget the shared window cache enforces.
type clockUsageTransport struct {
	fetches *usageFetchLog
}

type usageFetchLog struct {
	mu sync.Mutex
	at []time.Time
}

func (l *usageFetchLog) times() []time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Time(nil), l.at...)
}

func (c clockUsageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if c.fetches != nil && strings.HasSuffix(req.URL.Path, "/oauth/usage") {
		c.fetches.mu.Lock()
		c.fetches.at = append(c.fetches.at, time.Now())
		c.fetches.mu.Unlock()
	}
	now := time.Now().UTC()
	body := fmt.Sprintf(`{"five_hour":{"utilization":10.0,"resets_at":%q},"seven_day":{"utilization":5.0,"resets_at":%q}}`,
		now.Add(2*time.Hour).Format(time.RFC3339), now.Add(72*time.Hour).Format(time.RFC3339))
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
}

// readsHarness is a daemon reduced to the three things that decide when a
// provider's usage is read: selection (refresh-if-stale), usage-status reads, and
// the clock. Everything runs inside a
// synctest bubble, so the real constants -- a 30 s UsageScoreTTL, the 30 s
// sweep cache, the 2 min usage-window cache -- run unscaled.
type readsHarness struct {
	t      *testing.T
	server Server
}

func newReadsHarness(t *testing.T, transport http.RoundTripper) *readsHarness {
	t.Helper()
	ref := cacheTestAccountRef(t, transport)
	loaded, err := loadAccountRefAccounts(ref.store, ref.claudeStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref.accounts = loaded
	return &readsHarness{
		t: t,
		server: Server{
			AccountRef:    ref,
			SchedulerRef:  selectacct.NewSchedulerRef(selectacct.Scheduler{}),
			UsageScoreTTL: 30 * time.Second,
		},
	}
}

// readStatus is one GET /_subrouter/usage-status, the same handler the peer's
// capacity probe reaches on the public listener. Safe off the test goroutine.
func (h *readsHarness) readStatus() {
	rec := httptest.NewRecorder()
	h.server.handleUsageStatus(rec, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status", nil))
	if rec.Code != http.StatusOK {
		h.t.Errorf("usage-status = %d %q", rec.Code, rec.Body.String())
	}
}

// run drives traffic (one request every requestEvery, each on its own
// goroutine, so requests keep arriving while one of them is inside a slow
// refresh, as they do in production) and, when readEvery > 0, a reader on its
// own goroutine, for span of simulated time. It primes the daemon the way a
// running one is: one status sweep and one completed scheduled refresh.
func (h *readsHarness) run(requestEvery, readEvery, span time.Duration) {
	h.readStatus()
	h.server.SchedulerRef.SetUpdatedAt(time.Time{})
	h.server.refreshUsageScoresIfStale(context.Background())

	stop := make(chan struct{})
	var readers sync.WaitGroup
	if readEvery > 0 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(readEvery):
					h.readStatus()
				}
			}
		}()
	}
	var requests sync.WaitGroup
	for elapsed := requestEvery; elapsed <= span; elapsed += requestEvery {
		time.Sleep(requestEvery)
		requests.Add(1)
		go func() {
			defer requests.Done()
			h.server.refreshUsageScoresIfStale(context.Background())
		}()
	}
	close(stop)
	readers.Wait()
	requests.Wait()
}

// The usage endpoints rate-limit per IP, and a burst of 429s once zeroed healthy
// scores. However often usage-status is read, by a page, a script or another box, and
// while requests refresh the scores every 30 s, an account is fetched upstream only
// when its entry in the window cache expires: at most once per usageWindowsTTL, and by
// each of the two at that instant. The budget is not met by a refresh that never runs.
func TestFrequentUsageStatusReadsDoNotMultiplyUpstreamUsageFetches(t *testing.T) {
	for _, tc := range []struct {
		name      string
		readEvery time.Duration
	}{
		{name: "no status reader", readEvery: 0},
		{name: "reads every 10s", readEvery: 10 * time.Second},
		{name: "reads every second", readEvery: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fetches := &usageFetchLog{}
				h := newReadsHarness(t, clockUsageTransport{fetches: fetches})

				const requestEvery, span = 2 * time.Second, 10 * time.Minute
				h.run(requestEvery, tc.readEvery, span)

				// Group the upstream GETs into occasions: fetches at one
				// instant are concurrent misses of one expired entry.
				var occasions []time.Time
				perOccasion := map[time.Time]int{}
				for _, at := range fetches.times() {
					if perOccasion[at] == 0 {
						occasions = append(occasions, at)
					}
					perOccasion[at]++
				}
				for i := 1; i < len(occasions); i++ {
					if gap := occasions[i].Sub(occasions[i-1]); gap < usageWindowsTTL {
						t.Fatalf("upstream usage fetched again %s after the last fetch (window cache %s): "+
							"a usage-status read or the scheduled refresh went around the shared window cache; "+
							"fetch occasions %v", gap, usageWindowsTTL, occasions)
					}
				}
				// Priming plus one per window-cache lifetime across the span.
				if budget := int(span/usageWindowsTTL) + 1; len(occasions) > budget {
					t.Fatalf("%d upstream usage fetch occasions for one account over %s (budget %d, one per %s)",
						len(occasions), span, budget, usageWindowsTTL)
				}
				for at, n := range perOccasion {
					// One per consumer that can miss an expired entry at once:
					// the read's sweep and the scheduled refresh.
					if n > 2 {
						t.Fatalf("%d concurrent upstream usage fetches for one account at %s: more than one per consumer",
							n, at.Format(time.TimeOnly))
					}
				}
				if least := int(span / usageWindowsTTL); len(occasions) < least {
					t.Fatalf("usage was fetched %d times over %s, want it as fresh as the window cache allows (%d)", len(occasions), span, least)
				}
			})
		})
	}
}

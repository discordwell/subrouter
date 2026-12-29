package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// gatedTransport is Anthropic for one login: it renews it, and answers its usage page. Once it is gated, whoever asks waits until
// it is released, or gives up.
type gatedTransport struct {
	mu      sync.Mutex
	gated   bool
	calls   int
	arrived chan struct{}
	release chan struct{}
}

func newGatedTransport() *gatedTransport {
	return &gatedTransport{arrived: make(chan struct{}, 1), release: make(chan struct{})}
}

func (g *gatedTransport) gate() { g.mu.Lock(); defer g.mu.Unlock(); g.gated = true }

func (g *gatedTransport) count() int { g.mu.Lock(); defer g.mu.Unlock(); return g.calls }

func (g *gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if req.Method == http.MethodPost {
		body := `{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":3600}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	}
	g.mu.Lock()
	g.calls++
	gated := g.gated
	g.mu.Unlock()
	if gated {
		select {
		case g.arrived <- struct{}{}:
		default:
		}
		select {
		case <-g.release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return usageOKResponse(), nil
}

// loginEnded has the only login of ref run out, so that a look at the account begins with a renewal.
func loginEnded(t *testing.T, ref *AccountRef) {
	t.Helper()
	if err := ref.claudeStore.ImportProfileCredential("claude@example.com", agentclaude.CredentialInfo{AccessToken: "old", RefreshToken: "old", SubscriptionType: "max", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
}

func setSweepTime(t *testing.T, d time.Duration) {
	previous := usageSweepTimeout
	usageSweepTimeout = d
	t.Cleanup(func() { usageSweepTimeout = previous })
}

// pageAges is time in which the page of ref, and the figures under it, grow old enough to be asked for again.
func pageAges(ref *AccountRef) {
	ref.usageWindowsMu.Lock()
	for key, entry := range ref.usageWindows {
		entry.at = time.Now().Add(-usageWindowsTTL - time.Minute)
		ref.usageWindows[key] = entry
	}
	ref.usageWindowsMu.Unlock()
	ref.usageStatusMu.Lock()
	ref.usageStatusAt = time.Now().Add(-usageStatusCacheTTL - time.Second)
	ref.usageStatusMu.Unlock()
}

// The incident: a machine looked at a box and left after three seconds, the round of the box ended with it, and each account that
// had not been reached yet read as one whose login is dead, for all who asked in the next half minute. A round belongs to nobody.
func TestUsageStatusesSweepOutlivesCallerCancellation(t *testing.T) {
	ref := cacheTestAccountRef(t, newGatedTransport())
	loginEnded(t, ref)
	left, leave := context.WithCancel(t.Context())
	leave()
	for _, who := range []context.Context{left, t.Context()} {
		page := httptest.NewRecorder()
		Server{AccountRef: ref}.handleUsageStatus(page, loopbackRequest(http.MethodGet, "/_subrouter/usage-status", "").WithContext(who))
		var rows []AccountUsageStatus
		if err := json.Unmarshal(page.Body.Bytes(), &rows); err != nil || len(rows) != 1 || !rows[0].AuthChecked || !rows[0].AuthValid || !rows[0].Refreshed || rows[0].Error != "" || len(rows[0].Windows) == 0 {
			t.Fatalf("the page says %s (%v), want a renewed login with its figures", page.Body, err)
		}
	}
}

// A round that runs out of time says so of the accounts that it did not reach (sweep_cut). A reader takes nobody looked for the
// opposite of it is dead, and a figure from before for no more than that.
func TestWhatACutRoundSays(t *testing.T) {
	for name, c := range map[string]struct {
		before, reached bool // the account was read before; the login is looked at, and the figures do not come in time
	}{
		"nobody ever looked":               {},
		"older figures":                    {before: true},
		"the login is well":                {reached: true},
		"the login is well, older figures": {before: true, reached: true},
	} {
		t.Run(name, func(t *testing.T) {
			provider := newGatedTransport()
			ref := cacheTestAccountRef(t, provider)
			if c.before {
				if rows := ref.UsageStatuses(t.Context()); len(rows) != 1 || len(rows[0].Windows) == 0 || rows[0].SweepCut {
					t.Fatalf("a whole round says %+v", rows)
				}
				pageAges(ref)
			}
			if c.reached {
				setSweepTime(t, 100*time.Millisecond)
				provider.gate()
			} else {
				setSweepTime(t, 0)
				if !c.before {
					loginEnded(t, ref)
				}
			}
			rows := ref.UsageStatuses(t.Context())
			if len(rows) != 1 {
				t.Fatalf("the page says %+v", rows)
			}
			row := rows[0]
			if !row.SweepCut || row.UsageFresh || row.AuthChecked != c.reached || row.AuthValid != (c.reached || c.before) || (len(row.Windows) > 0) != c.before {
				t.Errorf("the page says %+v", row)
			}
			if c.before == strings.Contains(row.Error, context.DeadlineExceeded.Error()) {
				t.Errorf("its error is %q", row.Error)
			}
		})
	}
}

// Whoever looks while a round runs gets the last page at once: each who waited gave up on the box, and took it for unread. Without
// a page there is no answer (503), and not an empty list, which says that the box has no accounts. What an account changed since a
// round began that round says nothing of, now or later.
func TestWhoLooksWhileARoundRuns(t *testing.T) {
	begins := func(ref *AccountRef, provider *gatedTransport) (ends func()) {
		provider.gate()
		over := make(chan struct{})
		go func() { defer close(over); ref.UsageStatuses(context.Background()) }()
		<-provider.arrived
		return func() { close(provider.release); <-over }
	}
	provider := newGatedTransport()
	ref := cacheTestAccountRef(t, provider)
	ref.UsageStatuses(t.Context())
	pageAges(ref)
	ends := begins(ref, provider)
	asked := provider.count()
	look, leave := context.WithTimeout(t.Context(), 2*time.Second)
	defer leave()
	if rows, ok := ref.UsageStatusesAvailable(look); !ok || len(rows) != 1 || len(rows[0].Windows) == 0 || provider.count() != asked {
		t.Errorf("beside a round the page says %+v after %d questions more, want the last one", rows, provider.count()-asked)
	}
	ends()

	provider = newGatedTransport()
	ref = cacheTestAccountRef(t, provider)
	ends = begins(ref, provider)
	setSweepTime(t, 0) // for the next who look
	page := httptest.NewRecorder()
	Server{AccountRef: ref}.handleUsageStatus(page, loopbackRequest(http.MethodGet, "/_subrouter/usage-status", ""))
	if page.Code != http.StatusServiceUnavailable {
		t.Errorf("with no page yet the answer is %d %s", page.Code, page.Body)
	}
	changed := make(chan struct{})
	go func() { ref.InvalidateUsageStatusCache(); close(changed) }()
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Error("a change of the accounts waits for the round")
	}
	ends()
	ref.usageWindowsMu.Lock()
	ref.usageWindows = nil
	ref.usageWindowsMu.Unlock()
	if rows := ref.UsageStatuses(t.Context()); len(rows) != 1 || len(rows[0].Windows) != 0 {
		t.Errorf("the round from before the change is remembered: %+v", rows)
	}
}

package proxy

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// A turn goes down through layers that each may send it again or to another account: for a spent limit, for a dead connection, for a
// provider at capacity, by another region. While each kept its own idea of the account, one was charged for another's refusal. So
// whatever the layers do: the answer names the account that gave it, its tokens are booked there, and the chat stays there. Each account
// is charged for what it answered itself, a turn is counted on the account that has it and on no other, and all layers together send it
// a few times at most.
func TestTheLayersOfATurnAgreeOnItsAccount(t *testing.T) {
	const spent, burst, busy, unlabelled, expired, late, sealed, served = "spent", "a burst", "busy", "busy, says a stream without a type", "expired", "late", "sealed", "served"
	const nobody, somebody = -1, -2
	for _, c := range []struct {
		name    string
		region  bool                               // the chat goes by another region
		answers func(call int, account int) string // one after the other
		charged []int                              // accounts that take no turn any more
		by      int                                // who serves it
		stays   bool                               // the chat, where it was
	}{
		{"one has spent its limit", false, func(_, account int) string { return []string{spent, served, served}[account] }, []int{0}, 1, false},
		{"one is busy, and the next one's login has ended", false, func(call, _ int) string { return map[int]string{0: unlabelled, 1: unlabelled, 2: expired}[call] }, []int{1}, 2, false},
		{"one of a region has spent its limit, and the next is busy", true, func(_, account int) string { return []string{spent, busy, served}[account] }, []int{0}, 2, false},
		{"one has spent its limit, and the next one's connection dies", false, func(call, _ int) string { return map[int]string{0: spent, 1: late}[call] }, []int{0}, somebody, false},
		{"one has too many at once", false, func(call, _ int) string { return map[int]string{0: burst}[call] }, nil, somebody, true},
		{"nothing works", false, func(call, _ int) string { return []string{late, busy}[call%2] }, nil, nobody, true},
		{"nothing works, and its reasoning cannot be read", false, func(call, _ int) string { return []string{sealed, late}[call%2] }, nil, nobody, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var ref *selectacct.SchedulerRef
			var calls atomic.Int32
			var seen []string
			last := -1
			pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var account int
				_, _ = fmt.Sscanf(r.Header.Get("Authorization"), "Bearer oauth-token-%d", &account)
				says := c.answers(int(calls.Add(1))-1, account)
				seen, last = append(seen, fmt.Sprintf("%d%s %s", account, r.Header.Get(codexEgressHeader), says)), account
				key := selectacct.ScoreKey(accounts.ProviderCodex, fmt.Sprint("codex-account-", account))
				if now := ref.InflightCounts(); !maps.Equal(now, map[string]int{key: 1}) {
					t.Errorf("while account %d has the turn it is counted on %v", account, now)
				}
				switch says {
				case spent:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"quota"}}`)
				case burst:
					w.WriteHeader(http.StatusTooManyRequests)
				case expired:
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, `{"error":{"code":"token_expired","message":"expired"}}`)
				case late:
					w.WriteHeader(http.StatusRequestTimeout)
				case sealed:
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}}`)
				case unlabelled:
					codexStreams(codexNoRoom)(w)
				case busy:
					codexEgressWriteOverloaded(w)
				default:
					codexEgressWriteCompleted(w, fmt.Sprint(account))
				}
			}))
			defer pool.Close()
			var regions []*url.URL
			if c.region {
				regions = append(regions, codexEgressTestProxy(t, "fra", new(atomic.Int32)))
			}
			server := codexEgressServer(t, mustParseURL(t, pool.URL), regions, 3)
			ref = selectacct.NewSchedulerRef(server.Scheduler)
			server.SchedulerRef, server.TokenUsage = ref, NewTokenUsageRecorder("", nil)
			noGap := func() time.Duration { return 0 }
			server.CodexOverloadFailover = &CodexOverloadFailoverConfig{Enabled: true, sameAccountGap: noGap, switchGap: noGap}
			server.codexEgressSessions = newAzureCodexSticky()
			if c.region {
				server.codexEgressSessions.pin(azureCodexSessionKeyFor("codex", "chat"), 0)
			}
			if _, err := server.Sessions.Put("codex", "chat", "codex-account-0", ""); err != nil {
				t.Fatal(err)
			}
			proxy := newProxyTestServer(t, server.Handler())

			turn := func() (*http.Response, string) {
				request, _ := http.NewRequest(http.MethodPost, proxy.URL+"/responses", strings.NewReader(
					`{"model":"gpt-6-astra","input":[{"type":"reasoning","id":"rs_1","encrypted_content":"sealed","summary":[]}]}`))
				request.Header = http.Header{"Content-Type": {"application/json"}, "Session-Id": {"chat"}}
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				body, _ := io.ReadAll(response.Body)
				return response, string(body)
			}
			response, body := turn()

			if c.by == nobody {
				if int(calls.Load()) > replayablePostMaxAttempts || response.StatusCode == http.StatusOK && strings.Contains(body, "served-from") {
					t.Errorf("sent %d times: %v; answered %d %s", calls.Load(), seen, response.StatusCode, body)
				}
				return
			}
			by := fmt.Sprint("codex-account-", last)
			on := map[bool]string{false: by, true: "codex-account-0"}[c.stays]
			if chat, _ := server.Sessions.Get("codex", "chat"); response.StatusCode != http.StatusOK || !strings.Contains(body, fmt.Sprint("served-from-", last)) ||
				c.by >= 0 && last != c.by || response.Header.Get(subrouterAccountHeader) != by || chat.AccountID != on {
				t.Errorf("answered %d by %q, and the chat is on %q; the provider saw %v", response.StatusCode, response.Header.Get(subrouterAccountHeader), chat.AccountID, seen)
			}
			for account := range 3 {
				if _, charged := ref.ExhaustedUntilFor(accounts.ProviderCodex, fmt.Sprint("codex-account-", account), ""); charged != slices.Contains(c.charged, account) {
					t.Errorf("account %d is charged: %v; the provider saw %v", account, charged, seen)
				}
			}
			waitUntil(t, "the turn to be counted no more", func() bool { return len(ref.InflightCounts()) == 0 })
			awaitTokenUsageRequests(t, server.TokenUsage, 1)
			if used := singleTokenUsageRow(t, server.TokenUsage, nil); used.AccountID != by {
				t.Errorf("its tokens are booked on %s, and %s answered", used.AccountID, by)
			}
			if c.region {
				// The region was for the account that is spent.
				if turn(); !strings.HasPrefix(seen[0], "0fra") || strings.Contains(seen[len(seen)-1], "fra") {
					t.Errorf("the provider saw %v, want the region at first and not in the next turn", seen)
				}
			}
		})
	}
}

// The same count holds for Claude's overloads, which are waited out where the turn is, and for the replay above them.
func TestTheLayersOfAClaudeTurnShareOneCountOfTries(t *testing.T) {
	answers, calls := []int{500, 500, http.StatusRequestTimeout}, 0
	budget := newAttemptBudget(2)
	overloads := usageLimitRetryTransport{
		base: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: answers[(calls-1)%len(answers)], Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"error":{"type":"overloaded_error"}}`)), Request: request}, nil
		}),
		provider: accounts.ProviderClaude, maxAttempts: replayablePostMaxAttempts, budget: budget,
		sleep: func(context.Context, time.Duration) error { return nil },
	}
	request, err := http.NewRequest(http.MethodPost, "https://upstream.invalid/v1/messages", strings.NewReader(`{"model":"claude","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	response, err := replayablePostRetryTransport{base: overloads, budget: budget}.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.Body.Close(); calls != 3 {
		t.Errorf("sent %d times with two tries more, want 3", calls)
	}
}

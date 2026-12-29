package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// pageAfterAClaim is a provider that lets a usage page fail for a while after a claim. Nobody may ask for the page before the
// time that the provider named, or while another reader waits for it.
type pageAfterAClaim struct {
	t       *testing.T
	next    http.RoundTripper
	does    func(since time.Duration, asClaudeCode bool) string // "" answers
	claimed time.Time

	mu      sync.Mutex
	refused time.Time // a reader who waited for his turn asks in that moment, and nobody after it
	until   time.Time
	reads   int // at a time
	asked   []time.Duration
	good    time.Duration // when it answered first, or notYet
}

const notYet = 100 * time.Hour

func (p *pageAfterAClaim) RoundTrip(req *http.Request) (*http.Response, error) {
	if p.claimed.IsZero() || !strings.HasSuffix(req.URL.Path, "/usage") {
		if strings.HasSuffix(req.URL.Path, "/reset_rate_limits") || strings.HasSuffix(req.URL.Path, "/consume") {
			p.claimed = time.Now()
		}
		return p.next.RoundTrip(req)
	}
	since, asClaudeCode := time.Since(p.claimed), req.URL.Query().Get("skip_spend") == "1"
	p.mu.Lock()
	if time.Now().Before(p.until) && time.Now().After(p.refused) || p.reads > 0 {
		p.t.Errorf("the page is asked %v after the claim, %v too early and beside %d other readers", since, time.Until(p.until), p.reads)
	}
	p.asked, p.reads = append(p.asked, since), p.reads+1
	p.mu.Unlock()
	time.Sleep(3 * time.Second)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads--
	switch does := p.does(since, asClaudeCode); does {
	case "gone":
		return nil, errors.New("dial tcp: connection refused")
	case "busy":
		p.refused, p.until = time.Now(), time.Now().Add(90*time.Second)
		return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Header: http.Header{"Retry-After": {"90"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
	default:
		response, err := p.next.RoundTrip(req)
		if err != nil || does == "" {
			p.good = min(p.good, since)
			return response, err
		}
		body, _ := io.ReadAll(response.Body)
		body = bytes.Replace(body, []byte(`"cedar_ember":`), []byte(map[string]string{
			"names no resets":  `"nobody_knows_this":`,
			"cannot read them": `"cedar_ember":{"eligible":false,"ineligible_reason":"` + agentclaude.ResetUnavailableReason + `"},"nobody_knows_this":`}[does]), 1)
		response.Body = io.NopCloser(bytes.NewReader(body))
		return response, nil
	}
}

// After a claim the account is read again as soon as the provider allows it, and never before (the owner's ruling of
// 2026-11-23), so that the page shows what is left. Until then the row says that it goes by the claim. One reader is enough,
// one that fails tries later and later, and two hours after the claim nobody tries any more.
func TestAfterAClaimTheAccountIsReadAsSoonAsItMayBe(t *testing.T) {
	until := func(end time.Duration, does string) func(time.Duration, bool) string {
		return func(since time.Duration, _ bool) string {
			if since < end {
				return does
			}
			return ""
		}
	}
	ownBusy := func(since time.Duration, asClaudeCode bool) string {
		if !asClaudeCode {
			return "names no resets"
		}
		return until(80*time.Second, "busy")(since, true)
	}
	for name, c := range map[string]struct {
		does        func(time.Duration, bool) string
		looks       time.Duration // when somebody looks at the daemon's page, here while it reads again
		refresh     time.Duration // from when on somebody has it ask anew each second
		first, last time.Duration
		most        int // reads
	}{
		"it is busy, and somebody looks at once":                               {does: until(80*time.Second, "busy"), looks: 5 * time.Second, first: 90 * time.Second, last: 2 * time.Minute, most: 2},
		"it is busy, and somebody looks later":                                 {does: until(80*time.Second, "busy"), looks: 100 * time.Second, first: 90 * time.Second, last: 2 * time.Minute, most: 2},
		"nobody answers for ten minutes":                                       {does: until(10*time.Minute, "gone"), first: 10 * time.Minute, last: 20 * time.Minute, most: 9},
		"nobody answers any more":                                              {does: until(notYet, "gone"), first: notYet, last: notYet, most: 20},
		"it cannot read them for ten minutes":                                  {does: until(10*time.Minute, "cannot read them"), first: 10 * time.Minute, last: 20 * time.Minute, most: 9},
		"it names no resets, and is busy when it is asked as Claude Code asks": {does: ownBusy, refresh: time.Second, first: 90 * time.Second, last: 3 * time.Minute, most: 6},
		"it names no resets, and is busy for somebody who looks": {refresh: 4 * time.Second, first: 90 * time.Second, last: 3 * time.Minute, most: 3, does: func(since time.Duration, _ bool) string {
			if since < time.Second {
				return "names no resets"
			}
			return until(80*time.Second, "busy")(since, true)
		}},
	} {
		for _, codex := range []bool{false, true} {
			if codex && name != "it is busy, and somebody looks at once" {
				continue // the same code reads again for both
			}
			t.Run(fmt.Sprintf("%s, Codex %v", name, codex), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					page := &pageAfterAClaim{t: t, does: c.does, good: notYet}
					server, id := claimedServer(t, page, codex)
					logs := &syncBuffer{}
					server.Lifecycle, server.Logger = NewLifecycle(), slogJSON(logs)
					ctx, stop := context.WithCancel(t.Context())
					defer func() { stop(); time.Sleep(time.Minute) }() // what a last look at the page began ends too
					go server.RunClaimFollowUps(ctx, 10*time.Second)
					claimRows(t, server)
					time.Sleep(time.Second)
					if codex {
						postCodexRedeem(t, server, id)
					} else {
						postClaudeReset(t, http.HandlerFunc(server.handleClaudeReset), oneCallClaim)
					}
					if !codex {
						board := poolRowsOf(t, server)[id] // which nobody has read since the claim
						if row := claimRows(t, server)[id]; !row.ResetsFromClaim || !board.ResetsFromClaim || *row.ComplimentaryReset.Remaining != 1 {
							t.Errorf("after the claim the row says %+v, and the pool page %v, want one reset left, by the claim", row, board.ResetsFromClaim)
						}
					}
					for time.Since(page.claimed) < min(2*c.last, 3*time.Hour) {
						time.Sleep(time.Second)
						look := func(how string) {
							server.handleUsageStatus(httptest.NewRecorder(), loopbackRequest(http.MethodGet, "/_subrouter/usage-status"+how, ""))
						}
						switch since := time.Since(page.claimed).Truncate(time.Second); {
						case c.looks > 0 && since == c.looks:
							look("")
						case c.refresh > 0 && since >= c.refresh && since < 80*time.Second:
							go look("?refresh=1")
						}
					}
					page.mu.Lock()
					asked, good := page.asked, page.good
					page.mu.Unlock()
					if len(asked) == 0 || len(asked) > c.most || good < c.first || good > c.last || asked[len(asked)-1] > 2*time.Hour {
						t.Fatalf("the page was asked at %v, and told at %v, want it between %v and %v after %d questions at most", asked, good, c.first, c.last, c.most)
					}
					if said := len(jsonLogLines(logs, noReadingAfterClaimMessage)); (said == 1) != (good == notYet) || said > 1 {
						t.Errorf("the log says %d times that nobody could read the account", said)
					}
					if row := claimRows(t, server)[id]; good < notYet && (row.ResetsFromClaim || len(row.NotReadSinceClaim) != 0 || len(row.Resets) != 1 || row.Resets[0].ExpiresAt == "") {
						t.Errorf("then the row says %+v, want what the page says and when the next reset ends", row)
					}
				})
			})
		}
	}
}

// claimedServer is a daemon with one account at its limit that has two saved resets, whose provider answers through page.
func claimedServer(t *testing.T, page *pageAfterAClaim, codex bool) (Server, string) {
	if codex {
		f := &codexClaimFake{t: t, accounts: map[string]*codexClaimAccount{}, byAuth: map[string]string{}, consuming: make(chan struct{}, 1)}
		server, id := codexRedeemDaemon(t, page)
		for _, account := range storedPoolAccounts(t, server.AccountRef.store) {
			f.byAuth[account.AuthorizationHeader()] = account.ID
			f.accounts[account.ID] = &codexClaimAccount{used: 100, credits: heldCodexCredits("credit-0", "credit-1")}
		}
		page.next = proxyRoundTripFunc(f.chatgpt)
		return server, id
	}
	fake := &anthropicFake{t: t, claimBody: `{"result":"reset","resets_left":1}`}
	left := func(n int) string {
		return resetBlock(true, true, true, false, n, time.Now().Add(20*24*time.Hour))
	}
	fake.block, fake.afterClaim = left(2), left(1)
	server, _ := resetDaemon(t, fake)
	page.next, server.AccountRef.client = server.AccountRef.client.Transport, &http.Client{Transport: page}
	server.AccountRef.EnableClaudeResetFallback(time.Hour)
	if err := server.AccountRef.claudeStore.ImportProfileCredential("held", agentclaude.CredentialInfo{AccessToken: "held-access", RefreshToken: "held-refresh",
		SubscriptionType: "max", ExpiresAt: time.Now().Add(8 * time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	return server, "held"
}

// The reading that a Codex redeem makes itself counts, also while OpenAI answers none of the next, and so does the next one: the
// row says what is left by it, and no more by the redeem. The redeem has read the list of credits too, so nobody asks for that again.
func TestAfterARedeemTheRowGoesByTheNewestReading(t *testing.T) {
	credits := heldCodexCredits("credit-0", "credit-1")
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 100, credits: credits}})
	list := f.server.AccountRef.sharedHeldResets()
	f.server.readDueCodexCredits(t.Context(), time.Now())
	list.reads.Wait()
	if result := f.byHand(nil); !result.Reset {
		t.Fatalf("the redeem came to %+v", result)
	}
	lists := f.creditLists
	f.server.readDueCodexCredits(t.Context(), time.Now())
	if list.reads.Wait(); f.creditLists != lists {
		t.Errorf("OpenAI is asked for the list of credits %d times after the redeem that read it", f.creditLists-lists)
	}
	well := f.server.AccountRef.client
	f.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") })}
	left := func(when string, want int) {
		t.Helper()
		f.server.AccountRef.InvalidateUsageStatusCache()
		if row := claimRows(t, f.server)[heldCodex]; row.ResetsFromClaim || row.ComplimentaryReset == nil || *row.ComplimentaryReset.Remaining != want {
			t.Errorf("%s the row says %+v, by the redeem: %v, want %d resets left by a reading", when, row.ComplimentaryReset, row.ResetsFromClaim, want)
		} else if row.Resets[0].ExpiresAt != credits[1].ExpiresAt {
			t.Errorf("%s the next reset is %+v, want the one that ends at %s", when, row.Resets[0], credits[1].ExpiresAt)
		}
	}
	left("while OpenAI is silent,", 1)
	f.set(heldCodex, func(a *codexClaimAccount) { a.credits = append(a.credits, heldCodexCredits("credit-2")...) })
	f.server.AccountRef.client = well
	left("once OpenAI has given another,", 2)
}

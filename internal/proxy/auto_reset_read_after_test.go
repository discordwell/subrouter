package proxy

import (
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A pageAfter is what an account's usage page answers once a claim went out for it.
type pageAfter string

const (
	pageServes pageAfter = "serves"
	// The rest are 429, as Anthropic answers a login that reads the page too often, with
	// the figures that the head of such an answer may carry.
	pageRefuses   pageAfter = "refuses"
	pageHoursOnly pageAfter = "refuses, with a figure for the five hours"
	pageWithWeek  pageAfter = "refuses, with a figure for the week"
)

type claudePageAfter struct {
	f       *claudeClaimFake
	account string
	mu      sync.Mutex
	answer  pageAfter
	before  bool // it answers so before a claim too, and holds off for a minute
}

// answerReadsAfterClaim has the usage page of account answer so after its first claim.
func answerReadsAfterClaim(d *claudeClaimDaemon, f *claudeClaimFake, account string, answer pageAfter) *claudePageAfter {
	r := &claudePageAfter{f: f, account: account, answer: answer}
	d.server.AccountRef.client = &http.Client{Transport: r}
	return r
}

func (r *claudePageAfter) set(answer pageAfter, before bool) {
	r.mu.Lock()
	r.answer, r.before = answer, before
	r.mu.Unlock()
}

func (r *claudePageAfter) RoundTrip(req *http.Request) (*http.Response, error) {
	claims, _ := r.f.counts()
	r.mu.Lock()
	answer, before := r.answer, r.before
	r.mu.Unlock()
	if req.URL.Path != "/api/oauth/usage" || req.Header.Get("Authorization") != "Bearer tok-"+r.account || claims == 0 && !before || answer == pageServes {
		return r.f.anthropic(req)
	}
	header := http.Header{"Content-Type": {"application/json"}, "Retry-After": {map[bool]string{false: "1", true: "60"}[before]}}
	name, used := "5h", 0.1
	if answer == pageWithWeek {
		r.f.mu.Lock()
		name, used = "7d", r.f.profiles[r.account].week/100
		r.f.mu.Unlock()
	}
	if answer != pageRefuses {
		for figure, is := range map[string]string{"Status": "allowed", "Utilization": strconv.FormatFloat(used, 'f', -1, 64), "Reset": strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10)} {
			header.Set("Anthropic-Ratelimit-Unified-"+name+"-"+figure, is)
		}
	}
	return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Header: header,
		Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error"}}`)), Request: req}, nil
}

// Anthropic used the reset of the first automatic claim on a live pool, and refused the usage page a
// second later (2026-11-23). It says itself that it used the reset, so the turn that waited goes on
// where it was, whatever marks others left there meanwhile, and the row shows the week whole, with the
// roll that it had and no figure from before the claim. The turn's own answer is the first news. A
// week that is still spent costs the turn one more try, and no other reset.
func TestATurnGoesOnAfterAClaimThoughNobodyCanReadTheWeek(t *testing.T) {
	const inPlace, moved = "held 429, held 200", "held 429, spare 200"
	for _, c := range []struct {
		words  string
		page   pageAfter
		old    bool // the page held off before the claim, so the daemon has older figures alone
		answer http.Header
		stuck  bool // the claim gave nothing back
		served string
		used   float64 // what the row says of the week
	}{
		{words: "the page refuses", page: pageRefuses, served: inPlace},
		{words: "it has a figure for the five hours alone", page: pageHoursOnly, served: inPlace},
		{words: "the daemon has figures from before the claim alone", page: pageServes, old: true, served: inPlace},
		{words: "the turn's answer tells", page: pageRefuses, served: inPlace, used: 5, answer: http.Header{"Anthropic-Ratelimit-Unified-7d-Status": {"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.05"}, "Anthropic-Ratelimit-Unified-7d-Reset": {strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10)}}},
		{words: "the week is spent all the same", page: pageRefuses, stuck: true, served: "held 429, " + moved, used: 100},
	} {
		t.Run(c.words, func(t *testing.T) {
			setAutoResetForTest(t, AutoResetReal, true)
			f := newClaudeClaimFake(t, heldWeek())
			f.hold = make(chan struct{})
			plain := f.daemon(t, "")
			answers := http.Header{}
			d := withReplyHeaders(t, plain, f, answers)
			page := answerReadsAfterClaim(plain, f, "held", c.page)
			if c.old {
				page.set(pageWithWeek, true)
				f.set("held", func(p *claudeClaimProfile) { p.week = 99 })
				d.measure()
				page.set(pageServes, false)
				d.server.claudeReset(t.Context(), t.Context(), ClaudeResetRequest{Account: "held"}) // which reads its resets
			}
			rolls, _ := claimRows(t, d.server)["held"].window("7d")
			d.pinSession("conversation", "held")
			f.set("held", func(p *claudeClaimProfile) { p.week, p.stuck = 100, c.stuck })
			got := make(chan claudeAnswer, 1)
			go func() { got <- d.ask("conversation", opusModel, nil) }()
			waitClaiming(t, f)
			d.server.markAccountExhausted(accounts.ProviderClaude, "held", "") // by another turn's refusal
			for name, value := range c.answer {
				answers[name] = value
			}
			close(f.hold)
			answer := <-got
			settle(t, d.server)
			if claims, served := f.counts(); claims != 1 || strings.Join(served, ", ") != c.served || answer.status != http.StatusOK {
				t.Fatalf("%d claims, served %v, want one and %s: %+v", claims, served, c.served, answer)
			}
			if row := claimRows(t, d.server)["held"]; !c.stuck {
				week, ok := row.window("7d")
				if !ok || week.UsedPercent != c.used || c.used == 0 && (!row.wholeFromTheClaim("7d") || week.ResetAt.Sub(rolls.ResetAt).Abs() > time.Minute) {
					t.Errorf("the row says %+v of a week that rolls at %s, want %v%% used", row.Windows, rolls.ResetAt, c.used)
				}
			}
		})
	}
}

// codexReadAfter refuses the usage page of account once a credit was asked for.
type codexReadAfter struct {
	f       *codexClaimFake
	account string
}

func (r codexReadAfter) RoundTrip(req *http.Request) (*http.Response, error) {
	if consumes, _ := r.f.counts(); req.URL.Path != "/backend-api/wham/usage" || r.f.byAuth[req.Header.Get("Authorization")] != r.account || consumes == 0 {
		return r.f.chatgpt(req)
	}
	return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Header: http.Header{"Content-Type": {"application/json"}, "Retry-After": {"1"}},
		Body: io.NopCloser(strings.NewReader(`{"error":"slow down"}`)), Request: req}, nil
}

// The same for Codex, where the refusal of a turn may hold its account off until the week rolls.
func TestACodexTurnGoesOnAfterARedeemThoughNobodyCanReadTheWeek(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 90, credits: heldCodexCredits("credit-soon", "credit-late")}, spareCodex: {used: 30}})
	f.server.AccountRef.client = &http.Client{Transport: codexReadAfter{f: f, account: heldCodex}}
	f.consumeHold = make(chan struct{})
	f.pinSession("conversation", heldCodex)
	f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
	answered := make(chan string, 1)
	go func() {
		_, body := codexEgressPost(t, f.proxy.URL, "conversation")
		answered <- body
	}()
	<-f.consuming
	f.server.markAccountExhausted(accounts.ProviderCodex, heldCodex, "")
	gate := f.server.admissionGate()
	gate.mu.Lock()
	for key, bucket := range gate.buckets {
		if key.account == heldCodex {
			bucket.pausedTil = time.Now().Add(time.Hour)
		}
	}
	gate.mu.Unlock()
	close(f.consumeHold)
	body := <-answered
	settle(t, f.server)
	if consumes, served := f.counts(); consumes != 1 || !reflect.DeepEqual(served, []string{heldCodex + " 429", heldCodex + " 200"}) || !strings.Contains(body, "served-from-"+heldCodex) {
		t.Errorf("%d credits redeemed, served %v, want one and the turn on held: %.200s", consumes, served, body)
	}
	if row := claimRows(t, f.server)[heldCodex]; !row.ResetsFromClaim || len(row.Resets) != 1 || *row.ComplimentaryReset.Remaining != 1 {
		t.Errorf("after the redeem the row says %+v and lists %+v, want credit-late alone", row.ComplimentaryReset, row.Resets)
	}
}

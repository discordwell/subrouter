package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// PATCHES §170.4 and §170.5: what a claim does after one whose answer got lost. No
// test sends a request to a real provider.

// twoResets is an account with used percent of its week spent, and two week resets
// that both end in ends.
func twoResets(used float64, ends time.Duration) *claudeClaimProfile {
	held := expiringWeek(used, ends)
	held.grants = []bool{false, false}
	return held
}

// byHand is `sr claude reset held` at the daemon, by somebody who saw its row as
// seen, if that is given.
func (d *claudeClaimDaemon) byHand(seen ...*SeenReset) ClaudeResetResponse {
	d.t.Helper()
	claim := false
	request := ClaudeResetRequest{Account: "held", ConfirmAccount: "held", DryRun: &claim}
	if len(seen) > 0 {
		request.Seen = seen[0]
	}
	response, _ := d.server.claudeReset(d.t.Context(), d.t.Context(), request)
	return response
}

// saw is a row with used percent of the week spent and left resets.
func saw(used float64, left int) *SeenReset {
	return &SeenReset{Windows: []accounts.UsageWindow{{Name: "7d", UsedPercent: used, LimitWindowSeconds: 604800}}, Left: &left}
}

// hourOn runs a pass a minute from from to the end of the hour.
func (d *claudeClaimDaemon) hourOn(from time.Duration) {
	for in := from; in < 59*time.Minute; in += time.Minute {
		d.passAt(in)
	}
}

// The bug of §170.4: a 5xx to a claim ended the last hour's tries, though every
// reading after it still listed the reset. The same request goes out again ten
// minutes later, from the next worker too, until Anthropic accepts. The other reset
// that ends in the hour stays, since the week has nothing to give back then.
func TestAClaimThatAReadingShowsUnusedIsSentAgain(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
			f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
			d.passAt(0)
			if restart {
				d = f.daemon(t, d.server.AutoResetStateDir)
			}
			for in := time.Minute; in < 25*time.Minute; in += time.Minute {
				d.passAt(in)
			}
			f.wantClaims("while Anthropic fails", 3)
			f.answer = nil
			d.hourOn(25 * time.Minute)
			f.wantClaims("by the end of the hour", 4)
			f.wantUses("by the end of the hour", "held", 1)
		})
	}
}

// The usage page shows the old figures on and on, while the answers to turns say that
// the week came back. That settles the claim, and the reset that it used is still on
// the page, with something to give back again. Whether the claim was answered or not,
// no request but its own goes out for that reset.
func TestAPageThatStillListsAUsedResetGetsNoOtherRequest(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost %v", lost), func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
			f.lost, f.behind = lost, true
			d.passAt(0)
			f.lost, f.behind = false, false
			key := autoResetKey(accounts.Account{ID: "held", Provider: accounts.ProviderClaude})
			back := later(5 * time.Minute)()
			d.server.autoResetLatchNow(key, map[autoResetMeter]autoResetReading{autoResetWeek: {left: 1, at: back}})
			if why := d.server.autoResetUnsettledClaim(key, nil); why != "" {
				t.Fatalf("calibration: the claim is not settled: %s", why)
			}
			d.hourOn(6 * time.Minute)
			f.wantUses("by the end of the hour", "held", 1)
		})
	}
}

// The reset was used, and nobody heard of it. One reading right after the claim
// tells, so the claim counts as landed. When that reading fails too, the next try
// finds it. Neither uses the account's other reset, which ends in the same hour.
func TestAClaimThatAReadingShowsUsedIsNotSentAgain(t *testing.T) {
	for _, unread := range []bool{false, true} {
		t.Run(fmt.Sprintf("the reading after it fails %v", unread), func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
			failing := false
			f.failReads(d, "held", &failing)
			f.lost = true
			f.answer = nil
			next := d.server.AccountRef.client.Transport
			d.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				failing = failing || unread && req.Method == http.MethodPost
				return next.RoundTrip(req)
			})}
			d.passAt(0)
			want := AutoResetClaimed
			if unread {
				want = AutoResetMayHaveLanded
			}
			if decision := d.decision("held"); decision.Verdict != want {
				t.Fatalf("after the lost answer the row says %+v, want %s", decision, want)
			}
			failing, unread, f.lost = false, false, false
			d.passAt(11 * time.Minute)
			if decision := d.decision("held"); want == AutoResetMayHaveLanded && (decision.Verdict != AutoResetClaimed || !strings.Contains(decision.Reason, "its usage page shows that the reset is used")) {
				t.Fatalf("after a reading the row says %+v, want the claim found", decision)
			}
			d.hourOn(12 * time.Minute)
			f.wantClaims("by the end of the hour", 1)
			f.wantUses("by the end of the hour", "held", 1)
		})
	}
}

// Nobody knows, and no reading can be had: nothing is sent, in the last minutes too,
// where a claim goes by the last answered reading otherwise (§169). That reading is
// from before the claim, or from right after it.
func TestWithNoReadingAfterALostAnswerNothingIsSent(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
	refusing := false
	f.refuseReads(d, &refusing)
	f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
	d.passAt(0)
	// The clock of the passes runs ahead, and what was read before the claim and
	// right after it has to grow as old.
	if d.server.AccountRef.claudeResetStatuses["held"].status == nil {
		t.Fatal("calibration: no reading right after the claim")
	}
	d.server.AccountRef.ageResets("held", time.Hour)
	refusing, f.answer = true, nil
	d.hourOn(time.Minute)
	f.wantClaims("with every reading refused", 1)
	if decision := d.decision("held"); decision.Verdict != AutoResetMayHaveLanded || !strings.Contains(decision.Reason, "nothing was sent") {
		t.Fatalf("the last decision is %+v, want nothing sent for a claim that may have landed", decision)
	}
}

// What proves that a claim used nothing.
func TestWhatAReadingSaysOfAClaim(t *testing.T) {
	sent := time.Now()
	claim := autoResetLatch{StartedAt: sent, SentAt: sent, Sent: true, Reset: "r", Left: 1, ExpiresAt: sent.Add(time.Hour).UTC().Format(time.RFC3339)}
	older, two := claim, claim
	older.Left, older.SentAt, two.Left = 0, time.Time{}, 2
	at := func(after time.Duration, listing resetListing) resetListing {
		listing.asked = sent.Add(after)
		return listing
	}
	listed := func(left int) resetListing { return resetListing{known: true, left: left, total: 2} }
	for _, c := range []struct {
		name  string
		claim autoResetLatch
		says  resetListing
		want  claimFate
	}{
		{"listed as before, ten minutes later", claim, at(10*time.Minute, listed(1)), claimUnused},
		{"listed as before, nine minutes later", claim, at(9*time.Minute, listed(1)), claimFateUnknown},
		{"listed no more, at once", claim, at(0, listed(0)), claimUsed},
		{"listed as before, on a reading from before the claim", claim, at(-time.Second, listed(0)), claimFateUnknown},
		{"one of two uses is left", two, at(time.Minute, listed(1)), claimUsed},
		{"both are", two, at(10*time.Minute, listed(2)), claimUnused},
		{"more are listed than before", claim, at(10*time.Minute, listed(2)), claimFateUnknown},
		{"no resets in the answer, and the week is back", claim, at(time.Minute, resetListing{back: true}), claimUsed},
		{"no resets in the answer, and the week is not", claim, at(20*time.Minute, resetListing{}), claimFateUnknown},
		{"the reset has ended since", claim, at(time.Hour, listed(0)), claimFateUnknown},
		{"a record that does not say how many were left, and none was used", older, at(10*time.Minute, listed(2)), claimUnused},
		{"the same, and one was", older, at(10*time.Minute, listed(1)), claimFateUnknown},
	} {
		if got := c.claim.fate(c.says); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// Which answers of the usage page say anything about an account's resets.
func TestAPageThatHidesTheResetsSaysNothingOfAClaim(t *testing.T) {
	claim := autoResetLatch{Reset: "r", Left: 1}
	for block, known := range map[string]bool{
		`{"eligible":true,"grants":[]}`:                                                       true,
		`{"eligible":false,"ineligible_reason":"no_grant"}`:                                   true,
		`{"eligible":false,"ineligible_reason":"tier","grants":[{"id":"r","resets_left":1}]}`: true,
		`{"eligible":false,"ineligible_reason":"cli_version"}`:                                false,
		`{"eligible":false,"ineligible_reason":"unavailable"}`:                                false,
		`null`: false,
	} {
		status, err := agentclaude.ParseResetStatus(json.RawMessage(block))
		if err != nil {
			t.Fatal(err)
		}
		if listing := claim.claudeListing(newAutoResets(), claudeResetState{status: status, at: time.Now()}); listing.known != known {
			t.Errorf("%s: known %v, want %v", block, listing.known, known)
		}
	}
}

// An account that signs in as somebody else holds other resets under the same
// names, so what its page shows says nothing about the claim before.
func TestALostAnswerCountsForItsOwnLoginOnly(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)), claimStatus: http.StatusBadGateway}
	server, _ := resetDaemon(t, fake)
	_, first := postClaudeReset(t, server.Handler(), oneCallClaim)
	key := autoResetKey(accounts.Account{ID: "held", Provider: accounts.ProviderClaude})
	record := server.autoResetLatchNow(key, nil)
	record.Organization = "another-organization"
	server.claimEnds(key, record, claimAnswer{})
	fake.claimStatus, fake.claimBody = http.StatusOK, `{"result":"reset","resets_left":0}`
	_, second := postClaudeReset(t, server.Handler(), oneCallClaim)
	if second.Result != "reset" || second.FoundUsed || second.Lost != nil || second.RequestID == first.RequestID {
		t.Fatalf("a claim by another login: %+v, want a claim of its own", second)
	}
}

// The bug of §170.5: a claim by hand whose answer got lost, and the same command
// again, which used the account's next reset on a week that was given back. Now the
// first command says that the reset is used, when one reading can be had after it.
// Otherwise the second one says so and sends nothing, after a restart too, and only
// the third one, asked for by itself, uses the next reset.
func TestALostAnswerByHandIsToldAndNeverUsesTheNextReset(t *testing.T) {
	for _, c := range []struct {
		name            string
		unread, restart bool
	}{{"a reading tells at once", false, false}, {"no reading until the next command", true, false}, {"nor before a restart", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(100, 90*time.Hour)})
			unread := c.unread
			f.refuseReads(d, &unread)
			f.lost = true
			first := d.byHand()
			if first.FoundUsed == c.unread || first.Unconfirmed != c.unread || first.Lost == nil || first.Lost.Before {
				t.Fatalf("the first command: %+v", first)
			}
			f.lost = false
			if c.unread {
				if again := d.byHand(); again.Claimed || !again.Unconfirmed || again.Lost == nil || !again.Lost.Before {
					t.Fatalf("with no reading the second command sent something, or says that it knows: %+v", again)
				}
				unread = false
				if c.restart {
					d = f.daemon(t, d.server.AutoResetStateDir)
				}
				if told := d.byHand(); told.Claimed || told.Result != "reset" || !told.FoundUsed || !told.Lost.Before || told.Lost.Kind != "week" || told.ResetsLeftAfter == nil || *told.ResetsLeftAfter != 1 {
					t.Fatalf("the next command: %+v, want it to find the first one's reset used", told)
				}
			}
			f.wantClaims("before he asks for the next one", 1)
			if next := d.byHand(); !next.Claimed || next.Result != "reset" || next.Lost != nil || f.profiles["held"].used != 2 {
				t.Fatalf("the command for the next reset: %+v, %d used", next, f.profiles["held"].used)
			}
		})
	}
}

// By hand, before a reading can prove that nothing was used, the same request goes
// out again, as Claude Code sends it. While the page still shows the old figures it
// uses nothing more. A reset with two uses left waits, since the same request might
// be taken for another one.
func TestTheSameRequestGoesOutAgainByHand(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(100, 90*time.Hour)})
	f.lost, f.behind = true, true
	if first := d.byHand(); !first.Unconfirmed {
		t.Fatalf("calibration: %+v", first)
	}
	f.lost = false
	if second := d.byHand(); second.Result != "reset" {
		t.Fatalf("the same request again: %+v", second)
	}
	f.wantUses("after the second command", "held", 1)

	f, d = expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(100, 90*time.Hour)})
	f.set("held", func(p *claudeClaimProfile) {
		p.block = func(block map[string]any) {
			grant := block["grants"].([]any)[0].(map[string]any)
			grant["resets_left"], grant["resets_total"] = 2, 2
		}
	})
	d.measure()
	f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
	d.byHand()
	if second := d.byHand(); second.Claimed || !strings.Contains(second.Refusal, "still lists it") {
		t.Fatalf("a reset with two uses, at once: %+v", second)
	}
	setAutoResetClock(d.server, later(11*time.Minute))
	if third := d.byHand(); !third.Claimed {
		t.Fatalf("eleven minutes later: %+v, want the same request again", third)
	}
}

// A command that is given up while its claim is on the wire hears nothing, so the
// next one is told, and uses nothing.
func TestAClaimThatNobodyHeardOfIsTold(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(100, 90*time.Hour)})
	f.hold = make(chan struct{})
	caller, leave := context.WithCancel(t.Context())
	claim, done := false, make(chan struct{})
	go func() {
		defer close(done)
		d.server.claudeReset(t.Context(), caller, ClaudeResetRequest{Account: "held", ConfirmAccount: "held", DryRun: &claim})
	}()
	waitClaiming(t, f)
	leave()
	close(f.hold)
	<-done
	f.hold = nil
	if next := d.byHand(); next.Claimed || !next.FoundUsed || next.Lost == nil || !next.Lost.Before {
		t.Fatalf("the next command: %+v, want what became of the first", next)
	}
	f.wantUses("after both", "held", 1)
}

// `sr reset`, which names no account, once said "redeemed" each time and redeemed
// nothing, for as long as an earlier redeem was not told to whoever had asked.
func TestThePickAfterARedeemThatNobodyHeardOfRedeemsAnother(t *testing.T) {
	for name, pick := range map[string]func(Server, context.Context, bool, int64) ([]RateLimitResetResult, error){
		"the best": Server.rateLimitResetBest,
		"all":      Server.rateLimitResetAllAccounts,
	} {
		f := expiringCodex(t, &codexClaimAccount{used: 100, credits: heldCodexCredits("credit-0", "credit-1")})
		hold, done := make(chan struct{}), make(chan struct{})
		f.consumeHold = hold
		caller, leave := context.WithCancel(t.Context())
		go func() {
			defer close(done)
			f.server.rateLimitResetOne(caller, heldCodex, redeemAsk{anytime: true, patient: true, byHand: true})
		}()
		<-f.consuming
		leave()
		close(hold)
		<-done
		f.mu.Lock()
		f.consumeHold = nil
		f.mu.Unlock()
		f.measure() // the week reads back, and two days later it is spent again
		setAutoResetClock(f.server, later(48*time.Hour))
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
		f.measure()
		if said, err := pick(f.server, t.Context(), false, 0); err != nil || len(said) != 1 || !said[0].Reset {
			t.Errorf("%s: %+v, %v, want a redeem", name, said, err)
		}
		f.wantConsumes(name+", two days after the redeem that nobody heard of", 2)
	}
}

// A daemon dies while a claim by hand is on the wire. Its record is on disk by then,
// so the next daemon asks what became of it.
func TestAClaimOnTheWireOutlivesItsDaemon(t *testing.T) {
	f, dying := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(100, 90*time.Hour)})
	hold := make(chan struct{})
	f.hold = hold
	done := make(chan struct{})
	go func() { defer close(done); dying.byHand() }()
	waitClaiming(t, f)
	disk := t.TempDir()
	if err := os.CopyFS(disk, os.DirFS(dying.server.AutoResetStateDir)); err != nil {
		t.Fatal(err)
	}
	close(hold)
	<-done
	f.hold = nil
	if next := f.daemon(t, disk).byHand(); next.Claimed || !next.FoundUsed || next.Lost == nil || !next.Lost.Before {
		t.Fatalf("the next daemon: %+v, want what became of the claim", next)
	}
	f.wantUses("after both", "held", 1)
}

// The bug of §170.6: a claim by hand that waited for the daemon's own claim then
// used the next reset, on a week that had just been given back. A claim by hand means
// the week and the resets that somebody saw. When its turn comes and they are others,
// it says so and uses nothing. Asked again, by then with the new row, it goes ahead.
func TestAClaimByHandMeansWhatSomebodySaw(t *testing.T) {
	refused := func(t *testing.T, f *claudeClaimFake, response ClaudeResetResponse, used int, why ...string) {
		t.Helper()
		if response.Claimed || f.profiles["held"].used != used {
			t.Fatalf("%d resets used, want %d, and nothing sent by hand: %+v", f.profiles["held"].used, used, response)
		}
		for _, words := range append(why, "No reset was used. Ask again to use the next one") {
			if !strings.Contains(response.Refusal, words) {
				t.Fatalf("it says %q, want %q", response.Refusal, words)
			}
		}
	}
	for _, when := range besideTheDaemons {
		t.Run(when, func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(100, 59*time.Minute)})
			setAutoResetClock(d.server, later(0))
			var response ClaudeResetResponse
			byHand := func() { response = d.byHand(saw(100, 2)) }
			switch when {
			case whileItIsOut:
				hold := make(chan struct{})
				f.hold = hold
				d.server.autoResetPass(context.Background())
				waitClaiming(t, f)
				meanwhile(t, byHand, func() { close(hold) })
				settle(t, d.server)
				f.hold = nil
			case beforeItsEndIsOnRecord:
				onRecord := daemonClaims(d.server, accounts.Account{ID: "held", Provider: accounts.ProviderClaude}, "seven_day", "week_reset_0")
				byHand()
				onRecord()
			case afterIt:
				d.passAt(0)
				byHand()
			}
			refused(t, f, response, 1, "the week read 100% used and reads 0% now", "it held 2 of its resets and holds 1 now", "by the daemon itself")
			if again := d.byHand(saw(0, 1)); again.Result != "reset" || f.profiles["held"].used != 2 {
				t.Fatalf("asked again: %+v, %d used", again, f.profiles["held"].used)
			}
		})
	}
	t.Run("the week rolled while he thought about it", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(60, 90*time.Hour)})
		f.set("held", func(p *claudeClaimProfile) { p.week = 0 })
		d.measure()
		refused(t, f, d.byHand(saw(60, 2)), 0, "the week read 60% used and reads 0% now")
	})
	t.Run("somebody used one in Claude itself", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(3, 90*time.Hour)})
		f.set("held", func(p *claudeClaimProfile) { p.week, p.grants, p.used = 0, p.grants[1:], 1 })
		d.measure()
		refused(t, f, d.byHand(saw(3, 2)), 1, "it held 2 of its resets and holds 1 now")
	})
	t.Run("the daemon's last page is older than what he saw", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(60, 90*time.Hour)})
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		if response := d.byHand(saw(100, 2)); response.Result != "reset" {
			t.Fatalf("%+v, want the claim made", response)
		}
	})
	for _, when := range besideTheDaemons {
		t.Run("Codex, "+when, func(t *testing.T) {
			f := expiringCodex(t, &codexClaimAccount{used: 100, credits: heldCodexCredits("credit-0", "credit-1")})
			row := func(used float64, left int) *SeenReset {
				return &SeenReset{Windows: []accounts.UsageWindow{{Name: "primary", UsedPercent: used, LimitWindowSeconds: 604800}}, Left: &left}
			}
			f.pinSession("conversation", heldCodex)
			var result RateLimitResetResult
			byHand := func() { result = f.byHand(row(100, 2)) }
			switch when {
			case whileItIsOut:
				hold, posted := make(chan struct{}), make(chan struct{})
				f.consumeHold = hold
				go func() { defer close(posted); f.post("conversation") }()
				<-f.consuming
				meanwhile(t, byHand, func() {
					f.mu.Lock()
					f.consumeHold = nil
					f.mu.Unlock()
					close(hold)
				})
				<-posted
			case beforeItsEndIsOnRecord:
				account, _, err := f.server.AccountRef.ResolvedAccount(t.Context(), heldCodex)
				if err != nil {
					t.Fatal(err)
				}
				onRecord := daemonClaims(f.server, account, codexRateLimitsResetType, "credit-0")
				byHand()
				onRecord()
			case afterIt:
				f.post("conversation")
				byHand()
			}
			if result.Reset || !strings.Contains(result.Error, "the week read 100% used and reads 0% now") || !strings.Contains(result.Error, "by the daemon itself") {
				t.Fatalf("by hand: %+v, want nothing redeemed", result)
			}
			f.wantConsumes("the daemon's own", 1)
			if again := f.byHand(row(0, 1)); !again.Reset {
				t.Fatalf("asked again: %+v", again)
			}
		})
	}
}

// besideTheDaemons are the moments at which somebody can ask by hand beside a claim of
// the daemon's own that he does not know of. He is told the same at each. Before its end
// was on record he was told that its answer had got lost (2026-12-29).
var besideTheDaemons = []string{whileItIsOut, beforeItsEndIsOnRecord, afterIt}

const (
	whileItIsOut           = "while the daemon claims"
	beforeItsEndIsOnRecord = "before the end of the daemon's claim is on record"
	afterIt                = "after the daemon's claim"
)

// meanwhile has byHand wait for the claim that runs, and then lets that go on.
func meanwhile(t *testing.T, byHand, goOn func()) {
	t.Helper()
	answered := make(chan struct{})
	go func() { defer close(answered); byHand() }()
	waitFor(t, "him to wait for the daemon's claim", func() bool {
		stacks := make([]byte, 4<<20)
		return bytes.Contains(stacks[:runtime.Stack(stacks, true)], []byte("lockResetClaim"))
	})
	goOn()
	<-answered
}

// daemonClaims is the daemon's own claim (runAutoResetClaim) up to where its end goes on
// record, which onRecord does.
func daemonClaims(s Server, account accounts.Account, kind, reset string) (onRecord func()) {
	memory, key := s.AccountRef.sharedAutoResets(), autoResetKey(account)
	f := autoResetFacts{moment: autoResetAtTheWall, now: memory.clock()}
	claim := &autoResetClaim{deadline: time.Now().Add(time.Minute), done: make(chan struct{}),
		latch: autoResetLatch{Provider: account.Provider, Account: account.ID, Kind: kind, Reset: reset, Meters: []autoResetMeter{autoResetWeek}, StartedAt: f.now}}
	memory.mu.Lock()
	memory.running[key], memory.latches[key] = claim, claim.latch
	memory.mu.Unlock()
	run := s.autoResetClaimCodex
	if account.Provider == accounts.ProviderClaude {
		run = func(account accounts.Account, claim *autoResetClaim, f autoResetFacts) (autoResetClaimResult, []accounts.UsageWindow, resetReadAfter) {
			return s.autoResetClaimClaude(account, claim, reset, f)
		}
	}
	result, _, _ := run(account, claim, f)
	return func() {
		s.finishAutoResetClaim(key, claim, AutoResetDecision{Provider: account.Provider, Account: account.ID}, result)
	}
}

// The daemon's own claim lost its answer, and somebody asks by hand; and the other
// way round. Each asks what became of the other's claim.
func TestAClaimByHandAndAnAutomaticOneKnowOfEachOther(t *testing.T) {
	t.Run("by hand after the daemon", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
		refusing := false
		f.refuseReads(d, &refusing)
		f.lost = true
		next := d.server.AccountRef.client.Transport
		d.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			refusing = refusing || req.Method == http.MethodPost
			return next.RoundTrip(req)
		})}
		d.passAt(0)
		refusing, f.lost = false, false
		if told := d.byHand(); told.Claimed || !told.FoundUsed || !told.Lost.Automatic {
			t.Fatalf("by hand: %+v, want the daemon's claim found", told)
		}
		d.hourOn(time.Minute)
		f.wantUses("by the end of the hour", "held", 1)
	})
	t.Run("the daemon after one by hand", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
		f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
		d.byHand()
		f.answer = nil
		d.passAt(time.Minute)
		f.wantClaims("a minute after the claim by hand", 1)
		d.hourOn(2 * time.Minute)
		f.wantUses("by the end of the hour", "held", 1)
		if told := d.byHand(); told.Claimed || !told.FoundUsed || !told.Lost.Automatic {
			t.Fatalf("by hand again: %+v, want to hear that the daemon sent his claim", told)
		}
		f.wantUses("after that", "held", 1)
	})
	t.Run("a claim by hand that was refused holds back none", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
		f.answer = func() (int, string) { return http.StatusOK, `{"result":"not_limited"}` }
		d.byHand()
		f.answer = nil
		d.passAt(time.Minute)
		f.wantClaims("a minute after it", 2)
	})
}

// A login that moved to another box after a claim whose answer got lost: that box
// has no record of it, and goes by its own reading. The page shows one reset fewer
// and a week given back, so nothing is claimed.
func TestAnotherBoxGoesByItsOwnReading(t *testing.T) {
	f, first := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
	f.lost = true
	first.passAt(0)
	f.lost = false
	second := f.daemon(t, t.TempDir())
	second.hourOn(time.Minute)
	f.wantUses("by the end of the hour", "held", 1)
}

// A build before §170.4 wrote the record, and left it unknown whether the reset was
// used. The page says that none of its uses are gone, so it is claimed.
func TestARecordFromAnOlderBuildIsAskedAfterToo(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
	f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
	d.passAt(0)
	f.answer = nil
	for _, name := range latchFiles(t, d.server.AutoResetStateDir) {
		path := filepath.Join(d.server.AutoResetStateDir, "auto-reset", name)
		raw, _ := os.ReadFile(path)
		var record map[string]any
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"request", "sent_at", "organization", "left"} {
			if _, ok := record[field]; !ok {
				t.Fatalf("the record has no %s: %s", field, raw)
			}
			delete(record, field)
		}
		raw, _ = json.Marshal(record)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	next := f.daemon(t, d.server.AutoResetStateDir)
	next.passAt(9 * time.Minute)
	f.wantClaims("inside ten minutes", 1)
	next.passAt(11 * time.Minute)
	if f.wantClaims("after them", 2); f.profiles["held"].used != 1 {
		t.Fatalf("%d resets used, want 1", f.profiles["held"].used)
	}
}

// Codex the same: by the list of credits, with the same redeem_request_id.
func TestACodexRedeemWhoseAnswerGotLost(t *testing.T) {
	credits := func(ends time.Duration) *codexClaimAccount {
		return &codexClaimAccount{used: 60, resetAfter: 5 * 24 * 3600, credits: []accounts.RateLimitResetCredit{
			autoResetTestCredit("credit-0", ends), autoResetTestCredit("credit-1", ends+time.Minute)}}
	}
	check := func(t *testing.T, f *codexClaimFake, consumes int) {
		t.Helper()
		f.wantConsumes("in all", consumes)
		held := f.accounts[heldCodex].credits
		if ids := slices.Compact(slices.Clone(f.redeemIDs)); len(ids) != 1 || held[0].Status != "redeemed" || held[1].Status != "available" {
			t.Fatalf("the credits read %+v after the requests %v, want credit-0 alone used, by one request", held, f.redeemIDs)
		}
	}
	t.Run("in the last hour, and nothing was used", func(t *testing.T) {
		f := expiringCodex(t, credits(59*time.Minute))
		f.server.AutoResetStateDir = t.TempDir()
		f.consumeStatus = http.StatusBadGateway
		f.passAt(0)
		f.consumeStatus = 0
		f.server.AccountRef.sharedHeldResets().codex = map[string]*codexResetExpiry{} // as after a restart
		for in := time.Minute; in < 58*time.Minute; in += time.Minute {
			f.passAt(in)
		}
		check(t, f, 2)
	})
	t.Run("in the last hour, and it was used", func(t *testing.T) {
		f := expiringCodex(t, credits(59*time.Minute))
		f.lost = true
		f.passAt(0)
		if decision := f.decision(heldCodex); decision.Verdict != AutoResetClaimed || !strings.Contains(decision.Reason, "the account's credits show that credit-0 is used") {
			t.Fatalf("the row says %+v, want the redeem found", decision)
		}
		f.lost = false
		for in := time.Minute; in < 58*time.Minute; in += time.Minute {
			f.passAt(in)
		}
		check(t, f, 1)
	})
	t.Run("by hand", func(t *testing.T) {
		f := expiringCodex(t, credits(90*time.Hour))
		f.lost = true
		if first := f.byHand(nil); !first.Reset || !first.FoundUsed || first.Error != "" || first.Credit.ID != "credit-0" {
			t.Fatalf("the first command: %+v, want the redeem found", first)
		}
		check(t, f, 1)
	})
	t.Run("by hand, and nothing was used", func(t *testing.T) {
		f := expiringCodex(t, credits(90*time.Hour))
		f.consumeStatus = http.StatusBadGateway
		if first := f.byHand(nil); first.Reset || !first.Unconfirmed || first.Lost == nil {
			t.Fatalf("the first command: %+v, want it not to know", first)
		}
		f.consumeStatus = 0
		if second := f.byHand(nil); !second.Reset || second.Lost != nil {
			t.Fatalf("the second command: %+v, want the credit redeemed", second)
		}
		check(t, f, 2)
	})
}

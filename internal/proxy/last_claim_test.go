package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// PATCHES §170.4 and §170.5: what a claim does after one whose answer got lost. The stories in
// internal/edge play most of it (sent_twice_test.go, claude_fails_test.go, openai_refuses_test.go).
// Here are the moments that no story can hit.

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
	var saw *SeenReset
	if len(seen) > 0 {
		saw = seen[0]
	}
	return d.asksFor("held", saw)
}

func (d *claudeClaimDaemon) asksFor(account string, seen *SeenReset) ClaudeResetResponse {
	d.t.Helper()
	claim := false
	response, _ := d.server.claudeReset(d.t.Context(), d.t.Context(), ClaudeResetRequest{Account: account, ConfirmAccount: account, DryRun: &claim, Seen: seen})
	return response
}

// hourOn runs a pass a minute from from to the end of the hour.
func (d *claudeClaimDaemon) hourOn(from time.Duration) {
	for in := from; in < 59*time.Minute; in += time.Minute {
		d.passAt(in)
	}
}

// unheard makes a claim whose answer gets lost, and until all is done nobody can read the page.
func (f *claudeClaimFake) unheard(d *claudeClaimDaemon, all func()) {
	unread := false
	f.refuseReads(d, &unread)
	next := d.server.AccountRef.client.Transport
	d.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		unread = unread || f.lost && req.Method == http.MethodPost
		return next.RoundTrip(req)
	})}
	f.lost = true
	all()
	f.lost, unread = false, false
}

// Somebody uses a reset, and nobody hears the end of it. Whoever asks next is told what became of it,
// also after a restart, and uses nothing: only another request after that gets the account's next reset
// (2026-12-23). While no page can be read, nothing goes out and nobody claims to know.
func TestTheNextWhoAsksHearsWhatBecameOfAClaim(t *testing.T) {
	inBackground := func(d *claudeClaimDaemon, f *claudeClaimFake, caller context.Context) (ends func()) {
		claim, done, hold := false, make(chan struct{}), make(chan struct{})
		f.hold = hold
		go func() {
			defer close(done)
			d.server.claudeReset(t.Context(), caller, ClaudeResetRequest{Account: "held", ConfirmAccount: "held", DryRun: &claim})
		}()
		waitClaiming(t, f)
		return func() { close(hold); <-done; f.hold = nil }
	}
	lost := func(claims func(*claudeClaimDaemon)) func(*testing.T, *claudeClaimFake, *claudeClaimDaemon) *claudeClaimDaemon {
		return func(t *testing.T, f *claudeClaimFake, d *claudeClaimDaemon) *claudeClaimDaemon {
			f.unheard(d, func() {
				claims(d)
				if again := d.byHand(); again.Claimed || !again.Unconfirmed || again.Lost == nil || !again.Lost.Before {
					t.Errorf("with no page to read the answer is %+v, want that nobody knows", again)
				}
			})
			return d
		}
	}
	for who, first := range map[string]func(*testing.T, *claudeClaimFake, *claudeClaimDaemon) *claudeClaimDaemon{
		"by hand, and the answer got lost":    lost(func(d *claudeClaimDaemon) { d.byHand() }),
		"the daemon, and the answer got lost": lost(func(d *claudeClaimDaemon) { d.passAt(0) }),
		"by hand, and then Ctrl-C": func(t *testing.T, f *claudeClaimFake, d *claudeClaimDaemon) *claudeClaimDaemon {
			caller, leaves := context.WithCancel(t.Context())
			ends := inBackground(d, f, caller)
			leaves()
			ends()
			return d
		},
		"by hand, and the daemon died before the answer": func(t *testing.T, f *claudeClaimFake, d *claudeClaimDaemon) *claudeClaimDaemon {
			ends, disk := inBackground(d, f, t.Context()), t.TempDir()
			if err := os.CopyFS(disk, os.DirFS(d.server.AutoResetStateDir)); err != nil {
				t.Fatal(err)
			}
			ends()
			return f.daemon(t, disk)
		},
		// The record as the build of 2026-12-29 leaves it. The next version finds it under this name and reads these fields.
		"by hand, the answer got lost, and the daemon was updated": func(t *testing.T, f *claudeClaimFake, d *claudeClaimDaemon) *claudeClaimDaemon {
			f.unheard(d, func() { d.byHand() })
			disk := t.TempDir()
			if err := errors.Join(os.Mkdir(filepath.Join(disk, "auto-reset"), 0o700), os.WriteFile(filepath.Join(disk, "auto-reset", "d7e41b7294d350a2.json"), fmt.Appendf(nil,
				`{"provider":"claude","account":"held","kind":"week","reset":"week_reset_0","expires_at":%q,"meters":["week"],"started_at":%[2]q,"finished":true,"sent":true,
				"request":%[3]q,"sent_at":%[2]q,"organization":"org-held-0001","left":1,"by_hand":true,"untold":true,"back_used":20}`,
				rfc3339(f.profiles["held"].ends), rfc3339(time.Now()), f.requests[0]), 0o600)); err != nil {
				t.Fatal(err)
			}
			return f.daemon(t, disk)
		},
	} {
		t.Run(who, func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
			d = first(t, f, d)
			// The record is the account's, also for somebody who calls it by its address.
			if told := d.asksFor("held@example.com", nil); told.Claimed || !told.FoundUsed || !told.Lost.Before || told.Lost.Automatic != strings.HasPrefix(who, "the daemon") {
				t.Errorf("the next who asks is told %+v, want that the reset is used, and by whom", told)
			}
			f.wantClaims("before somebody asks for the next one", 1)
			if next := d.byHand(); !next.Claimed || next.Lost != nil || f.profiles["held"].used != 2 {
				t.Errorf("asked once more, and %d resets are used: %+v", f.profiles["held"].used, next)
			}
		})
	}
	t.Run("Codex, whose list of credits tells it", func(t *testing.T) {
		f, unread := expiringCodex(t, &codexClaimAccount{used: 100, credits: heldCodexCredits("credit-0", "credit-1")}), true
		f.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if consumes, _ := f.counts(); unread && consumes > 0 && strings.HasSuffix(req.URL.Path, "/rate-limit-reset-credits") {
				return nil, errors.New("nobody can read the list")
			}
			return f.chatgpt(req)
		})}
		f.lost = true
		f.byHand(nil)
		f.lost = false
		if again := f.byHand(nil); again.Reset || !again.Unconfirmed || again.Lost == nil || !again.Lost.Before {
			t.Errorf("with no list to read the answer is %+v, want that nobody knows", again)
		}
		unread = false
		if told := f.byHand(nil); !told.FoundUsed || !told.Lost.Before {
			t.Errorf("the next who asks is told %+v, want that the credit is used", told)
		}
		f.wantConsumes("before somebody asks for the next one", 1)
		if next := f.byHand(nil); !next.Reset || next.Lost != nil {
			t.Errorf("asked once more: %+v", next)
		}
	})
}

// A page without the reset of such a claim does not always say that it was used. It may have ended
// since, or Anthropic keeps quiet about resets for another reason: a reset that counted as used then
// would run out unused. On 2026-11-23 it named none for an hour after a claim, and the week was back.
func TestAResetThatNoPageListsIsNotAlwaysUsed(t *testing.T) {
	says := func(why string) func(*claudeClaimProfile) {
		return func(p *claudeClaimProfile) {
			p.block = func(block map[string]any) { clear(block); block["eligible"], block["ineligible_reason"] = false, why }
		}
	}
	for words, c := range map[string]struct {
		used  bool // by the claim
		page  func(*claudeClaimProfile)
		later time.Duration
	}{
		"it has ended since":                          {false, func(p *claudeClaimProfile) { p.grants = nil }, 2 * time.Hour},
		"Anthropic cannot read them now":              {false, says("unavailable"), 0},
		"it shows them to a newer Claude Code only":   {false, says("cli_version"), 0},
		"it says that the account has none":           {true, func(p *claudeClaimProfile) { says("no_grant")(p); p.week = 40 }, 0},
		"it lists none, and shows the old week still": {true, func(p *claudeClaimProfile) { p.week = 40 }, 0},
		"it names no resets, and the week is back":    {true, func(p *claudeClaimProfile) { p.silent = true }, 0},
	} {
		t.Run(words, func(t *testing.T) {
			f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": expiringWeek(40, 90*time.Minute)})
			if !c.used {
				f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
			}
			f.unheard(d, func() { d.byHand() })
			f.set("held", c.page)
			setAutoResetClock(d.server, later(c.later))
			if told := d.byHand(); told.FoundUsed != c.used || told.Claimed {
				t.Errorf("the answer is %+v, and the claim had used the reset: %v", told, c.used)
			}
		})
	}
}

// The daemon goes on after a claim whose reset is still there, and nobody is left without word of one.
func TestTheDaemonGoesOnAfterAClaimByHand(t *testing.T) {
	t.Run("one that Anthropic turned down holds back none of its own", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": expiringWeek(40, 59*time.Minute)})
		f.answer = func() (int, string) { return http.StatusOK, `{"result":"not_limited"}` }
		d.byHand()
		f.answer = nil
		d.passAt(time.Minute)
		f.wantClaims("a minute later", 2)
	})
	t.Run("one of which nobody knows is sent again under its name, and whoever had asked still hears it", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
		f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
		d.byHand()
		f.answer = nil
		d.hourOn(time.Minute)
		if told := d.byHand(); told.Claimed || !told.FoundUsed || !told.Lost.Automatic {
			t.Errorf("the next answer is %+v, want that the daemon sent the claim again", told)
		}
		f.wantUses("after that", "held", 1)
	})
	t.Run("the row says what became of its own", func(t *testing.T) {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
		f.unheard(d, func() { d.passAt(0) })
		if d.passAt(11 * time.Minute); d.decision("held").Verdict != AutoResetClaimed {
			t.Errorf("the page shows that the reset is used, and the row says %+v", d.decision("held"))
		}
	})
}

// Two resets that Anthropic gave out together end at the same moment, and are two all the same.
func TestTwoResetsThatEndTogetherAreBothUsed(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": {week: 95, grants: []bool{false, false}}})
	d := f.daemon(t, "")
	for n, chat := range []string{"first", "second"} {
		setAutoResetClock(d.server, later(time.Duration(n)*(autoResetClaimFloor+time.Minute)))
		d.measure()
		d.pinSession(chat, "held")
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		if answer := d.turn(chat, opusModel); answer.status != http.StatusOK {
			t.Errorf("the %s time the week is spent the turn gets %d %.200s", chat, answer.status, answer.body)
		}
	}
	f.wantClaims("for two weeks", 2)
}

// The usage page shows the old figures on and on, while the answers to turns say that the week came
// back. That settles the claim, and the reset that it used is still on the page, with something to
// give back again. No request but the claim's own goes out for it.
func TestAPageThatStillListsAUsedResetGetsNoOtherRequest(t *testing.T) {
	for _, lost := range []bool{false, true} {
		f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(40, 59*time.Minute)})
		f.lost, f.behind = lost, true
		d.passAt(0)
		f.lost, f.behind = false, false
		d.server.autoResetLatchNow(autoResetKey(accounts.Account{ID: "held", Provider: accounts.ProviderClaude}),
			map[autoResetMeter]autoResetReading{autoResetWeek: {left: 1, at: later(5 * time.Minute)()}})
		d.hourOn(6 * time.Minute)
		f.wantUses("by the end of the hour", "held", 1)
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
		t.Errorf("a claim by another login: %+v, want a claim of its own", second)
	}

	f := expiringCodex(t, &codexClaimAccount{used: 100, credits: heldCodexCredits("credit-0")})
	f.consumeStatus = http.StatusBadGateway
	f.byHand(nil)
	key = autoResetKey(accounts.Account{ID: heldCodex, Provider: accounts.ProviderCodex})
	record = f.server.autoResetLatchNow(key, nil)
	record.Organization, record.Reset = "another-workspace", "a-credit-of-that-one"
	f.server.claimEnds(key, record, claimAnswer{})
	f.consumeStatus = 0
	if redeemed := f.byHand(nil); !redeemed.Reset || redeemed.FoundUsed || redeemed.Lost != nil {
		t.Errorf("a redeem by another workspace's login: %+v, want one of its own", redeemed)
	}
}

// `sr reset`, which names no account, said "redeemed" each time and redeemed nothing, for as long as
// nobody had heard the end of an earlier redeem (2026-12-24).
func TestThePickAfterARedeemThatNobodyHeardOfRedeemsAnother(t *testing.T) {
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
	f.set(heldCodex, func(*codexClaimAccount) { f.consumeHold = nil })
	f.measure() // the week reads back, and two days later it is spent again
	setAutoResetClock(f.server, later(48*time.Hour))
	f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
	f.measure()
	said, err := f.server.rateLimitResetBest(t.Context(), false, 0)
	if consumes, _ := f.counts(); err != nil || len(said) != 1 || !said[0].Reset || consumes != 2 {
		t.Errorf("the answer is %+v, %v, and %d credits are redeemed, want a second one", said, err, consumes)
	}
}

// saw is the row that somebody read before asking for a reset by hand: so much of the week used, and
// so many resets left.
func saw(provider accounts.Provider, used float64, left int) *SeenReset {
	name := map[bool]string{false: "7d", true: "primary"}[provider == accounts.ProviderCodex]
	return &SeenReset{Windows: []accounts.UsageWindow{{Name: name, UsedPercent: used, LimitWindowSeconds: 604800}}, Left: &left}
}

// Somebody reads that the week is used up, thinks about it, and says yes. By then the week has rolled,
// and a reset would give back nothing.
func TestAClaimByHandIsForTheWeekThatWasSeen(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetShadow, map[string]*claudeClaimProfile{"held": twoResets(100, 90*time.Hour)})
	f.set("held", func(p *claudeClaimProfile) { p.week = 0 })
	d.measure()
	if answer := d.byHand(saw(accounts.ProviderClaude, 100, 2)); answer.Claimed || answer.Refusal == "" {
		t.Errorf("the answer is %+v, want that the week is another one now", answer)
	}
}

// A claim by hand means the week and the resets that somebody saw. One that came just when the
// daemon's own had ended and was not on record yet was told that its answer had got lost (2026-12-29).
// It is told that the account is another one now, and uses nothing. The same again uses the next one.
func TestSomebodyAsksWhileTheDaemonsClaimEnds(t *testing.T) {
	f, d := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"held": twoResets(100, 59*time.Minute)})
	onRecord := daemonClaims(d.server, accounts.Account{ID: "held", Provider: accounts.ProviderClaude}, "seven_day", "week_reset_0")
	first := d.byHand(saw(accounts.ProviderClaude, 100, 2))
	onRecord()
	if first.Claimed || first.Refusal == "" || first.Lost != nil || first.Unconfirmed {
		t.Errorf("Claude: the answer is %+v", first)
	}
	if again := d.byHand(saw(accounts.ProviderClaude, 0, 1)); again.Result != "reset" || f.profiles["held"].used != 2 {
		t.Errorf("Claude: asked again, and %d resets are used: %+v", f.profiles["held"].used, again)
	}

	c := expiringCodex(t, &codexClaimAccount{used: 100, credits: heldCodexCredits("credit-0", "credit-1")})
	account, _, _ := c.server.AccountRef.ResolvedAccount(t.Context(), heldCodex)
	onRecord = daemonClaims(c.server, account, codexRateLimitsResetType, "credit-0")
	said := c.byHand(saw(accounts.ProviderCodex, 100, 2))
	onRecord()
	if said.Reset || said.Error == "" || said.Lost != nil || said.Unconfirmed {
		t.Errorf("Codex: the answer is %+v", said)
	}
	if again := c.byHand(saw(accounts.ProviderCodex, 0, 1)); !again.Reset {
		t.Errorf("Codex: asked again: %+v", again)
	}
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

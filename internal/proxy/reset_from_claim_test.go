package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §102.1: from the moment the provider says a claim used a saved
// reset, the account's row and ranking say what the daemon knows from the
// claim itself, before any reading: the block with the reset counted as
// used, no hold from it, and no figure measured before the claim for a meter
// it gave back. Every provider here is a fake that answers the reads after a
// claim as the usage endpoint answered on the live pool; no test sends a
// request to a real provider.

// claimRow is one usage-status row as a reader decodes it.
type claimRow struct {
	ID                 string                           `json:"id"`
	Windows            []accounts.UsageWindow           `json:"windows"`
	ComplimentaryReset *accounts.ComplimentaryResetInfo `json:"complimentary_reset"`
	Resets             []accounts.HeldReset             `json:"resets"`
	ResetsFromClaim    bool                             `json:"resets_from_claim"`
	NotReadSinceClaim  []string                         `json:"not_read_since_claim"`
	Normalized         struct {
		HeldWeek *float64 `json:"seconds_to_held_week_reset_expiry"`
	} `json:"normalized"`
}

func (r claimRow) window(name string) (accounts.UsageWindow, bool) {
	for _, window := range r.Windows {
		if window.Name == name && window.ExtraUsage == nil {
			return window, true
		}
	}
	return accounts.UsageWindow{}, false
}

// wholeFromTheClaim reports a meter that the row shows as the claim left it: whole,
// marked, and named as not read since.
func (r claimRow) wholeFromTheClaim(name string) bool {
	window, ok := r.window(name)
	return ok && window.FromClaim && window.UsedPercent == 0 && slices.Contains(r.NotReadSinceClaim, name)
}

// claimRows is usage-status, a sweep included, as a peer or `sr status`
// reads it.
func claimRows(t *testing.T, server Server) map[string]claimRow {
	t.Helper()
	rec := httptest.NewRecorder()
	server.handleUsageStatus(rec, loopbackRequest(http.MethodGet, "/_subrouter/usage-status", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("usage-status = %d: %s", rec.Code, rec.Body.String())
	}
	var rows []claimRow
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	out := map[string]claimRow{}
	for _, row := range rows {
		out[row.ID] = row
	}
	return out
}

// wantBlockFromClaim checks a row that carries the block a week claim left:
// one reset fewer, the Fable reset alone, no week hold, marked as from the
// claim, and the resets list built from it with the same mark.
func wantBlockFromClaim(t *testing.T, what string, row claimRow) {
	t.Helper()
	reset := row.ComplimentaryReset
	if reset == nil || !reset.Known || reset.Remaining == nil || *reset.Remaining != 1 ||
		!maps.Equal(reset.RemainingByKind, map[string]int{"fable": 1}) || reset.WeekHeldUntil != "" || !row.ResetsFromClaim {
		t.Fatalf("%s: the row carries %+v (from the claim: %v); want one reset left, the Fable one, no week hold, marked as from the claim",
			what, reset, row.ResetsFromClaim)
	}
	if len(row.Resets) != 1 || row.Resets[0].Kind != accounts.ResetKind("fable") || row.Resets[0].Count != 1 {
		t.Fatalf("%s: the row lists %+v, want the Fable reset alone", what, row.Resets)
	}
}

// 1. Claude, a week reset claimed at the wall in real mode, the read after
// it refused: at once the row carries the block with the week reset used, and
// its resets list the Fable reset, both marked as from the claim.
func TestAClaimedWeekResetLeavesItsBlockOnTheRow(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	d := f.daemon(t, "")
	answerReadsAfterClaim(d, f, "held", readAfterRefused)
	if before := claimRows(t, d.server)["held"]; before.ComplimentaryReset == nil || *before.ComplimentaryReset.Remaining != 2 || before.ResetsFromClaim {
		t.Fatalf("calibration: before the claim held's row carries %+v", before.ComplimentaryReset)
	}
	d.pinSession("conversation", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	if answer := d.turn("conversation", opusModel); !strings.Contains(answer.body, "msg_held") {
		t.Fatalf("calibration: the turn got %+v, want it served on held after one claim", answer)
	}
	wantBlockFromClaim(t, "after the claim", claimRows(t, d.server)["held"])
	if spare := claimRows(t, d.server)["spare"]; spare.ResetsFromClaim || spare.NotReadSinceClaim != nil {
		t.Fatalf("spare made no claim, yet its row says %+v", spare)
	}
}

// 2. The same for a Codex redeem by hand: the count one lower, the credit
// redeemed gone from the list, marked as from the claim.
func TestACodexRedeemLeavesItsBlockOnTheRow(t *testing.T) {
	setAutoResetForTest(t, AutoResetShadow, true)
	credits := heldCodexCredits("credit-soon", "credit-late")
	late := credits[1].ExpiresAt
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{
		heldCodex:  {used: 100, credits: credits},
		spareCodex: {used: 30},
	})
	memory := f.server.AccountRef.sharedHeldResets()
	f.server.readCodexResetExpiries(context.Background(), memory, time.Now())
	memory.reads.Wait()
	f.server.AccountRef.client = &http.Client{Transport: codexReadAfter{f: f, account: heldCodex}}
	recorder := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(recorder, loopbackAdminRequest(http.MethodPost, "/_subrouter/rate-limit-reset?email="+heldCodex+"&anytime=true", nil))
	if consumes, _ := f.counts(); recorder.Code != http.StatusOK || consumes != 1 {
		t.Fatalf("calibration: the redeem by hand answered %d %s with %d consumes", recorder.Code, recorder.Body.String(), consumes)
	}
	row := claimRows(t, f.server)[heldCodex]
	if row.ComplimentaryReset == nil || row.ComplimentaryReset.Remaining == nil || *row.ComplimentaryReset.Remaining != 1 || !row.ResetsFromClaim {
		t.Fatalf("after the redeem held's row carries %+v (from the claim: %v), want one credit left, marked", row.ComplimentaryReset, row.ResetsFromClaim)
	}
	if len(row.Resets) != 1 || row.Resets[0].Count != 1 || row.Resets[0].ExpiresAt != late {
		t.Fatalf("after the redeem held lists %+v, want credit-late alone (expires %s)", row.Resets, late)
	}
}

// 3. A reading of the block replaces the block a claim left, also one that
// still lists the reset the claim used: the row is the reading's, unmarked.
func TestAReadingOfTheBlockReplacesTheBlockAClaimLeft(t *testing.T) {
	setAutoResetForTest(t, AutoResetShadow, true)
	f := newClaudeClaimFake(t, heldWeek())
	f.answer = func() (int, string) { // and the grant stays in the list
		return http.StatusOK, `{"result":"reset","resets_left":0,"cleared":["seven_day","seven_day_overage_included"]}`
	}
	d := f.daemon(t, "")
	reads := answerReadsAfterClaim(d, f, "held", readAfterRefused)
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	if code, response := postClaudeReset(t, d.server.Handler(), `{"account":"held","dry_run":false,"confirm_account":"held"}`); code != http.StatusOK || response.Result != "reset" {
		t.Fatalf("calibration: the claim answered %d %+v", code, response)
	}
	wantBlockFromClaim(t, "before a reading", claimRows(t, d.server)["held"])
	reads.set(readAfterServed)
	pastRetryDeadline()
	d.measure()
	row, want := claimRows(t, d.server)["held"], map[string]int{"week": 1, "fable": 1}
	if row.ResetsFromClaim || row.ComplimentaryReset == nil || !maps.Equal(row.ComplimentaryReset.RemainingByKind, want) {
		t.Fatalf("after a reading the row carries %+v (from the claim: %v), want the reading's %v unmarked",
			row.ComplimentaryReset, row.ResetsFromClaim, want)
	}
}

// 4. Nothing claims on a block that is not a reading: with the Fable reset
// left in the block a week claim left, a Fable wall decides no claim, says
// the saved resets were last known from the claim, and sends nothing. After
// a reading of the block the same wall decides as §94 rules: here it claims
// the Fable reset.
func TestNoClaimGoesByTheBlockAClaimLeft(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	d := f.daemon(t, "")
	reads := answerReadsAfterClaim(d, f, "held", readAfterRefused)
	d.pinSession("week", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	if answer := d.turn("week", opusModel); !strings.Contains(answer.body, "msg_held") {
		t.Fatalf("calibration: the week wall's turn got %+v", answer)
	}
	fableWall := func(session string) claudeAnswer {
		f.set("held", func(p *claudeClaimProfile) { p.fable = 100 })
		d.clearMarks("held")
		d.pinSession(session, "held")
		return d.turn(session, "claude-fable-5-2")
	}
	fableWall("fable-before")
	decision := d.decision("held")
	if claims, _ := f.counts(); claims != 1 || decision.Verdict != AutoResetNoClaim ||
		!strings.Contains(decision.Reason, "its saved resets were last known from the claim at ") ||
		!strings.Contains(decision.Reason, ", not from a reading") {
		t.Fatalf("a Fable wall on the block from the claim: %d claims, decision %+v; want none, saying the resets are known from the claim", claims, decision)
	}
	reads.set(readAfterServed)
	pastRetryDeadline()
	d.measure()
	setAutoResetClock(d.server, later(11*time.Minute))
	if answer := fableWall("fable-after"); !strings.Contains(answer.body, "msg_held") {
		t.Fatalf("after a reading the Fable wall's turn got %+v, want a claim and the turn served on held", answer)
	}
	if claims, _ := f.counts(); claims != 2 || d.decision("held").Verdict != AutoResetClaimed || d.decision("held").Kind != "fable" {
		t.Fatalf("after a reading: %d claims, decision %+v; want the Fable reset claimed", claims, d.decision("held"))
	}
}

// 5. The expiry of a week reset is forgotten with the reset: after it is used by
// hand, with the block unread, the account's score names no date. A claim that did
// not land keeps it.
func TestTheHoldEndsWithTheWeekResetItWasFor(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer string
		landed bool
	}{
		{"the claim landed", "", true},
		{"the claim did not land", `{"result":"not_limited"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			setAutoResetForTest(t, AutoResetShadow, true)
			f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{
				"a-plain":  {week: 80, fable: 20},
				"b-holder": {week: 80, fable: 20, grants: []bool{false, true}, usableEarly: true},
			})
			if c.answer != "" {
				f.answer = func() (int, string) { return http.StatusOK, c.answer }
			}
			d := f.daemon(t, "")
			answerReadsAfterClaim(d, f, "b-holder", readAfterRefused)
			holder := func() selectacct.Score {
				score, _ := d.server.SchedulerRef.Get().LookupScore(accounts.ProviderClaude, "b-holder")
				return score
			}
			if holder().ResetHeldUntil.IsZero() {
				t.Fatal("calibration: before the claim b-holder's score names no date")
			}
			// A sweep that read the account before the claim and publishes
			// after it, as one in flight at the claim does.
			readBefore, _ := d.server.AccountRef.UsageStatusSnapshot()
			postClaudeReset(t, d.server.Handler(), `{"account":"b-holder","dry_run":false,"confirm_account":"b-holder"}`)
			if held := holder().ResetHeldUntil; held.IsZero() == !c.landed {
				t.Fatalf("landed %v, and b-holder's reset expires at %v", c.landed, held)
			}
			if !c.landed {
				return
			}
			d.server.updateSchedulerFromUsageStatusesContext(context.Background(), readBefore)
			if !holder().ResetHeldUntil.IsZero() || holder().WeeklyRemaining != 1 {
				t.Fatalf("rows read before the claim, published after it, gave b-holder back its hold %v and left %v of its week",
					holder().ResetHeldUntil, holder().WeeklyRemaining)
			}
		})
	}
}

// replyHeaderDaemon is the daemon of d with every Messages answer carrying
// header, as Anthropic's replies carry their unified rate-limit figures.
type replyHeaderDaemon struct{ *claudeClaimDaemon }

func withReplyHeaders(t *testing.T, d *claudeClaimDaemon, f *claudeClaimFake, header http.Header) replyHeaderDaemon {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, values := range header {
			w.Header()[name] = values
		}
		f.turn(w, r)
	}))
	t.Cleanup(upstream.Close)
	server := d.server
	server.ClaudeUpstream = mustURL(t, upstream.URL)
	proxied := httptest.NewServer(server.Handler())
	t.Cleanup(proxied.Close)
	copy := *d
	copy.server, copy.proxy = server, proxied
	return replyHeaderDaemon{&copy}
}

// leftOut wraps the fake Anthropic: once it answered a claim, the held
// account's usage reads leave key out of their answer.
type leftOut struct {
	f       *claudeClaimFake
	account string
	key     string
}

func (r *leftOut) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := r.f.anthropic(req)
	r.f.mu.Lock()
	claimed := r.f.claims > 0
	r.f.mu.Unlock()
	name := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer tok-")
	if err != nil || !claimed || name != r.account || req.URL.Path != "/api/oauth/usage" {
		return response, err
	}
	var body map[string]any
	_ = json.NewDecoder(response.Body).Decode(&body)
	delete(body, r.key)
	raw, _ := json.Marshal(body)
	response.Body = io.NopCloser(bytes.NewReader(raw))
	return response, nil
}

// 9. §99's independent check, the second finding: a Fable reset claimed at
// a Fable wall, the usage answer after it leaving the Fable bucket out, and a
// Fable figure of 100% cached from before the claim, out of a reply's headers.
// No reading of the Fable meter was taken after the claim, so the turn is
// served in place.
func TestAFableFigureFromBeforeTheClaimIsNoReadingAfterIt(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{
		"held":  {week: 20, fable: 95, grants: []bool{true}},
		"spare": {week: 40, fable: 10},
	})
	d := f.daemon(t, "")
	d.server.AccountRef.client = &http.Client{Transport: &leftOut{f: f, account: "held", key: "seven_day_oauth_apps"}}
	d.pinSession("conversation", "held")
	replies := withReplyHeaders(t, d, f, http.Header{
		"Anthropic-Ratelimit-Unified-7d_oi-Status":      {"allowed"},
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization": {"1.0"},
		"Anthropic-Ratelimit-Unified-7d_oi-Reset":       {strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10)},
	})
	// A subagent's turn, so the Fable turn below is the session's first
	// main-thread turn: it records its main model and keeps the pin (PATCHES
	// §114).
	if answer := replies.ask("conversation", opusModel, subagentHeaders()); answer.status != http.StatusOK {
		t.Fatalf("calibration: the reply with the Fable figure got %+v", answer)
	}
	f.set("held", func(p *claudeClaimProfile) { p.fable = 100 })
	answer := d.turn("conversation", "claude-fable-5-2")
	if claims, served := f.counts(); claims != 1 || !reflect.DeepEqual(served, []string{"held 200", "held 429", "held 200"}) || !strings.Contains(answer.body, "msg_held") {
		t.Fatalf("%d claims, served %v, answer %+v; want one claim and the turn served on held", claims, served, answer)
	}
	// The next reading leaves the Fable meter out too, and its row does not go
	// back to the figure from before the claim.
	if row := claimRows(t, d.server)["held"]; !row.wholeFromTheClaim(agentclaude.FableWindowName) {
		t.Fatalf("after the claim held's row reads %+v, want the Fable meter as the claim left it", row.Windows)
	}
	// Never twice (§93.2): only a reading that shows the meter back settles a claim, and
	// what the claim itself says of the meter is none (PATCHES §171.2).
	d.server.autoResetReadings(t.Context())
	if d.server.autoResetUnsettledClaim(autoResetKey(accounts.Account{ID: "held", Provider: accounts.ProviderClaude}), nil) == "" {
		t.Fatal("the claim is settled, though nobody has read the Fable meter since")
	}
}

// A turn that waited for the claim went out again after it, so what its answer says of
// the meters is news, whenever its client asked (PATCHES §171.2).
func TestTheAnswerAfterTheClaimFillsTheMetersIn(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	d := f.daemon(t, "")
	answerReadsAfterClaim(d, f, "held", readAfterRefused)
	d.pinSession("conversation", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if claims, _ := f.counts(); claims > 0 {
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.05")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10))
		}
		f.turn(w, r)
	}))
	t.Cleanup(upstream.Close)
	d.server.ClaudeUpstream = mustURL(t, upstream.URL)
	waited := *d
	waited.proxy = httptest.NewServer(d.server.Handler())
	t.Cleanup(waited.proxy.Close)
	answer := waited.ask("conversation", opusModel, nil)
	if claims, served := f.counts(); claims != 1 || !reflect.DeepEqual(served, []string{"held 429", "held 200"}) {
		t.Fatalf("calibration: %d claims, served %v, answer %+v; want the turn to wait for one claim", claims, served, answer)
	}
	if week, ok := claimRows(t, d.server)["held"].window("7d"); !ok || week.FromClaim || week.UsedPercent != 5 {
		t.Fatalf("after the turn that waited held's row reads the week %+v (%v), want the 5%% that its answer named", week, ok)
	}
}

// 7, the provider's hold-off: the usage endpoint is holding the account off
// at the claim, so its reads serve the figures a throttled answer carried
// before the claim (the week at 99%) without asking, and the sweep serves
// its last good row (95%) over them. The row shows no week figure from before
// the claim, and names the week as not read since the claim.
func TestFiguresAThrottledAnswerCarriedBeforeTheClaimAreNotShown(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	d := f.daemon(t, "")
	reads := answerReadsAfterClaim(d, f, "held", readAfterServed)
	reads.mu.Lock()
	reads.answer, reads.before, reads.retryAfter = readAfterFigures, true, "60"
	reads.mu.Unlock()
	f.set("held", func(p *claudeClaimProfile) { p.week = 99 })
	d.measure()
	reads.set(readAfterServed)
	if response, _ := d.server.claudeReset(context.Background(), context.Background(), ClaudeResetRequest{Account: "held"}); response.Status == nil {
		t.Fatalf("calibration: the dry run read no saved resets: %+v", response)
	}
	if week, ok := claimRows(t, d.server)["held"].window("7d"); !ok || week.UsedPercent < 95 {
		t.Fatalf("calibration: during the hold-off held's row reads the week %+v (%v), want a figure from before the claim", week, ok)
	}
	d.pinSession("conversation", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	if answer := d.turn("conversation", opusModel); !strings.Contains(answer.body, "msg_held") {
		t.Fatalf("calibration: the turn got %+v, want it served on held after one claim", answer)
	}
	row := claimRows(t, d.server)["held"]
	if !row.wholeFromTheClaim("7d") {
		t.Fatalf("after the claim held's row reads %+v, not read since the claim: %v; want no figure from before it", row.Windows, row.NotReadSinceClaim)
	}
}

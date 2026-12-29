package proxy

import (
	"bytes"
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
)

// PATCHES §102.1: from the moment the provider says that a claim used a reset, the account's
// row says what the daemon knows from the claim itself, before any reading.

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

// replyHeaderDaemon is a daemon whose every answer to a turn carries header, as Anthropic's
// answers carry how much is used.
type replyHeaderDaemon struct{ *claudeClaimDaemon }

func withReplyHeaders(t *testing.T, d *claudeClaimDaemon, f *claudeClaimFake, header http.Header) replyHeaderDaemon {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		maps.Copy(w.Header(), header)
		f.turn(w, r)
	}))
	t.Cleanup(upstream.Close)
	copy := *d
	copy.server.ClaudeUpstream = mustURL(t, upstream.URL)
	copy.proxy = httptest.NewServer(copy.server.Handler())
	t.Cleanup(copy.proxy.Close)
	return replyHeaderDaemon{&copy}
}

// A chat on Fable meets its limit, and the page after the claim says nothing of Fable. An answer
// from before the claim had said that all of it is used. That is no reading of what the claim gave
// back: the turn goes on where it was, and the row does not go back to it. Nor does anything settle
// the claim but a reading, so no second one follows.
func TestAFigureOfFableFromBeforeTheClaimSaysNothingAfterIt(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": {week: 20, fable: 95, grants: []bool{true}}, "spare": {week: 40, fable: 10}})
	d := f.daemon(t, "")
	d.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		response, err := f.anthropic(req)
		if claims, _ := f.counts(); err == nil && claims > 0 && req.URL.Path == "/api/oauth/usage" && req.Header.Get("Authorization") == "Bearer tok-held" {
			body, _ := io.ReadAll(response.Body)
			response.Body = io.NopCloser(bytes.NewReader(bytes.Replace(body, []byte("seven_day_oauth_apps"), []byte("nobody_knows_this"), 1)))
		}
		return response, err
	})}
	d.pinSession("conversation", "held")
	// It is a subagent's turn that brings the figure, so the chat's main model is Fable (PATCHES §114).
	withReplyHeaders(t, d, f, http.Header{"Anthropic-Ratelimit-Unified-7d_oi-Status": {"allowed"}, "Anthropic-Ratelimit-Unified-7d_oi-Utilization": {"1.0"},
		"Anthropic-Ratelimit-Unified-7d_oi-Reset": {strconv.FormatInt(time.Now().Add(72*time.Hour).Unix(), 10)}}).ask("conversation", opusModel, subagentHeaders())
	f.set("held", func(p *claudeClaimProfile) { p.fable = 100 })
	answer := d.turn("conversation", "claude-fable-5-2")
	if claims, served := f.counts(); claims != 1 || !reflect.DeepEqual(served, []string{"held 200", "held 429", "held 200"}) {
		t.Fatalf("%d claims, served %v, want one and the turn on held: %+v", claims, served, answer)
	}
	if row := claimRows(t, d.server)["held"]; !row.wholeFromTheClaim(fableWindow) {
		t.Errorf("after the claim the row says %+v, want Fable as the claim left it", row.Windows)
	}
	d.server.autoResetReadings(t.Context())
	if d.server.autoResetUnsettledClaim(autoResetKey(accounts.Account{ID: "held", Provider: accounts.ProviderClaude}), nil) == "" {
		t.Error("the claim is settled, and nobody has read Fable since")
	}
}

// The resets that an account has left are known from the claim until the page is read, and no claim
// goes by that. Then the next one does.
func TestNoClaimGoesByWhatAClaimLeft(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	d := f.daemon(t, "")
	page := answerReadsAfterClaim(d, f, "held", pageRefuses)
	limit := func(chat, model string, spent func(*claudeClaimProfile)) int {
		f.set("held", spent)
		d.clearMarks("held")
		d.pinSession(chat, "held")
		d.turn(chat, model)
		claims, _ := f.counts()
		return claims
	}
	limit("week", opusModel, func(p *claudeClaimProfile) { p.week = 100 })
	wantBlockFromClaim(t, "after the claim", claimRows(t, d.server)["held"])
	if claims := limit("fable", "claude-fable-5-2", func(p *claudeClaimProfile) { p.fable = 100 }); claims != 1 || !strings.Contains(d.decision("held").Reason, "not from a reading") {
		t.Errorf("%d claims, and nobody has read the account since the first: %+v", claims, d.decision("held"))
	}
	page.set(pageServes, false)
	time.Sleep(1100 * time.Millisecond) // the page refused with a second to wait
	d.measure()
	setAutoResetClock(d.server, later(11*time.Minute))
	if claims := limit("fable again", "claude-fable-5-2", func(p *claudeClaimProfile) { p.fable = 100 }); claims != 2 {
		t.Errorf("%d claims after a reading, want the one for Fable too: %+v", claims, d.decision("held"))
	}
}

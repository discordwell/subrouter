package proxy

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §56: an account holding an unclaimed saved reset ranks at 2x and
// drains early below a quarter of its week. selectacct decides both from
// Score.ResetHeldUntil; these tests pin how this daemon sets it, publishes it,
// reads a peer's, and shows it.

// The carry rule. A Known cedar_ember reading decides; a reading that knows
// nothing carries the seed's hold; another program's reset holds nothing.
// Each reading below is what agentclaude.ResetInfo makes of a real block.
func TestResetHoldCarryRule(t *testing.T) {
	now := time.Now()
	ends := now.Add(5 * 24 * time.Hour).UTC().Truncate(time.Second)
	seedHold := now.Add(2 * 24 * time.Hour)
	seed := selectacct.Score{AccountID: "acct", Provider: accounts.ProviderClaude, ResetHeldUntil: seedHold}
	grant := func(left int, endsAt string) agentclaude.ResetGrant {
		return agentclaude.ResetGrant{ID: "opus_5_5_launch", ResetsTotal: 1, ResetsLeft: left, EndsAt: endsAt}
	}
	read := func(status agentclaude.ResetStatus, at time.Time) *accounts.ComplimentaryResetInfo {
		return agentclaude.ResetInfo(&status, at)
	}
	endsAt := ends.Format(time.RFC3339)
	for _, c := range []struct {
		name string
		info *accounts.ComplimentaryResetInfo
		want time.Time
	}{
		{"held: the read sets the expiry", read(agentclaude.ResetStatus{Eligible: true, Grants: []agentclaude.ResetGrant{grant(1, endsAt)}}, now), ends},
		{"claimed: no hold", read(agentclaude.ResetStatus{Eligible: true, Grants: []agentclaude.ResetGrant{grant(0, endsAt)}}, now), time.Time{}},
		{"expired unclaimed: no hold",
			read(agentclaude.ResetStatus{Eligible: true, Grants: []agentclaude.ResetGrant{grant(1, now.Add(-time.Hour).UTC().Format(time.RFC3339))}}, now), time.Time{}},
		{"ineligible with a reset left: no hold",
			read(agentclaude.ResetStatus{IneligibleReason: "cli_version", Grants: []agentclaude.ResetGrant{grant(1, endsAt)}}, now), time.Time{}},
		// Anthropic decides when a grant with no readable ends_at expires, so
		// ResetInfo still counts it Available; there is no expiry to hold to.
		{"an expiry that does not parse: no hold", read(agentclaude.ResetStatus{Eligible: true, Grants: []agentclaude.ResetGrant{grant(1, "soon")}}, now), time.Time{}},
		// A read from before the expiry, built into a score after it.
		{"read Available, expired since: no hold",
			read(agentclaude.ResetStatus{Eligible: true, Grants: []agentclaude.ResetGrant{grant(1, now.Add(-time.Minute).UTC().Format(time.RFC3339))}}, now.Add(-time.Hour)), time.Time{}},
		{"no block: the seed's hold carries", nil, seedHold},
		{"unread (\"unavailable\"): the seed's hold carries",
			read(agentclaude.ResetStatus{IneligibleReason: agentclaude.ResetUnavailableReason}, now), seedHold},
		{"unreadable (a setup token): the seed's hold carries", agentclaude.UnreadableResetInfo(), seedHold},
		{"Codex reset credits: no hold", &accounts.ComplimentaryResetInfo{Known: true, Available: true, Source: "rate_limit_reset_credits",
			ExpiresAt: endsAt}, time.Time{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := resetHeldUntil(c.info, seed, now); !got.Equal(c.want) {
				t.Fatalf("resetHeldUntil(%+v) = %v, want %v", c.info, got, c.want)
			}
		})
	}
}

// cedarEmberBlock is an eligible cedar_ember block holding grants.
func cedarEmberBlock(grants ...map[string]any) string {
	raw, _ := json.Marshal(map[string]any{
		"eligible": true, "ineligible_reason": nil, "at_limit": false, "exhausted": []string{},
		"grants": grants, "next_grant_id": grants[0]["id"],
	})
	return string(raw)
}

// fableGrant is a grant as every pooled account held them on 2026-11-09: it
// clears only the Fable limit, not the general week.
func fableGrant(left int, ends time.Time) map[string]any {
	return map[string]any{
		"id": "fable_5_2_launch", "label": "New model launch: one Fable reset for Max, Team Premium and Enterprise Premium",
		"resets_total": left, "resets_left": left, "ends_at": ends.UTC().Format(time.RFC3339),
		"clears": []string{"seven_day_overage_included"}, "paused": false, "usable_now": false, "use_requires_limit": true,
	}
}

// weekGrant is a grant shaped as October's: it clears the general week.
func weekGrant(left int, ends time.Time) map[string]any {
	return map[string]any{
		"id": "opus_5_5_launch", "label": "Claude Opus 5.5 launch: one usage-limit reset for Pro and Max",
		"resets_total": 1, "resets_left": left, "ends_at": ends.UTC().Format(time.RFC3339),
		"clears": []string{"five_hour", "seven_day", "seven_day_overage_included"}, "paused": false, "usable_now": false,
		"use_requires_limit": true,
	}
}

// fableGrantEnds is the live Fable grant's use-by time, 2027-03-09T07:59Z,
// while it is still more than a day ahead of now; after that the same 119
// days out the pool saw it on 2026-11-09, so the grant stays live and a hold
// read off it would still show.
func fableGrantEnds(now time.Time) time.Time {
	ends := time.Date(2027, 3, 9, 7, 59, 0, 0, time.UTC)
	if ends.Before(now.Add(24 * time.Hour)) {
		ends = now.Add(119 * 24 * time.Hour).UTC().Truncate(time.Second)
	}
	return ends
}

// resetHoldUsage is a box account's usage answer: 10% of its 5h used, pctUsed
// of its week with three days to the roll, and block as its cedar_ember ("" for
// none).
func resetHoldUsage(now time.Time, weekUsed float64, block string) string {
	extra := ""
	if block != "" {
		extra = `"cedar_ember":` + block
	}
	return claudeUsageJSON(now, 10, 3*time.Hour, weekUsed, 72*time.Hour, extra)
}

// Both places a fresh local score is built -- the usage-status republish and
// the scheduled refresh -- set the hold by the carry rule, on scores the real
// sweep and the real refresh build from real usage answers. Every account is
// seeded with a hold the read must either replace, keep or clear. Only a
// grant that clears the general week holds: an account holding only Fable
// grants, with a fifth of its week left, comes out with no hold and so no
// early burndown, and one whose Fable grant lapses before its week grant is
// held to the week grant.
func TestBothScoreBuildSitesHoldAnAccountOnItsSavedReset(t *testing.T) {
	now := time.Now()
	ends := now.Add(5 * 24 * time.Hour).UTC().Truncate(time.Second)
	seedHold := now.Add(2 * 24 * time.Hour)
	later := ends.Add(3 * 24 * time.Hour)
	usage := map[string]string{
		"holder":  resetHoldUsage(now, 50, resetBlock(true, false, false, false, 1, ends)),
		"unread":  resetHoldUsage(now, 50, `{"eligible":false,"ineligible_reason":"unavailable","grants":[]}`),
		"noblock": resetHoldUsage(now, 50, ""),
		"claimed": resetHoldUsage(now, 50, resetBlock(true, false, false, false, 0, ends)),
		"fable":   resetHoldUsage(now, 80, cedarEmberBlock(fableGrant(2, fableGrantEnds(now)))),
		"mixed":   resetHoldUsage(now, 50, cedarEmberBlock(fableGrant(1, ends), weekGrant(1, later))),
	}
	want := map[string]time.Time{"holder": ends, "unread": seedHold, "noblock": seedHold, "claimed": {}, "fable": {}, "mixed": later}
	seeded := func(t *testing.T) Server {
		t.Helper()
		box, _, _ := claudeUsageBox(t, usage, nil)
		seeds := make([]selectacct.Score, 0, len(usage))
		for id := range usage {
			seeds = append(seeds, selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude,
				Headroom: 1, ShortHeadroom: 1, ResetHeldUntil: seedHold})
		}
		box.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(seeds))
		return box
	}
	check := func(t *testing.T, site string, held func(id string) (selectacct.Score, bool)) {
		t.Helper()
		for id, wantHold := range want {
			score, ok := held(id)
			if !ok || !score.Fresh {
				t.Fatalf("calibration: %s built no fresh score for %s (%+v)", site, id, score)
			}
			if !score.ResetHeldUntil.Equal(wantHold) {
				t.Errorf("%s: %s held until %v, want %v", site, id, score.ResetHeldUntil, wantHold)
			}
		}
	}

	t.Run("usage-status republish", func(t *testing.T) {
		box := seeded(t)
		ctx := context.Background()
		box.updateSchedulerFromUsageStatusesContext(ctx, box.AccountRef.UsageStatuses(ctx))
		check(t, "the usage-status republish", func(id string) (selectacct.Score, bool) {
			return box.SchedulerRef.Get().LookupScore(accounts.ProviderClaude, id)
		})
	})
	t.Run("scheduled refresh", func(t *testing.T) {
		box := seeded(t)
		available := make([]accounts.Account, 0, len(usage))
		for id := range usage {
			available = append(available, accounts.Account{ID: id, Provider: accounts.ProviderClaude,
				AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id})
		}
		scores, scored := box.scoreAccounts(context.Background(), available)
		if scored != len(usage) {
			t.Fatalf("calibration: the refresh scored %d of %d accounts", scored, len(usage))
		}
		check(t, "the scheduled refresh", func(id string) (selectacct.Score, bool) {
			return selectacct.NewScheduler(scores).LookupScore(accounts.ProviderClaude, id)
		})
	})
}

// The scheduled refresh holds an account on the fallback read's last answer,
// as the sweep publishes it, but never starts a fallback read: the sweep
// knows a setup token cannot read the saved reset and starts none for it,
// and the refresh, which does not, would otherwise send one an hour per
// setup token, every one refused. Starting a read stamps its entry before
// anything is sent, so the entry is what proves none was started.
func TestTheScheduledRefreshNeverStartsAFallbackRead(t *testing.T) {
	fallbackEntry := func(ref *AccountRef, id string) (claudeResetStatusEntry, bool) {
		ref.claudeResetMu.Lock()
		defer ref.claudeResetMu.Unlock()
		entry, ok := ref.claudeResetStatuses[id]
		return entry, ok
	}

	t.Run("a setup token", func(t *testing.T) {
		now := time.Now()
		store := agentclaude.Store{Dir: t.TempDir()}
		if err := store.ImportProfileCredential("setup", agentclaude.CredentialInfo{
			AccessToken: "sk-ant-oat01-" + strings.Repeat("a", 40), ExpiresAt: now.Add(300 * 24 * time.Hour).UnixMilli(),
			Scopes: []string{agentclaude.SetupTokenScope},
		}); err != nil {
			t.Fatal(err)
		}
		// A setup token cannot read the usage endpoint, with skip_spend or
		// without; its windows come from the probe's unified headers.
		var fallbackReads atomic.Int32
		client := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			respond := func(status int, header http.Header, body string) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			}
			switch req.URL.Path {
			case "/api/oauth/usage":
				if req.URL.Query().Get("skip_spend") == "1" {
					fallbackReads.Add(1)
				}
				return respond(http.StatusForbidden, http.Header{},
					`{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile"}}`)
			case "/v1/messages":
				header := http.Header{}
				for prefix, used := range map[string]string{"5h": "0.1", "7d": "0.3", "7d_oi": "0.1"} {
					reset := now.Add(72 * time.Hour)
					if prefix == "5h" {
						reset = now.Add(3 * time.Hour)
					}
					header.Set("anthropic-ratelimit-unified-"+prefix+"-status", "allowed")
					header.Set("anthropic-ratelimit-unified-"+prefix+"-utilization", used)
					header.Set("anthropic-ratelimit-unified-"+prefix+"-reset", strconv.FormatInt(reset.Unix(), 10))
				}
				return respond(http.StatusOK, header, `{"type":"message"}`)
			}
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
			return respond(http.StatusNotFound, http.Header{}, "")
		})}
		ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: store, client: client}
		ref.EnableClaudeResetFallback(time.Hour)
		server := Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}
		ctx := context.Background()

		statuses := ref.UsageStatuses(ctx)
		if len(statuses) != 1 || !statuses[0].UsageFresh || statuses[0].ComplimentaryReset == nil ||
			statuses[0].ComplimentaryReset.Status != "unreadable" {
			t.Fatalf("calibration: the sweep did not read a setup token fresh with its reset unreadable: %+v", statuses)
		}
		id := statuses[0].ID
		if _, started := fallbackEntry(ref, id); started {
			t.Fatal("calibration: the sweep started a fallback read for a setup token")
		}
		if _, scored := server.scoreAccounts(ctx, server.accountListContext(ctx)); scored != 1 {
			t.Fatalf("calibration: the refresh scored %d accounts, want the setup token", scored)
		}
		if entry, started := fallbackEntry(ref, id); started {
			t.Fatalf("the scheduled refresh started a fallback read for a setup token (in flight %v, sent %v); the sweep starts none",
				entry.inflight, entry.at)
		}
		if n := fallbackReads.Load(); n != 0 {
			t.Fatalf("%d fallback reads sent for a setup token", n)
		}
	})

	t.Run("an OAuth account the fallback has answered", func(t *testing.T) {
		now := time.Now()
		ends := now.Add(5 * 24 * time.Hour).UTC().Truncate(time.Second)
		// The sweep's own read carries no block; Claude Code's own read does.
		fake := &anthropicFake{t: t, block: resetBlock(true, false, false, false, 1, ends), blockOnlyWithSkipSpend: true}
		server, _ := resetDaemon(t, fake)
		ref := server.AccountRef
		ref.EnableClaudeResetFallback(time.Hour)
		ctx := context.Background()
		account := accounts.Account{ID: "held", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "held-access"}
		// The answer stored as the fallback stores one, sent 90 minutes ago:
		// past the interval, so the sweep would read again, and inside twice
		// it, so it is still served.
		sent := now.Add(-90 * time.Minute)
		usage, status, err := agentclaude.FetchResetStatus(ctx, ref.client, account.Token)
		if err != nil || status == nil {
			t.Fatalf("calibration: Claude Code's own read answered %+v (%v)", status, err)
		}
		ref.finishClaudeResetFallback(account.ID, account.Token, sent, usage, status, err)
		sentBefore := fake.readsWithSkipSpend()

		scores, scored := server.scoreAccounts(ctx, []accounts.Account{account})
		score, ok := selectacct.NewScheduler(scores).LookupScore(accounts.ProviderClaude, account.ID)
		if scored != 1 || !ok || !score.Fresh {
			t.Fatalf("calibration: the refresh scored %d accounts, built %+v", scored, score)
		}
		if !score.ResetHeldUntil.Equal(ends) {
			t.Fatalf("the scheduled refresh held the account until %v, want %v off the fallback's stored answer", score.ResetHeldUntil, ends)
		}
		if entry, _ := fallbackEntry(ref, account.ID); entry.inflight || !entry.at.Equal(sent) || fake.readsWithSkipSpend() != sentBefore {
			t.Fatalf("the scheduled refresh started a fallback read (in flight %v, sent %v, want %v)", entry.inflight, entry.at, sent)
		}
	})
}

// The keys a peer publishes its hold under: the week key, and the legacy key
// that a peer since §64 publishes beside it and an older peer publishes for a
// Fable-only grant too.
const (
	weekHoldKey   = "seconds_to_held_week_reset_expiry"
	legacyHoldKey = "seconds_to_held_reset_expiry"
)

// decemberWeekGrant is the week reset the pool read on 2026-11-22, one per
// account: it clears the general week and the Fable limit.
func decemberWeekGrant(left int, ends time.Time) map[string]any {
	return map[string]any{
		"id": "week_reset", "resets_total": 1, "resets_left": left, "ends_at": ends.UTC().Format(time.RFC3339),
		"clears": []string{"seven_day", "seven_day_overage_included"}, "paused": false, "usable_now": false,
		"use_requires_limit": true,
	}
}

// republished is a box after one usage-status republish: each account's
// score built from its usage answer and the saved reset read with it.
func republished(t *testing.T, usage map[string]string) (Server, selectacct.Scheduler) {
	t.Helper()
	box, _, _ := claudeUsageBox(t, usage, nil)
	box.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	ctx := context.Background()
	box.updateSchedulerFromUsageStatusesContext(ctx, box.AccountRef.UsageStatuses(ctx))
	scheduler := box.SchedulerRef.Get()
	for id := range usage {
		if score, ok := scheduler.LookupScore(accounts.ProviderClaude, id); !ok || !score.Fresh {
			t.Fatalf("calibration: no fresh score for %s (%+v)", id, score)
		}
	}
	return box, scheduler
}

// explainClaude ranks the named Claude OAuth accounts account-wide (pool "")
// or on one model pool, as a new session would be placed.
func explainClaude(t *testing.T, scheduler selectacct.Scheduler, pool string, ids ...string) []selectacct.Explanation {
	t.Helper()
	if pool != "" {
		scheduler = scheduler.ForModel(pool)
	}
	candidates := make([]accounts.Account, 0, len(ids))
	for _, id := range ids {
		candidates = append(candidates, accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth})
	}
	explained, err := scheduler.Explain(candidates)
	if err != nil || len(explained) != len(ids) {
		t.Fatalf("explain %v on %q: %v, %v", ids, pool, explained, err)
	}
	return explained
}

// resetRows is the usage-status rows' saved resets and published holds.
type resetRow struct {
	ID                 string                           `json:"id"`
	ComplimentaryReset *accounts.ComplimentaryResetInfo `json:"complimentary_reset"`
}

func resetRows(t *testing.T, box Server) ([]byte, map[string]resetRow) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, remotePoolUsagePath, nil)
	req.Header.Set("Authorization", "Bearer admin")
	recorder := httptest.NewRecorder()
	box.Handler().ServeHTTP(recorder, req)
	var rows []resetRow
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &rows) != nil {
		t.Fatalf("usage-status = %d: %s", recorder.Code, recorder.Body.String())
	}
	out := map[string]resetRow{}
	for _, row := range rows {
		out[row.ID] = row
	}
	return recorder.Body.Bytes(), out
}

// PATCHES §64: an account with a week reset and Fable resets is a week holder
// until the week reset's end, whichever ends first, never the Fable reset's;
// with two live week resets, until the sooner end.
func TestTheWeekHoldEndsWithTheSoonerWeekReset(t *testing.T) {
	now := time.Now()
	weekEnds := now.Add(5 * 24 * time.Hour).UTC().Truncate(time.Second)
	fableSooner := now.Add(2 * 24 * time.Hour).UTC().Truncate(time.Second)
	secondWeek := decemberWeekGrant(1, weekEnds.Add(3*24*time.Hour))
	secondWeek["id"] = "week_reset_b"
	_, scheduler := republished(t, map[string]string{
		"week-then-fable": resetHoldUsage(now, 50, cedarEmberBlock(decemberWeekGrant(1, weekEnds), fableGrant(2, fableGrantEnds(now)))),
		"fable-then-week": resetHoldUsage(now, 50, cedarEmberBlock(fableGrant(1, fableSooner), decemberWeekGrant(1, weekEnds))),
		"two-weeks":       resetHoldUsage(now, 50, cedarEmberBlock(secondWeek, decemberWeekGrant(1, weekEnds))),
		"two-weeks-swap":  resetHoldUsage(now, 50, cedarEmberBlock(decemberWeekGrant(1, weekEnds), secondWeek)),
	})
	for _, id := range []string{"week-then-fable", "fable-then-week", "two-weeks", "two-weeks-swap"} {
		score, _ := scheduler.LookupScore(accounts.ProviderClaude, id)
		if !score.ResetHeldUntil.Equal(weekEnds) {
			t.Errorf("%s held until %v, want the sooner week reset's end %v", id, score.ResetHeldUntil, weekEnds)
		}
	}
}

// PATCHES §64: a week reset travels apart from any Fable reset, in usage-status
// (week_held_until, remaining_by_kind) and in pool.json (fable_resets).
func TestTheWeekHoldTravelsApartFromFableResets(t *testing.T) {
	now := time.Now()
	weekEnds := now.Add(5 * 24 * time.Hour).UTC().Truncate(time.Second)
	fableEnds := fableGrantEnds(now)
	box, scheduler := republished(t, map[string]string{
		"a-week":  resetHoldUsage(now, 50, cedarEmberBlock(decemberWeekGrant(1, weekEnds))),
		"b-fable": resetHoldUsage(now, 50, cedarEmberBlock(fableGrant(2, fableEnds))),
		"c-both":  resetHoldUsage(now, 50, cedarEmberBlock(decemberWeekGrant(1, weekEnds), fableGrant(1, fableEnds))),
	})

	_, rows := resetRows(t, box)
	for id, want := range map[string]struct {
		held   string
		byKind map[string]int
	}{
		"a-week":  {weekEnds.Format(time.RFC3339), map[string]int{"week": 1}},
		"b-fable": {"", map[string]int{"fable": 2}},
		"c-both":  {weekEnds.Format(time.RFC3339), map[string]int{"week": 1, "fable": 1}},
	} {
		row := rows[id]
		if row.ComplimentaryReset == nil || row.ComplimentaryReset.WeekHeldUntil != want.held ||
			!maps.Equal(row.ComplimentaryReset.RemainingByKind, want.byKind) {
			t.Errorf("usage-status %s: complimentary_reset %+v; want week_held_until %q, remaining_by_kind %v",
				id, row.ComplimentaryReset, want.held, want.byKind)
		}
	}

	statuses := box.AccountRef.UsageStatuses(context.Background())
	for _, status := range statuses {
		row := poolRow{Provider: "claude", ID: status.ID, Pools: []string{poolNameLocal}}
		applyPoolReadings(&row, status, scheduler, true, now)
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			FableResets int `json:"fable_resets"`
		}
		_ = json.Unmarshal(raw, &wire)
		if want := map[string]int{"a-week": 0, "b-fable": 2, "c-both": 1}[status.ID]; wire.FableResets != want {
			t.Errorf("pool.json %s: %s; want fable_resets %d", status.ID, raw, want)
		}
	}

}

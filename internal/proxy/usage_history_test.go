package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// PATCHES §92.1: the durable usage history, its segments and the claim
// records.

func testUsageHistory(t *testing.T, options ...usageHistoryOption) (*UsageHistory, *syncBuffer, string) {
	t.Helper()
	logs := &syncBuffer{}
	path := filepath.Join(t.TempDir(), UsageHistoryFile)
	return newUsageHistory(path, slog.New(slog.NewJSONHandler(logs, nil)), options...), logs, path
}

func historyPoints(h *UsageHistory, provider, account, meter string) []usageMeterReading {
	h.mu.Lock()
	defer h.mu.Unlock()
	if series := h.series[usageSeriesKey{provider, account, meter}]; series != nil {
		return append([]usageMeterReading(nil), series.points...)
	}
	return nil
}

func historyClaims(h *UsageHistory) []usageClaim {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]usageClaim(nil), h.claims...)
}

func historyFileLines(t *testing.T, path string) []usageHistoryLine {
	t.Helper()
	lines, err := readUsageHistoryFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return lines
}

func claudeWeek(used float64, roll time.Time) []accounts.UsageWindow {
	return []accounts.UsageWindow{{Name: "7d", UsedPercent: used, LimitWindowSeconds: 7 * 24 * 3600, ResetAt: roll}}
}

// codexWeekRead is a Codex week as a usage read taken at at reports it.
func codexWeekRead(used float64, resetAfter int64, at time.Time) []accounts.UsageWindow {
	return []accounts.UsageWindow{{Name: "primary", UsedPercent: used, LimitWindowSeconds: 7 * 24 * 3600,
		ResetAfterSeconds: resetAfter, ResetAt: at.Add(time.Duration(resetAfter) * time.Second)}}
}

// Behaviour 2. A second daemon on the same state directory loads what the
// first wrote; a point two workers both wrote is stored once.
func TestTheSeriesSurvivesARestartAndAPointWrittenTwiceIsStoredOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), UsageHistoryFile)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	account := accounts.Account{ID: "worker@example.com", Provider: accounts.ProviderCodex}
	at := time.Now().Add(-time.Hour)
	later := at.Add(5 * time.Minute)
	// A retiring worker and the one replacing it read the same readings.
	retiring, replacing := newUsageHistory(path, logger), newUsageHistory(path, logger)
	for _, h := range []*UsageHistory{retiring, replacing} {
		h.observe(account, codexWeekRead(30, 200000, at), at)
		h.observe(account, codexWeekRead(35, 199700, later), later)
		if err := h.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	points := historyPoints(newUsageHistory(path, logger), "codex", account.ID, usageMeterWeek)
	if len(points) != 2 || points[0].At != at.UnixMicro() || points[0].Used != 0.30 || points[1].At != later.UnixMicro() || points[1].Used != 0.35 {
		t.Fatalf("the restarted daemon loaded %+v, want the two points once each", points)
	}
}

// Readings that keep arriving keep the file under its size bound, with the newest
// kept.
func TestTheUsageHistoryStaysUnderItsSizeBound(t *testing.T) {
	const bound = 4096
	h, _, path := testUsageHistory(t, withUsageHistoryMaxBytes(bound))
	roll := time.Now().Add(time.Hour)
	last := roll.Add(-11 * time.Hour)
	for i := range 600 {
		last = last.Add(time.Minute)
		h.observe(accounts.Account{ID: "held", Provider: accounts.ProviderClaude}, claudeWeek(float64(i%97), roll), last)
		if i%20 != 19 {
			continue
		}
		if err := h.Flush(); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || info.Size() > bound {
			t.Fatalf("after %d readings: %v (%v), want at most %d bytes", i+1, info, err, bound)
		}
	}
	if lines := historyFileLines(t, path); len(lines) == 0 || lines[len(lines)-1].At != last.UnixMicro() {
		t.Fatalf("the newest reading is not the last of the file's %d lines", len(lines))
	}
}

// claudeClaimUsage answers fake's usage reads as a claim leaves them, after
// §64's measured claim: before any claim the week is spent and the Fable
// meter at 116 %, after it the week reads 42 % and the Fable meter 0, both
// rolling at roll. Every other request goes to fake.
func claudeClaimUsage(fake *anthropicFake, roll time.Time) *http.Client {
	inner := fake.client().Transport
	return &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/oauth/usage" {
			return inner.RoundTrip(req)
		}
		week, fable := 100.0, 116.0
		if fake.claimCount() > 0 {
			week, fable = 42, 0
		}
		fake.mu.Lock()
		block := fake.block
		fake.mu.Unlock()
		resets := roll.UTC().Format(time.RFC3339)
		body := fmt.Sprintf(`{"seven_day":{"utilization":%v,"resets_at":%q},"seven_day_oauth_apps":{"utilization":%v,"resets_at":%q}`, week, resets, fable, resets)
		if block != "" {
			body += `,"cedar_ember":` + block
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body + "}")), Request: req}, nil
	})}
}

// Behaviour 6. A Claude claim through the daemon's handler leaves in the file
// what each meter read before it and in the first reading that follows.
func TestAClaudeClaimRecordsEachMeterBeforeAndAfter(t *testing.T) {
	fake := &anthropicFake{
		t:          t,
		block:      resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)),
		claimBody:  `{"result":"reset","resets_left":0,"cleared":["five_hour","seven_day"]}`,
		afterClaim: resetBlock(true, false, false, false, 0, time.Now().Add(20*24*time.Hour)),
	}
	server, _ := resetDaemon(t, fake)
	server.AccountRef.client = claudeClaimUsage(fake, time.Now().Add(3*24*time.Hour))
	h, _, path := testUsageHistory(t)
	server.AccountRef.SetUsageHistory(h)
	if code, response := postClaudeReset(t, server.Handler(), claimJSON("")); code != http.StatusOK || response.Result != "reset" {
		t.Fatalf("claim: %d %+v", code, response)
	}
	if err := h.Flush(); err != nil {
		t.Fatal(err)
	}
	var claims []usageClaim
	for _, line := range historyFileLines(t, path) {
		if line.Claim != nil {
			claims = append(claims, *line.Claim)
		}
	}
	if len(claims) != 1 || claims[0].Provider != "claude" || claims[0].Kind != "week" || claims[0].Result != "reset" || claims[0].Failed {
		t.Fatalf("the file holds the claims %+v, want one of a week", claims)
	}
	used := func(readings []usageMeterReading) map[string]float64 {
		out := map[string]float64{}
		for _, reading := range readings {
			out[reading.Meter] = reading.Used
		}
		return out
	}
	before, after := used(claims[0].Before), used(claims[0].After)
	if !maps.Equal(before, map[string]float64{usageMeterWeek: 1, usageMeterFable: 1.16}) || !maps.Equal(after, map[string]float64{usageMeterWeek: 0.42, usageMeterFable: 0}) {
		t.Fatalf("the claim is written with %v before it and %v after", before, after)
	}
}

func codexRedeemDaemon(t *testing.T, transport http.RoundTripper) (Server, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	stored := proxyStoredOAuthAccount("oauth-identity@example.com", "fresh", time.Now().Add(time.Hour))
	stored.Email = "stable-routing-id"
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	return Server{AccountRef: NewAccountRef(store, nil, &http.Client{Transport: transport}), MaxBodyBytes: 1024}, "stable-routing-id"
}

func postCodexRedeem(t *testing.T, server Server, account string) RateLimitResetResult {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, loopbackAdminRequest(http.MethodPost, "/_subrouter/rate-limit-reset?email="+account, nil))
	var payload struct {
		Results []RateLimitResetResult `json:"results"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &payload) != nil || len(payload.Results) != 1 {
		t.Fatalf("redeem: %d %s", recorder.Code, recorder.Body.String())
	}
	return payload.Results[0]
}

// Behaviour 6. A Codex redeem records the week before it and the reading
// after, where the fake provider restarts the 7 days.
func TestACodexRedeemRecordsTheWeekBeforeAndTheRestartedWeekAfter(t *testing.T) {
	var consume int
	server, id := codexRedeemDaemon(t, whamResponder(t, &consume, true))
	h, _, _ := testUsageHistory(t)
	server.AccountRef.SetUsageHistory(h)
	result, claims := postCodexRedeem(t, server, id), historyClaims(h)
	if !result.Reset || len(claims) != 1 || claims[0].Account != id || claims[0].Failed || len(claims[0].Before) != 1 || len(claims[0].After) != 1 {
		t.Fatalf("redeem %+v recorded %+v, want one claim with the week before and after it", result, claims)
	}
	before, after := claims[0].Before[0], claims[0].After[0]
	if before.Meter != usageMeterWeek || before.Used != 1 || before.At >= claims[0].At || after.Used != 0 || !after.Unstarted || after.At < claims[0].At {
		t.Errorf("the redeem at %d is recorded with %+v before it and %+v after, want a spent week and an unstarted one", claims[0].At, before, after)
	}
}

// Behaviour 8. With the history off (no history attached, as serve leaves it
// under SUBROUTER_USAGE_HISTORY=0) a redeem and the readings around it record
// nothing, and the redeem answers as it does with the history on.
func TestWithTheHistoryOffARedeemRecordsNothingAndAnswersAsBefore(t *testing.T) {
	results := map[bool]RateLimitResetResult{}
	for _, on := range []bool{true, false} {
		var consume int
		server, id := codexRedeemDaemon(t, whamResponder(t, &consume, true))
		var h *UsageHistory
		if on {
			h, _, _ = testUsageHistory(t)
			server.AccountRef.SetUsageHistory(h)
		}
		results[on] = postCodexRedeem(t, server, id)
		if on && len(historyClaims(h)) != 1 {
			t.Fatalf("calibration: with the history on, %d claims recorded", len(historyClaims(h)))
		}
		if !on && server.AccountRef.history() != nil {
			t.Fatal("a daemon with the history off holds one")
		}
	}
	strip := func(result RateLimitResetResult) RateLimitResetResult {
		for _, windows := range [][]accounts.UsageWindow{result.WindowsBefore, result.WindowsAfter} {
			for i := range windows {
				windows[i].ResetAt = time.Time{}
			}
		}
		return result
	}
	if on, off := strip(results[true]), strip(results[false]); !reflect.DeepEqual(on, off) {
		t.Fatalf("the redeem answered %+v with the history on and %+v with it off", on, off)
	}
	var none *UsageHistory
	none.observe(accounts.Account{ID: "held", Provider: accounts.ProviderClaude}, claudeWeek(10, time.Now().Add(time.Hour)), time.Now())
	none.finishClaim(none.startClaim(accounts.Account{ID: "held", Provider: accounts.ProviderClaude}, "week", time.Now()), "reset", true)
	if err := errors.Join(none.Flush(), none.Close()); err != nil {
		t.Fatal(err)
	}
}

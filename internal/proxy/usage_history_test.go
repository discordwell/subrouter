package proxy

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// What a claim gives back is learnt from what each meter read before and after it, so both stand in the file, for either provider.
func TestAClaimIsRecordedWithWhatItGaveBack(t *testing.T) {
	record := func(ref *AccountRef, claims func()) usageClaim {
		t.Helper()
		h, _, path := testUsageHistory(t)
		ref.SetUsageHistory(h)
		claims()
		if err := h.Flush(); err != nil {
			t.Fatal(err)
		}
		var found []usageClaim
		for _, line := range historyFileLines(t, path) {
			if line.Claim != nil {
				found = append(found, *line.Claim)
			}
		}
		if len(found) != 1 || found[0].Failed {
			t.Fatalf("the file holds the claims %+v, want one", found)
		}
		return found[0]
	}
	used := func(readings []usageMeterReading) map[string]float64 {
		out := map[string]float64{}
		for _, reading := range readings {
			out[reading.Meter] = reading.Used
		}
		return out
	}
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": {week: 100, fable: 80, grants: []bool{false}}})
	d := f.daemon(t, "")
	claude := record(d.server.AccountRef, func() { d.measure(); d.byHand() })
	c := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 100, credits: heldCodexCredits("credit")}})
	codex := record(c.server.AccountRef, func() { c.measure(); c.byHand(nil) })
	if before, after := used(claude.Before), used(claude.After); claude.Provider != "claude" || claude.Kind != "week" || claude.Account != "held" || claude.Result != "reset" ||
		!maps.Equal(before, map[string]float64{usageMeterWeek: 1, "fable": 0.8}) || !maps.Equal(after, map[string]float64{usageMeterWeek: 0, "fable": 0}) {
		t.Errorf("Claude's is %+v", claude)
	}
	if before, after := used(codex.Before), used(codex.After); codex.Provider != "codex" || codex.Account != heldCodex || !maps.Equal(before, map[string]float64{usageMeterWeek: 1}) ||
		!maps.Equal(after, map[string]float64{usageMeterWeek: 0}) || !codex.After[0].Unstarted || codex.Before[0].At > codex.At || codex.After[0].At < codex.At {
		t.Errorf("Codex's is %+v", codex)
	}
}

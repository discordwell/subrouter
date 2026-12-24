package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// PATCHES §93.3: the views of automatic resets, and the manual claims beside
// them. No fake here answers a request to a real provider.

// autoResetRows is each usage-status row's auto_reset, by account id, as a
// reader of the route decodes it.
func autoResetRows(t *testing.T, server Server) map[string]*AutoResetStatus {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, loopbackAdminRequest(http.MethodGet, "/_subrouter/usage-status?snapshot=1", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("usage-status answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var rows []struct {
		ID        string           `json:"id"`
		AutoReset *AutoResetStatus `json:"auto_reset"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
		t.Fatalf("usage-status did not decode: %v", err)
	}
	out := map[string]*AutoResetStatus{}
	for _, row := range rows {
		out[row.ID] = row.AutoReset
	}
	return out
}

// srq reads each row's auto_reset: the mode, the owner's condition, whether a
// claim runs now, and the last automatic decision. An account with no decision
// carries the mode alone.
func TestUsageStatusCarriesTheAutoResetModeAndTheLastDecision(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	f.hold = make(chan struct{})
	d := f.daemon(t, "")
	d.pinSession("conversation", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	answered := make(chan claudeAnswer, 1)
	go func() { answered <- d.ask("conversation", opusModel, nil) }()
	waitClaiming(t, f)
	during := autoResetRows(t, d.server)["held"]
	close(f.hold)
	<-answered
	settle(t, d.server)
	if during == nil || !during.Claiming {
		t.Fatalf("while the claim runs held's row has %+v, want claiming", during)
	}
	rows := autoResetRows(t, d.server)
	if held := rows["held"]; held == nil || held.Mode != "real" || !held.NearEmpty || held.Claiming || held.Last == nil ||
		held.Last.Verdict != AutoResetClaimed || held.Last.Kind != "week" || held.Last.Reset != "week_reset_0" || held.Last.At.IsZero() {
		t.Fatalf("after the claim held's row has %+v, want the week reset claimed", held)
	}
	if spare := rows["spare"]; spare == nil || spare.Mode != "real" || spare.Last != nil {
		t.Fatalf("spare's row has %+v, want the mode and no decision", spare)
	}

	setAutoResetForTest(t, AutoResetOff, false)
	off := newAutoResetClaude(t, heldAndSpare(claudeWall("7d")))
	off.pinSession("conversation", "held")
	off.turn("conversation", opusModel, "")
	if held := autoResetRows(t, off.server)["held"]; held == nil || held.Mode != "off" || held.NearEmpty || held.Last != nil {
		t.Fatalf("with automatic resets off held's row has %+v, want no decision", held)
	}
}

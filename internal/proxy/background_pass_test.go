package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// pass runs one background pass of the daemon's automatic resets.
func (d *autoResetClaude) pass() { d.server.autoResetPass(context.Background()) }

// usageRows is usage-status as a loopback reader gets it, each row's fields
// by account ID.
func usageRows(t *testing.T, server Server) map[string]map[string]json.RawMessage {
	t.Helper()
	rec := httptest.NewRecorder()
	server.handleUsageStatus(rec, loopbackRequest(http.MethodGet, "/_subrouter/usage-status", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("usage-status = %d: %s", rec.Code, rec.Body.String())
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]json.RawMessage{}
	for _, row := range rows {
		var id string
		_ = json.Unmarshal(row["id"], &id)
		out[id] = row
	}
	return out
}

// The background pass reads again a peer whose last body is 10 minutes old, and
// then reads need from the whole pool: here the peer's fresh body takes the pool's
// pressure from 0.6 to 1.5. Reading usage-status and a turn at the wall make no
// peer request, and with the mode off no pass does; a new session's turn does,
// which shows the turns can see the peer.
func TestTheBackgroundPassReadsAStalePeerAndNothingElseDoes(t *testing.T) {
	d := worthClaude(t, AutoResetShadow, map[string]float64{"held": 0.6}, map[string]*autoResetProfile{
		"held":  {week: 60, fable: 20, block: cedarBlock(autoResetWeekGrant("week_reset", 1, false)), roll: 100 * time.Hour, turn: claudeWall("7d")},
		"spare": {week: 40, fable: 10, roll: 100 * time.Hour},
	})
	peerBody := func(rate float64) []byte {
		row := AccountUsageStatus{
			AccountStatus: AccountStatus{ID: "box-account", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Label: "box"},
			Normalized:    &NormalizedUsage{Fresh: true},
			Burn:          UsageBurn{usageMeterWeek: {"24h": {Burn: figure(rate), Covered: 1}}},
		}
		body, _ := json.Marshal([]AccountUsageStatus{row})
		return body
	}
	var requests atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(peerBody(2.4))
	}))
	t.Cleanup(peer.Close)
	pool := NewRemotePool(peer.URL, "", "")
	stale := time.Now().Add(-10 * time.Minute)
	pool.admin.entries = map[string]remotePoolAdminEntry{remotePoolUsagePath: {body: peerBody(0.6), at: stale, tried: stale}}
	d.server.RemotePool = pool
	// Handler copies the Server it is built from, so the turns below see the
	// peer only through a handler built after RemotePool is set.
	d.proxy = httptest.NewServer(d.server.Handler())
	t.Cleanup(d.proxy.Close)

	if usageRows(t, d.server); requests.Load() != 0 {
		t.Fatalf("usage-status made %d peer requests", requests.Load())
	}
	d.turn("pinned", opusModel, "held")
	if decision, ok := d.decision("held"); !ok || decision.Moment != "wall" {
		t.Fatalf("calibration: no decision at the wall: %+v", decision)
	}
	if requests.Load() != 0 {
		t.Fatalf("a turn at the wall made %d peer requests", requests.Load())
	}
	setAutoResetForTest(t, AutoResetOff, true)
	d.pass()
	if requests.Load() != 0 {
		t.Fatalf("a pass with the mode off made %d peer requests", requests.Load())
	}
	setAutoResetForTest(t, AutoResetShadow, true)
	d.pass()
	if requests.Load() != 1 {
		t.Fatalf("the pass made %d peer requests, want one", requests.Load())
	}
	wantNeed(t, "after the peer's fresh body", weekNeedOf(t, d.server), ResetNeedYes, false, "the 24-hour pressure is 1.50")
	d.pass()
	if requests.Load() != 1 {
		t.Fatalf("a pass on a fresh body made %d peer requests in all, want one", requests.Load())
	}
	fourMinutes := time.Now().Add(-4 * time.Minute)
	pool.admin.mu.Lock()
	pool.admin.entries[remotePoolUsagePath] = remotePoolAdminEntry{body: peerBody(2.4), at: fourMinutes, tried: fourMinutes}
	pool.admin.mu.Unlock()
	d.pass()
	if requests.Load() != 1 {
		t.Fatalf("a pass on a body 4 minutes old made %d peer requests in all, want one", requests.Load())
	}
	d.turn("new", opusModel, "")
	waitFor(t, "calibration: a new session's turn reads the peer, as a turn at the wall could", func() bool { return requests.Load() > 1 })
}

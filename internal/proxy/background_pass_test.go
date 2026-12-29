package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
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

// The daemon that looks after saved resets reads a box's page anew once that is ten minutes old, and nothing else that only looks
// does: neither the usage page nor a turn on a full account. Else two boxes that look at each other would ask in a circle.
func TestTheBackgroundPassReadsAStalePeerAndNothingElseDoes(t *testing.T) {
	setAutoResetForTest(t, AutoResetOff, true)
	d := newAutoResetClaude(t, map[string]*autoResetProfile{"full": {week: 60, turn: claudeWall("7d")}, "spare": {week: 40}})
	page := `[{"id":"box-account","provider":"claude","auth_mode":"oauth","normalized":{"fresh":true}}]`
	var asked atomic.Int32
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !answeredHealth(w, r) {
			asked.Add(1)
			_, _ = io.WriteString(w, page)
		}
	}))
	t.Cleanup(box.Close)
	pool := boxOf(config.Box{Address: box.URL})
	pool.shows(page, 10*time.Minute)
	d.server.PeerSet = boxes(pool)
	d.proxy = httptest.NewServer(d.server.Handler())
	t.Cleanup(d.proxy.Close)
	for _, c := range []struct {
		what  string
		does  func()
		asked int32
	}{
		{"somebody read the usage page", func() { usageRows(t, d.server) }, 0},
		{"a turn met a full account", func() { d.turn("pinned", opusModel, "full") }, 0},
		{"a pass with nothing to look after", d.pass, 0},
		{"a pass", func() { setAutoResetForTest(t, AutoResetShadow, true); d.pass() }, 1},
		{"a pass on a page that is not old yet", func() { pool.shows(page, resetPeerRefreshAge-time.Minute); d.pass() }, 1},
	} {
		if c.does(); asked.Load() != c.asked {
			t.Errorf("after %s the box had been asked %d times, want %d", c.what, asked.Load(), c.asked)
		}
	}
}

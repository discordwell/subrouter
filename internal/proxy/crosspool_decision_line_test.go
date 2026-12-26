package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The line PEER or LOCAL on the pool page names the account that the next new
// chat gets (PATCHES §31): the box's chip-5, or one of this machine's while
// chip-5 is full.
func TestPoolBoardSpillIsTheOneRanking(t *testing.T) {
	for _, full := range []bool{false, true} {
		box := e2eIncidentBox(t)
		if full {
			defer box.live(t, "chip-5")()
		}
		laptop := newE2ELaptop(t, e2eIncidentLocal(), box.newPool())
		rec := httptest.NewRecorder()
		laptop.server.handlePoolData(rec, loopbackRequest(http.MethodGet, "/_subrouter/pool.json", ""))
		var board struct{ Spill []map[string]any }
		if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil || len(board.Spill) != 1 {
			t.Fatalf("pool.json %.300s: %v; want one line, for Claude", rec.Body, err)
		}
		line, named := board.Spill[0], "local_best"
		if line["prefer_peer"] == true {
			named = "target_account"
		}
		if got := laptop.turn(t, "s1"); got.ServedBy != line[named] || (got.ServedBy == "chip-5") == full {
			t.Fatalf("chip-5 full: %v; the page says %v and %s served", full, line, got.ServedBy)
		}
	}
}

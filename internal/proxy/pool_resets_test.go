package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// PATCHES §91.2 on the board: every reset of this daemon's accounts and of
// its peer's is on their pool.json rows, compact. Every provider is a fake, and
// nothing is claimed or redeemed.

// poolRowsOf is pool.json as server serves it, by account.
func poolRowsOf(t *testing.T, server Server) map[string]poolRow {
	t.Helper()
	rec := httptest.NewRecorder()
	server.handlePoolData(rec, loopbackRequest(http.MethodGet, "/_subrouter/pool.json", ""))
	var board poolBoard
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &board) != nil {
		t.Fatalf("pool.json = %d: %s", rec.Code, rec.Body.String())
	}
	rows := map[string]poolRow{}
	for _, row := range board.Rows {
		rows[row.ID] = row
	}
	return rows
}

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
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

// 1 and 2. pool.json carries every saved reset of this daemon's accounts and of
// those its peer holds, under the names that the board page reads
// (pool_ui_page_test.mjs draws them from rows written by hand).
func TestThePoolBoardCarriesEveryResetOfThisDaemonAndItsPeer(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	box := newCreditDaemon(t, map[string]int{creditAccount: 3}, map[string][]map[string]any{creditAccount: threeCredits(base)})
	box.pass(base)
	laptop := newCreditDaemon(t, map[string]int{otherCreditAccount: 2},
		map[string][]map[string]any{otherCreditAccount: threeCredits(base)[2:]})
	laptop.pass(base)
	laptop.server.RemotePool = NewRemotePool(box.proxy.URL, "", "")

	rec := httptest.NewRecorder()
	laptop.server.handlePoolData(rec, loopbackRequest(http.MethodGet, "/_subrouter/pool.json", ""))
	var board struct {
		Rows []struct {
			ID     string
			Resets []map[string]any
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil {
		t.Fatalf("pool.json = %d: %v", rec.Code, err)
	}
	got := map[string][]map[string]any{}
	for _, row := range board.Rows {
		got[row.ID] = row.Resets
	}
	reset := func(days int) map[string]any {
		return map[string]any{"kind": "codex_rate_limits", "count": 1.0, "expires_at": base.AddDate(0, 0, days).Format(time.RFC3339), "expiry": "read"}
	}
	if want := map[string][]map[string]any{
		otherCreditAccount: {reset(5), reset(12)}, creditAccount: {reset(5), reset(12), reset(20)},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pool.json carries %v, want %v", got, want)
	}
}

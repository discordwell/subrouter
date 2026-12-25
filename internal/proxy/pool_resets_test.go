package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// PATCHES §91.2 on the board: every reset of this daemon's accounts and of
// its peer's is on their pool.json rows, compact. Every provider is a fake, and
// nothing is claimed or redeemed.

// servedPeer is a peer that answers its usage-status with body and nothing
// else.
func servedPeer(t *testing.T, body string) string {
	t.Helper()
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != remotePoolUsagePath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(peer.Close)
	return peer.URL
}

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

// E. A peer's list ranks nothing: the cross-pool ranking reads the same
// candidates from the peer's body with the list and without it.
func TestAPeersResetsListChangesNoRanking(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	box := newCreditDaemon(t, map[string]int{creditAccount: 3, otherCreditAccount: 1},
		map[string][]map[string]any{creditAccount: threeCredits(base), otherCreditAccount: threeCredits(base)[2:3]})
	box.setUsed(otherCreditAccount, 70)
	box.read(t)
	box.pass(base)
	rec := httptest.NewRecorder()
	box.server.handleUsageStatus(rec, loopbackRequest(http.MethodGet, remotePoolUsagePath, ""))
	withList := rec.Body.Bytes()
	if rows := usageStatusResets(t, withList); !strings.Contains(rows[creditAccount].resets, `"expiry":"read"`) {
		t.Fatalf("calibration: the box lists %s, want its read dates", rows[creditAccount].resets)
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(withList, &rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		delete(row, "resets")
	}
	without, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	peer := NewRemotePool("http://peer.invalid", "", "")
	ranked := func(body []byte) []crossPoolCandidate {
		candidates, _, ok := peer.decisionCandidates(AdminSnapshot{Body: body, At: base}, string(accounts.ProviderCodex), "", nil, nil, base)
		if !ok || len(candidates) != 2 {
			t.Fatalf("calibration: %d peer candidates (ok %v)", len(candidates), ok)
		}
		for i := range candidates {
			candidates[i].Peer = nil
			// The budget model reads the list, and the rules do not (§146.1).
			candidates[i].Score.Budget = nil
		}
		return candidates
	}
	if got, want := ranked(withList), ranked(without); !reflect.DeepEqual(got, want) {
		t.Fatalf("the peer's list changed its candidates:\n%+v\nwithout it\n%+v", got, want)
	}
}

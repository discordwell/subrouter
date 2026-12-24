package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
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

// PATCHES §34: a warm turn whose account's credential read got no answer is
// served by the peer for that one turn (errRefreshTransient), and the session
// keeps its account. The decision line used to carry an empty local --
// account "", local_known=false -- and no cause: on the laptop, 2026-09-28,
// warm turns on accounts measured at 0.51 and 0.56 went to chip-5 that way,
// and nothing in the log said a keychain read had run out its clock. The line
// now names the account whose refresh reached no verdict, as measured, and
// the refresh error; a request-path line says the same.
func TestATransientRefreshNamesTheAccountAndTheCauseOnTheDecisionLine(t *testing.T) {
	box := newContractBox(t, boxAccount{Score: crossPoolClaudeScore("acct-a", 0.6, 140*time.Hour)})
	laptop := newCrossPoolLaptop(t, []selectacct.Score{crossPoolClaudeScore("warm", 0.51, 100*time.Hour)}, box.pool)
	laptop.server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
		return account, fmt.Errorf("%w: read Claude credential from keychain: security find-generic-password did not answer within 5s (signal: killed)",
			agentclaude.ErrCredentialUnchecked)
	}
	if _, err := laptop.store.Put("claude", "s1", "warm", ""); err != nil {
		t.Fatal(err)
	}
	markIdle(laptop.active, "s1", 2*time.Minute)
	if status, servedBy := laptop.turn(t, "s1"); status != http.StatusOK || servedBy != "acct-a" {
		t.Fatalf("calibration: status %d served by %q; want the peer's acct-a for this one turn", status, servedBy)
	}
	if pin, _ := laptop.store.Get("claude", "s1"); pin.AccountID != "warm" {
		t.Fatalf("pin %q; a refresh with no verdict keeps the session's account", pin.AccountID)
	}
	var line map[string]any
	for _, d := range laptop.logLines("remote pool decision") {
		if reason, _ := d["reason"].(string); strings.HasPrefix(reason, "local cannot serve") {
			line = d
		}
	}
	if line == nil {
		t.Fatalf("no local-cannot-serve decision line: %v", laptop.logLines("remote pool decision"))
	}
	cause, _ := line["local_cause"].(string)
	if line["account"] != "warm" || line["local_known"] != true || line["local_headroom"] == float64(0) ||
		!strings.Contains(cause, "did not answer") {
		t.Fatalf("decision line account=%v local_known=%v local_headroom=%v local_cause=%q; want warm, measured, and the refresh error",
			line["account"], line["local_known"], line["local_headroom"], cause)
	}
	warned := false
	for _, w := range laptop.logLines("selected account refresh reached no verdict; this turn is not served on it") {
		if errText, _ := w["error"].(string); w["account"] == "warm" && w["session"] == "s1" && strings.Contains(errText, "did not answer") {
			warned = true
		}
	}
	if !warned {
		t.Fatal("the request path did not name the account and the refresh error")
	}
}

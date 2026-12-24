package proxy

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// The pool board's spill row runs the one ranking over every peer: it names
// the account a new session would be targeted at, reads eligibility off the
// peer's verdicts (the incident box's chip-5 at its cap is not offered), and
// reports the same clause and runner-up the decision line would.
func TestPoolBoardSpillIsTheOneRanking(t *testing.T) {
	t.Run("an eligible peer account outranks local", func(t *testing.T) {
		box := incidentBox(t, 0)
		laptop := newCrossPoolLaptop(t, incidentLocal(), box.pool)
		board := laptop.server.poolBoard(context.Background(), "", "")
		if len(board.Spill) != 1 {
			t.Fatalf("spill rows %+v; want one (claude)", board.Spill)
		}
		spill := board.Spill[0]
		if !spill.PreferPeer || spill.TargetAccount != "chip-5" || spill.TargetPeer != box.pool.name() {
			t.Fatalf("spill %+v; want chip-5 on %s targeted (burndown outranks the roomy local pool)", spill, box.pool.name())
		}
		if !strings.HasPrefix(spill.Reason, "peer outranks local") || spill.Clause == "" || spill.RunnerUp != spill.LocalBest || !spill.LocalKnown {
			t.Fatalf("spill %+v; want the peer-wins reason, the clause, the best local account as runner-up, measured", spill)
		}
	})
	t.Run("an account at its cap is not offered", func(t *testing.T) {
		box := incidentBox(t, 1)
		laptop := newCrossPoolLaptop(t, incidentLocal(), box.pool)
		board := laptop.server.poolBoard(context.Background(), "", "")
		if len(board.Spill) != 1 {
			t.Fatalf("spill rows %+v; want one (claude)", board.Spill)
		}
		if spill := board.Spill[0]; spill.PreferPeer || spill.TargetAccount != "" || spill.LocalBest == "" {
			t.Fatalf("spill %+v; nothing on the box is eligible by its own verdicts", spill)
		}
	})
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

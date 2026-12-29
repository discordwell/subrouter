package proxy

import (
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A main-thread turn on another pool model than its session's main model is
// placed as a cold session (PATCHES §114). Owner, 2026-11-28: "so when I
// change the model, it should trigger unlocking the account!" The provider's
// prompt cache is per model, so the move costs nothing a stay would not.
// The stories a-chat-changes-its-main-model and a-chat-asks-another-model-in-between hold it for the accounts of one machine.

// modelChangePeerAccount is an account of a box whose week is healthy, and has fable and opus of it left for the two models. What is
// there for a model is lost sooner where there is more of it.
func modelChangePeerAccount(id string, fable, opus float64) verdictPeerAccount {
	pool := func(left float64) selectacct.Score {
		score := crossPoolClaudeScore(id, left, 50*time.Hour)
		score.WeeklyResetAt = time.Now().Add(time.Duration((1.2 - left) * 100 * float64(time.Hour)))
		return score
	}
	score := crossPoolClaudeScore(id, 0.9, 50*time.Hour)
	score.ModelScores = map[string]selectacct.Score{selectacct.ModelKey(models.Fable): pool(fable), selectacct.ModelKey(models.Opus): pool(opus)}
	return verdictPeerAccount{Score: score, Pools: score.ModelScores}
}

// requireTurn posts one turn and asserts who served it.
func requireTurn(t *testing.T, front, model, agentID, wantServedBy, what string) {
	t.Helper()
	got := fablePinTurnAt(front, mainModelSession, model, agentID)
	if got.err != nil || got.status != http.StatusOK || got.servedBy != wantServedBy {
		t.Fatalf("%s: %+v; want served by %s", what, got, wantServedBy)
	}
}

// The daemon that starts anew has the main model from the chat's record, so the first change after that still moves a chat that may be warm.
func TestAModelChangeAfterARestartReleases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	start := func() (Server, string) {
		laptop := newCrossPoolLaptop(t, []selectacct.Score{subagentScore("fab", 0.9, 100), subagentScore("opu", 0, 30)}, nil)
		store, err := session.NewStore(path)
		if err != nil {
			t.Fatal(err)
		}
		laptop.server.Sessions, laptop.server.ActiveSessions = store, NewActiveSessions()
		return laptop.server, newProxyTestServer(t, laptop.server.Handler()).URL
	}
	_, front := start()
	requireTurn(t, front, "claude-fable-5", "", "fab", "the chat's first turn, Fable")
	server, front := start()
	if !server.sessionWarm("claude", mainModelSession) {
		t.Fatal("calibration: a chat that the restart has not seen reads cold, so it would move anyway")
	}
	requireTurn(t, front, "claude-opus-5-5", "", "opu", "the switch to Opus after a restart")
}

// A chat that a box has goes where Opus is served best, on that box or on another one, which then holds it alone. A subagent's turn on
// another model, and one of Haiku, move nothing.
func TestAHeldSessionMovesWithItsMainModel(t *testing.T) {
	fable, opus := modelChangePeerAccount("fab", 0.9, 0.3), modelChangePeerAccount("opu", 0.3, 0.9)
	for name, accountsOf := range map[string][][]verdictPeerAccount{"on its box": {{fable, opus}}, "to another box": {{fable}, {opus}}} {
		t.Run(name, func(t *testing.T) {
			var pools []*RemotePool
			for i, its := range accountsOf {
				pools = append(pools, named(fmt.Sprintf("box-%d", i), newVerdictPeer(t, accounts.ProviderClaude, its...).pool()))
			}
			from, to := pools[0], pools[len(pools)-1]
			// The laptop's own account cannot serve.
			laptop := newCrossPoolLaptop(t, opusPoolScores(0, 0, "loc"), nil)
			laptop.server.PeerSet, laptop.server.AdminToken = boxes(pools...), "admin"
			for _, box := range pools {
				box.usageForDecision(time.Now().Add(peerViewReadWait))
			}
			(&frontWait{}).on(&laptop.server)
			front := newProxyTestServer(t, laptop.server.Handler()).URL

			requireTurn(t, front, "claude-fable-5", "", "fab", "the chat's first turn, Fable")
			requireTurn(t, front, "claude-opus-5-5", fablePinAgentID, "opu", "a subagent's Opus turn")
			requireTurn(t, front, "claude-haiku-4-5-20251001", "", "fab", "a turn of Haiku")
			requireTurn(t, front, "claude-fable-5", "", "fab", "the main thread's next Fable turn")
			requireTurn(t, front, "claude-opus-5-5", "", "opu", "the main thread's switch to Opus")
			if account, held := holdAccount(to, mainModelSession); !held || account != "opu" {
				t.Errorf("%s holds it on %q (%v); want opu", to.name(), account, held)
			}
			if _, held := holdAccount(from, mainModelSession); held != (from == to) {
				t.Errorf("%s holds it: %v", from.name(), held)
			}
			rows := e2eSessionRowsFor(e2eSessionRows(t, laptop.server), "claude", mainModelSession)
			if len(rows) != 1 || rows[0]["served_peer"] != to.name() || rows[0]["served_account"] != "opu" || rows[0]["main_model"] != "claude-opus" {
				t.Errorf("/_subrouter/sessions rows %v; want served by opu on %s, main_model claude-opus", rows, to.name())
			}
		})
	}
}

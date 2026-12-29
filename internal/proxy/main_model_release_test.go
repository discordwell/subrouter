package proxy

import (
	"fmt"
	"log/slog"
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

// modelChangeScore is a Claude account with its week healthy, whose Fable and
// Opus pools have fable and opus of their week left: the Fable ranking and the
// Opus ranking can prefer different accounts.
func modelChangeScore(id string, fable, opus float64) selectacct.Score {
	score := crossPoolClaudeScore(id, 0.9, 50*time.Hour)
	score.ModelScores = map[string]selectacct.Score{
		selectacct.ModelKey(models.Fable): crossPoolClaudeScore(id, fable, 50*time.Hour),
		selectacct.ModelKey(models.Opus):  crossPoolClaudeScore(id, opus, 50*time.Hour),
	}
	return score
}

// modelChangePeerAccount is modelChangeScore as a peer publishes it.
func modelChangePeerAccount(id string, fable, opus float64) verdictPeerAccount {
	score := modelChangeScore(id, fable, opus)
	for key, pool := range score.ModelScores { // what is there for a model is lost sooner where there is more of it
		pool.WeeklyResetAt = time.Now().Add(time.Duration((1.2 - pool.Headroom) * 100 * float64(time.Hour)))
		score.ModelScores[key] = pool
	}
	return verdictPeerAccount{Score: score, Pools: score.ModelScores}
}

func releaseLines(t *testing.T, laptop *crossPoolLaptop) []map[string]any {
	t.Helper()
	return laptop.logLines(mainModelReleaseMessage)
}

// requireReleaseLine asserts the one release line and its fields; an empty
// want field must be absent.
func requireReleaseLine(t *testing.T, laptop *crossPoolLaptop, sessionID string, want map[string]string) {
	t.Helper()
	lines := releaseLines(t, laptop)
	if len(lines) != 1 {
		t.Fatalf("%d %q lines, want 1:\n%s", len(lines), mainModelReleaseMessage, laptop.logs.String())
	}
	line := lines[0]
	if line["level"] != "INFO" || line["agent"] != "claude" || line["session"] != sessionID {
		t.Fatalf("release line %v; want INFO for claude session %s", line, sessionID)
	}
	for field, value := range want {
		got, present := line[field]
		if value == "" && present {
			t.Fatalf("release line %v has %s=%v; want it absent", line, field, got)
		}
		if value != "" && got != value {
			t.Fatalf("release line %v: %s=%v, want %s", line, field, got, value)
		}
	}
}

func requireNoReleaseLine(t *testing.T, laptop *crossPoolLaptop) {
	t.Helper()
	if lines := releaseLines(t, laptop); len(lines) != 0 {
		t.Fatalf("released: %v", lines)
	}
}

// requireTurn posts one turn and asserts who served it.
func requireTurn(t *testing.T, front, sessionID, model, agentID, wantServedBy, what string) {
	t.Helper()
	got := fablePinTurnAt(front, sessionID, model, agentID)
	if got.err != nil || got.status != http.StatusOK || got.servedBy != wantServedBy {
		t.Fatalf("%s: %+v; want served by %s", what, got, wantServedBy)
	}
}

func requireSessionRow(t *testing.T, server Server, sessionID, wantAccount, wantModel string) {
	t.Helper()
	rows := e2eSessionRowsFor(e2eSessionRows(t, server), "claude", sessionID)
	if len(rows) != 1 || rows[0]["account_id"] != wantAccount || rows[0]["main_model"] != wantModel {
		t.Fatalf("/_subrouter/sessions rows %v; want account_id %q, main_model %q", rows, wantAccount, wantModel)
	}
}

// localModelChangeLaptop has two local accounts and no peer, its session
// store at path: fab leads the Fable ranking and opu the Opus ranking, unless
// sameLeader, when fab leads both.
func localModelChangeLaptop(t *testing.T, path string, sameLeader bool) (*crossPoolLaptop, string) {
	t.Helper()
	scores := []selectacct.Score{subagentScore("fab", 0.9, 100), subagentScore("opu", 0, 30)}
	if sameLeader {
		scores = []selectacct.Score{subagentScore("fab", 0.9, 30), subagentScore("opu", 0.3, 100)}
	}
	laptop := newCrossPoolLaptop(t, scores, nil)
	store, err := session.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	laptop.server.Sessions, laptop.store = store, store
	laptop.server.AdminToken = "admin"
	front := newProxyTestServer(t, laptop.server.Handler())
	// Calibration: a new session goes where each model's ranking says.
	requireTurn(t, front.URL, "calibrate-fable", "claude-fable-5", "", "fab", "calibration: a new Fable session")
	wantOpus := "opu"
	if sameLeader {
		wantOpus = "fab"
	}
	requireTurn(t, front.URL, "calibrate-opus", "claude-opus-5-5", "", wantOpus, "calibration: a new Opus session")
	return laptop, front.URL
}

// A warm session pinned to a local account moves, on its switch from Fable to
// Opus, to the account the Opus ranking prefers; the release line names both
// models and both accounts, and the operator's session row follows.
func TestAWarmLocalSessionMovesWhereTheNewMainModelIsBestServed(t *testing.T) {
	laptop, front := localModelChangeLaptop(t, filepath.Join(t.TempDir(), "sessions.json"), false)
	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the session's first turn, Fable")
	requireSessionRow(t, laptop.server, mainModelSession, "fab", "claude-fable")
	if !laptop.server.sessionWarm("claude", mainModelSession) {
		t.Fatal("calibration: the session is not warm after its turn")
	}

	requireTurn(t, front, mainModelSession, "claude-opus-5-5", "", "opu", "the main thread's switch to Opus")
	requireSessionRow(t, laptop.server, mainModelSession, "opu", "claude-opus")
	requireReleaseLine(t, laptop, mainModelSession, map[string]string{
		"from_model": "claude-fable", "to_model": "claude-opus", "from_account": "fab", "to_account": "opu",
		"from_peer": "", "to_peer": "",
	})
	moves := laptop.logLines("session moved to another account; upstream prompt cache is cold")
	if len(moves) == 0 || moves[0]["move_reason"] != string(accountMoveMainModel) || moves[0]["to_account"] != "opu" {
		t.Fatalf("move lines %v; want the first one to opu with move_reason %s", moves, accountMoveMainModel)
	}

	// The next Opus turn is no change: the session is warm on opu and stays.
	requireTurn(t, front, mainModelSession, "claude-opus-5-5", "", "opu", "the next Opus turn")
	if lines := releaseLines(t, laptop); len(lines) != 1 {
		t.Fatalf("%d release lines after a turn on the same model, want still 1", len(lines))
	}

	// Where the account that it is on is the best for the new model too, it stays, and the line says so.
	laptop, front = localModelChangeLaptop(t, filepath.Join(t.TempDir(), "sessions.json"), true)
	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the session's first turn, Fable")
	requireTurn(t, front, mainModelSession, "claude-opus-5-5", "", "fab", "the main thread's switch to Opus")
	requireSessionRow(t, laptop.server, mainModelSession, "fab", "claude-opus")
	requireReleaseLine(t, laptop, mainModelSession, map[string]string{"from_account": "fab", "to_account": "fab"})
}

// A subagent's turn on another model, and a Haiku turn on the main thread,
// leave the session on its account and its main model as it was.
func TestASubagentOrHaikuTurnOnAnotherModelMovesNothing(t *testing.T) {
	laptop, front := localModelChangeLaptop(t, filepath.Join(t.TempDir(), "sessions.json"), false)
	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the session's first turn, Fable")
	// The subagent is placed on its own, where Opus is best served (§115);
	// the session stays.
	requireTurn(t, front, mainModelSession, "claude-opus-5-5", fablePinAgentID, "opu", "a subagent's Opus turn")
	requireTurn(t, front, mainModelSession, "claude-haiku-4-5-20251001", "", "fab", "a main-thread Haiku turn")
	requireSessionRow(t, laptop.server, mainModelSession, "fab", "claude-fable")
	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the main thread's next Fable turn")
	requireNoReleaseLine(t, laptop)
}

// A restarted daemon reads the main model from the session's record, so the
// first change after a restart still releases a session the restart left
// possibly warm.
func TestAModelChangeAfterARestartReleases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	laptop, front := localModelChangeLaptop(t, path, false)
	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the session's first turn, Fable")

	restarted := *laptop
	store, err := session.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	restarted.server.Sessions, restarted.store = store, store
	restarted.server.ActiveSessions = NewActiveSessions()
	restarted.active = restarted.server.ActiveSessions
	restarted.logs = &syncBuffer{}
	restarted.server.Logger = slog.New(slog.NewJSONHandler(restarted.logs, nil))
	if !restarted.server.sessionWarm("claude", mainModelSession) {
		t.Fatal("calibration: a session the restart has not seen reads cold, so it would move anyway")
	}
	restartedFront := newProxyTestServer(t, restarted.server.Handler())
	requireTurn(t, restartedFront.URL, mainModelSession, "claude-opus-5-5", "", "opu", "the switch to Opus after a restart")
	requireReleaseLine(t, &restarted, mainModelSession, map[string]string{"from_account": "fab", "to_account": "opu"})
}

// heldModelChangeLaptop is a laptop whose own account cannot serve, with the
// given peers, their usage bodies read.
func heldModelChangeLaptop(t *testing.T, peers ...*RemotePool) *crossPoolLaptop {
	t.Helper()
	laptop := newCrossPoolLaptop(t, opusPoolScores(0, 0, "loc"), nil)
	laptop.server.PeerSet = boxes(peers...)
	laptop.server.AdminToken = "admin"
	for _, peer := range peers {
		peer.usageForDecision(time.Now().Add(peerViewReadWait))
	}
	return laptop
}

// The same for a chat that a box has: it goes where Opus is served best, on that box or on
// another one, which then holds it alone. A subagent's turn on another model moves nothing.
func TestAHeldSessionMovesWithItsMainModel(t *testing.T) {
	fable, opus := modelChangePeerAccount("fab", 0.9, 0.3), modelChangePeerAccount("opu", 0.3, 0.9)
	for name, accountsOf := range map[string][][]verdictPeerAccount{"on its box": {{fable, opus}}, "to another box": {{fable}, {opus}}} {
		t.Run(name, func(t *testing.T) {
			var peers []*verdictPeer
			var pools []*RemotePool
			for i, its := range accountsOf {
				peers = append(peers, newVerdictPeer(t, accounts.ProviderClaude, its...))
				pools = append(pools, named(fmt.Sprintf("box-%d", i), peers[i].pool()))
			}
			from, to := pools[0], pools[len(pools)-1]
			laptop := heldModelChangeLaptop(t, pools...)
			(&frontWait{}).on(&laptop.server)
			front := newProxyTestServer(t, laptop.server.Handler())

			requireTurn(t, front.URL, mainModelSession, "claude-fable-5", "", "fab", "the session's first turn, Fable")
			requireTurn(t, front.URL, mainModelSession, "claude-opus-5-5", fablePinAgentID, "opu", "a subagent's Opus turn")
			requireTurn(t, front.URL, mainModelSession, "claude-fable-5", "", "fab", "the main thread's next Fable turn")
			requireNoReleaseLine(t, laptop)
			requireTurn(t, front.URL, mainModelSession, "claude-opus-5-5", "", "opu", "the main thread's switch to Opus")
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
			requireReleaseLine(t, laptop, mainModelSession, map[string]string{"from_account": "fab", "from_peer": from.name(), "to_account": "opu", "to_peer": to.name()})
		})
	}
}

package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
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
		selectacct.ModelKey(agentclaude.FableFeature): crossPoolClaudeScore(id, fable, 50*time.Hour),
		selectacct.ModelKey(agentclaude.OpusFeature):  crossPoolClaudeScore(id, opus, 50*time.Hour),
	}
	return score
}

// modelChangePeerAccount is modelChangeScore as a peer publishes it.
func modelChangePeerAccount(id string, fable, opus float64) verdictPeerAccount {
	score := modelChangeScore(id, fable, opus)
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

func withReleaseOnModelChange(t *testing.T, on bool) {
	t.Helper()
	prev := ReleaseOnModelChange()
	SetReleaseOnModelChange(on)
	t.Cleanup(func() { SetReleaseOnModelChange(prev) })
}

// localModelChangeLaptop has two local accounts and no peer, its session
// store at path: fab leads the Fable ranking and opu the Opus ranking, unless
// sameLeader, when fab leads both.
func localModelChangeLaptop(t *testing.T, path string, sameLeader bool) (*crossPoolLaptop, string) {
	t.Helper()
	scores := []selectacct.Score{modelChangeScore("fab", 0.9, 0.3), modelChangeScore("opu", 0.3, 0.9)}
	if sameLeader {
		scores = []selectacct.Score{modelChangeScore("fab", 0.9, 0.9), modelChangeScore("opu", 0.3, 0.3)}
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
}

// When the new model's ranking picks the account the session is on, it stays,
// and the line says so.
func TestAModelChangeTheRankingAnswersWithTheSameAccountStays(t *testing.T) {
	laptop, front := localModelChangeLaptop(t, filepath.Join(t.TempDir(), "sessions.json"), true)
	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the session's first turn, Fable")
	requireTurn(t, front, mainModelSession, "claude-opus-5-5", "", "fab", "the main thread's switch to Opus")
	requireSessionRow(t, laptop.server, mainModelSession, "fab", "claude-opus")
	requireReleaseLine(t, laptop, mainModelSession, map[string]string{"from_account": "fab", "to_account": "fab"})
}

// With SUBROUTER_RELEASE_ON_MODEL_CHANGE=0 the warm session keeps its account,
// as before §114, and the main model is still recorded.
func TestWithTheReleaseOffAModelChangeKeepsTheAccount(t *testing.T) {
	withReleaseOnModelChange(t, false)
	laptop, front := localModelChangeLaptop(t, filepath.Join(t.TempDir(), "sessions.json"), false)
	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the session's first turn, Fable")
	requireTurn(t, front, mainModelSession, "claude-opus-5-5", "", "fab", "the main thread's switch to Opus, release off")
	requireSessionRow(t, laptop.server, mainModelSession, "fab", "claude-opus")
	requireNoReleaseLine(t, laptop)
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

// A session placed before §114 has no main model: its first turn after the
// deploy records the model and moves nothing, even on another model than it
// ran. The next change releases it.
func TestASessionWithNoMainModelRecordsItAndStays(t *testing.T) {
	laptop, front := localModelChangeLaptop(t, filepath.Join(t.TempDir(), "sessions.json"), false)
	if _, err := laptop.store.Put("claude", mainModelSession, "fab", ""); err != nil {
		t.Fatal(err)
	}
	markIdle(laptop.active, mainModelSession, 2*time.Minute)

	requireTurn(t, front, mainModelSession, "claude-opus-5-5", "", "fab", "the first turn after the deploy, Opus")
	requireSessionRow(t, laptop.server, mainModelSession, "fab", "claude-opus")
	requireNoReleaseLine(t, laptop)

	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the switch to Fable, which fab leads")
	requireReleaseLine(t, laptop, mainModelSession, map[string]string{"from_model": "claude-opus", "to_model": "claude-fable"})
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
	laptop.server.RemotePeers = peers
	laptop.server.AdminToken = "admin"
	for _, peer := range peers {
		peer.AdminGet(context.Background(), remotePoolUsagePath)
	}
	return laptop
}

func peerTargets(turns []verdictPeerTurn) []string {
	out := make([]string, len(turns))
	for i, turn := range turns {
		out[i] = turn.Target + "/" + turn.Model
	}
	return out
}

// A session held on a box account moves, on its switch from Fable to Opus, to
// the box account the Opus ranking prefers: the turn is targeted there and the
// hold follows. Without the release it stays on the held account.
func TestAHeldSessionMovesToAnotherAccountOnItsBox(t *testing.T) {
	for _, release := range []bool{true, false} {
		t.Run(map[bool]string{true: "release on", false: "release off"}[release], func(t *testing.T) {
			withReleaseOnModelChange(t, release)
			box := newVerdictPeer(t, accounts.ProviderClaude, modelChangePeerAccount("b-fab", 0.9, 0.3), modelChangePeerAccount("b-opu", 0.3, 0.9))
			pool := box.pool().WithName("box")
			laptop := heldModelChangeLaptop(t, pool)
			front := newProxyTestServer(t, laptop.server.Handler())

			requireTurn(t, front.URL, mainModelSession, "claude-fable-5", "", "b-fab", "the session's first turn, Fable")
			if account, held := holdAccount(pool, mainModelSession); !held || account != "b-fab" {
				t.Fatalf("calibration: hold %q (%v); want b-fab", account, held)
			}
			want := map[bool]string{true: "b-opu", false: "b-fab"}[release]
			requireTurn(t, front.URL, mainModelSession, "claude-opus-5-5", "", want, "the main thread's switch to Opus")
			turns := box.seen()
			if len(turns) != 2 || turns[1].Target != want || turns[1].Model != "claude-opus-5-5" {
				t.Fatalf("box turns %v; want the Opus turn targeted at %s", peerTargets(turns), want)
			}
			if account, held := holdAccount(pool, mainModelSession); !held || account != want {
				t.Fatalf("hold %q (%v); want %s", account, held, want)
			}
			if model, _ := laptop.server.sessionMainModel("claude", mainModelSession); model != "claude-opus" {
				t.Fatalf("main model %q, want claude-opus", model)
			}
			if !release {
				requireNoReleaseLine(t, laptop)
				return
			}
			requireReleaseLine(t, laptop, mainModelSession, map[string]string{
				"from_model": "claude-fable", "to_model": "claude-opus",
				"from_account": "b-fab", "from_peer": "box", "to_account": "b-opu", "to_peer": "box",
			})
		})
	}
}

// A session held on one box moves to an account on another box when that is
// where the Opus ranking leads; the hold on the first box ends.
func TestAHeldSessionMovesToAnotherBox(t *testing.T) {
	first := newVerdictPeer(t, accounts.ProviderClaude, modelChangePeerAccount("one-fab", 0.9, 0.3))
	second := newVerdictPeer(t, accounts.ProviderClaude, modelChangePeerAccount("two-opu", 0.3, 0.9))
	firstPool, secondPool := first.pool().WithName("box-one"), second.pool().WithName("box-two")
	laptop := heldModelChangeLaptop(t, firstPool, secondPool)
	front := newProxyTestServer(t, laptop.server.Handler())

	requireTurn(t, front.URL, mainModelSession, "claude-fable-5", "", "one-fab", "the session's first turn, Fable")
	requireTurn(t, front.URL, mainModelSession, "claude-opus-5-5", "", "two-opu", "the main thread's switch to Opus")
	if turns := second.seen(); len(turns) != 1 || turns[0].Target != "two-opu" {
		t.Fatalf("second box turns %v; want the Opus turn targeted at two-opu", peerTargets(turns))
	}
	if _, held := holdAccount(firstPool, mainModelSession); held {
		t.Fatal("the first box still holds the session")
	}
	if account, held := holdAccount(secondPool, mainModelSession); !held || account != "two-opu" {
		t.Fatalf("second box hold %q (%v); want two-opu", account, held)
	}
	rows := e2eSessionRowsFor(e2eSessionRows(t, laptop.server), "claude", mainModelSession)
	if len(rows) != 1 || rows[0]["served_peer"] != "box-two" || rows[0]["served_account"] != "two-opu" || rows[0]["main_model"] != "claude-opus" {
		t.Fatalf("/_subrouter/sessions rows %v; want served by two-opu on box-two, main_model claude-opus", rows)
	}
	requireReleaseLine(t, laptop, mainModelSession, map[string]string{
		"from_account": "one-fab", "from_peer": "box-one", "to_account": "two-opu", "to_peer": "box-two",
	})
}

// A held session keeps its hold and its main model through a subagent's turn
// on another model, and a held session with no record (alive at the deploy)
// stays on the held account.
func TestAHeldSessionStaysForASubagentTurnAndWhenItHasNoMainModel(t *testing.T) {
	t.Run("subagent", func(t *testing.T) {
		box := newVerdictPeer(t, accounts.ProviderClaude, modelChangePeerAccount("b-fab", 0.9, 0.3), modelChangePeerAccount("b-opu", 0.3, 0.9))
		pool := box.pool().WithName("box")
		laptop := heldModelChangeLaptop(t, pool)
		front := newProxyTestServer(t, laptop.server.Handler())
		requireTurn(t, front.URL, mainModelSession, "claude-fable-5", "", "b-fab", "the session's first turn, Fable")
		// The subagent is placed on its own, where Opus is best served
		// (§115); the session keeps its hold.
		requireTurn(t, front.URL, mainModelSession, "claude-opus-5-5", fablePinAgentID, "b-opu", "a subagent's Opus turn")
		if model, _ := laptop.server.sessionMainModel("claude", mainModelSession); model != "claude-fable" {
			t.Fatalf("main model %q, want claude-fable", model)
		}
		requireTurn(t, front.URL, mainModelSession, "claude-fable-5", "", "b-fab", "the main thread's next Fable turn")
		requireNoReleaseLine(t, laptop)
	})
	t.Run("no main model", func(t *testing.T) {
		box := newVerdictPeer(t, accounts.ProviderClaude, modelChangePeerAccount("b-fab", 0.9, 0.3), modelChangePeerAccount("b-opu", 0.3, 0.9))
		pool := box.pool().WithName("box")
		laptop := heldModelChangeLaptop(t, pool)
		holdOn(t, pool, mainModelSession, "b-fab")
		front := newProxyTestServer(t, laptop.server.Handler())
		requireTurn(t, front.URL, mainModelSession, "claude-opus-5-5", "", "b-fab", "the first turn after the deploy, Opus")
		if model, _ := laptop.server.sessionMainModel("claude", mainModelSession); model != "claude-opus" {
			t.Fatalf("main model %q, want claude-opus recorded", model)
		}
		requireNoReleaseLine(t, laptop)
	})
}

// A chat waiting for a box that was found down (PATCHES §67) is placed by its
// wait: a change of its main model does not release it on top of that.
func TestAChatWaitingForItsBoxIsPlacedByItsWaitOnAModelChange(t *testing.T) {
	laptop, front := localModelChangeLaptop(t, filepath.Join(t.TempDir(), "sessions.json"), false)
	requireTurn(t, front, mainModelSession, "claude-fable-5", "", "fab", "the session's first turn, Fable")
	if err := laptop.store.Wait("claude", mainModelSession, session.Waiting{Peer: "box", Account: "acct-x", Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	got := fablePinTurnAt(front, mainModelSession, "claude-opus-5-5", "")
	record, _ := laptop.store.Get("claude", mainModelSession)
	if got.err != nil || got.status != http.StatusOK || got.servedBy == "" || got.servedBy != record.AccountID || record.Refugee == nil {
		t.Fatalf("turn %+v, record %+v; want it served where its wait placed it, as a refugee", got, record)
	}
	requireNoReleaseLine(t, laptop)
}

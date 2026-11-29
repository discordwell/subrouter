package proxy

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A session's main model (PATCHES §114) is the pool model the client asked for
// on its last main-thread model turn. These tests read it where an operator
// does, in /_subrouter/sessions.

const mainModelSession = "main-model-session"

// mainModelTurnAt posts one Claude request of model to path on a running
// front, with extra headers, and returns its status.
func mainModelTurnAt(t *testing.T, url, path, sessionID, model string, extra http.Header) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+path, strings.NewReader(`{"model":"`+model+`","max_tokens":8,"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", sessionID)
	for name, values := range extra {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}

// sessionsMainModel is the session's main_model in /_subrouter/sessions, and
// whether the session has a row there at all.
func sessionsMainModel(t *testing.T, server Server, sessionID string) (string, bool) {
	t.Helper()
	rows := e2eSessionRowsFor(e2eSessionRows(t, server), "claude", sessionID)
	if len(rows) > 1 {
		t.Fatalf("/_subrouter/sessions has %d rows for %s: %v", len(rows), sessionID, rows)
	}
	if len(rows) == 0 {
		return "", false
	}
	model, _ := rows[0]["main_model"].(string)
	return model, true
}

func subagentHeaders() http.Header {
	return http.Header{"X-Claude-Code-Agent-Id": {fablePinAgentID}, "X-Claude-Code-Agent-Type": {"workflow-subagent"}}
}

// mainModelLaptop is a daemon with two healthy local accounts and an admin
// token, its session store at path.
func mainModelLaptop(t *testing.T, path string) *crossPoolLaptop {
	t.Helper()
	laptop := newCrossPoolLaptop(t, opusPoolScores(0.9, 0.9, "one", "two"), nil)
	store, err := session.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	laptop.server.Sessions, laptop.store = store, store
	laptop.server.AdminToken = "admin"
	return laptop
}

// A main-thread turn sets the main model, the client's model as its pool;
// nothing else does: a subagent's turn, a Haiku turn on the main thread, a
// side request, and the X-Subrouter-No-Retry canary.
func TestOnlyAMainThreadModelTurnSetsTheSessionsMainModel(t *testing.T) {
	laptop := mainModelLaptop(t, filepath.Join(t.TempDir(), "sessions.json"))
	front := newProxyTestServer(t, laptop.server.Handler())

	// Claude Code's first request is often a Haiku one: it records nothing.
	if status := mainModelTurnAt(t, front.URL, "/v1/messages", mainModelSession, "claude-haiku-4-5-20251001", nil); status != http.StatusOK {
		t.Fatalf("haiku turn status %d", status)
	}
	if model, _ := sessionsMainModel(t, laptop.server, mainModelSession); model != "" {
		t.Fatalf("a Haiku turn recorded main model %q", model)
	}

	steps := []struct {
		name, path, model string
		header            http.Header
		want              string
	}{
		{"main-thread fable", "/v1/messages", "claude-fable-5-2[1m]", nil, "claude-fable"},
		{"main-thread opus", "/v1/messages", "claude-opus-5-5", nil, "claude-opus"},
		{"subagent sonnet", "/v1/messages", "claude-sonnet-4-6", subagentHeaders(), "claude-opus"},
		{"subagent fable", "/v1/messages", "claude-fable-5", subagentHeaders(), "claude-opus"},
		{"main-thread haiku", "/v1/messages", "claude-haiku-4-5", nil, "claude-opus"},
		{"count_tokens", "/v1/messages/count_tokens", "claude-fable-5", nil, "claude-opus"},
		{"no-retry canary", "/v1/messages", "claude-fable-5", http.Header{subrouterNoRetryHeader: {"1"}}, "claude-opus"},
		{"main-thread sonnet", "/v1/messages", "claude-sonnet-4-6", nil, "claude-sonnet"},
	}
	for _, step := range steps {
		if status := mainModelTurnAt(t, front.URL, step.path, mainModelSession, step.model, step.header); status != http.StatusOK {
			t.Fatalf("%s: status %d", step.name, status)
		}
		model, listed := sessionsMainModel(t, laptop.server, mainModelSession)
		if !listed || model != step.want {
			t.Fatalf("after %s: main_model %q (listed %v), want %q", step.name, model, listed, step.want)
		}
		if got, recorded := laptop.server.sessionMainModel("claude", mainModelSession); !recorded || got != step.want {
			t.Fatalf("after %s: sessionMainModel = %q, %v; want %q", step.name, got, recorded, step.want)
		}
	}
}

// The main model is kept with the session's record, so a restarted daemon
// (or the next worker of a handover) reads it.
func TestTheMainModelOutlivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	laptop := mainModelLaptop(t, path)
	front := newProxyTestServer(t, laptop.server.Handler())
	if status := mainModelTurnAt(t, front.URL, "/v1/messages", mainModelSession, "claude-fable-5", nil); status != http.StatusOK {
		t.Fatalf("turn status %d", status)
	}

	restarted := mainModelLaptop(t, path).server
	if model, listed := sessionsMainModel(t, restarted, mainModelSession); !listed || model != "claude-fable" {
		t.Fatalf("after a restart: main_model %q (listed %v), want claude-fable", model, listed)
	}
	if model, recorded := restarted.sessionMainModel("claude", mainModelSession); !recorded || model != "claude-fable" {
		t.Fatalf("after a restart: sessionMainModel = %q, %v; want claude-fable", model, recorded)
	}
}

// The main model's record exists before selection places the session's
// first turn, and names no account: the decision line still calls the
// session new, not one whose account is gone.
func TestASessionsFirstTurnIsANewPlacementDespiteItsMainModelRecord(t *testing.T) {
	box := newVerdictPeer(t, accounts.ProviderClaude, verdictPeerAccount{Score: crossPoolClaudeScore("b1", 0.9, 50*time.Hour)})
	pool := box.pool().WithName("box")
	pool.AdminGet(context.Background(), remotePoolUsagePath)
	laptop := newCrossPoolLaptop(t, []selectacct.Score{crossPoolClaudeScore("one", 0.9, 50*time.Hour)}, pool)
	front := newProxyTestServer(t, laptop.server.Handler())
	if status := mainModelTurnAt(t, front.URL, "/v1/messages", mainModelSession, "claude-opus-5-5", nil); status != http.StatusOK {
		t.Fatalf("turn status %d", status)
	}
	decisions := laptop.logLines("remote pool decision")
	if len(decisions) != 1 || decisions[0]["session_state"] != "new" {
		t.Fatalf("decision lines %v; want one, session_state new", decisions)
	}
}

// A daemon with no account of its own keeps no pin for a session a box serves
// (PATCHES §49); its main model is recorded all the same, on a record that
// names no account, and the row still says the box serves it. The box got the
// turn targeted, so the origin decided: the box records no main model.
func TestAHeldSessionWithNoLocalPinHasItsMainModelRecorded(t *testing.T) {
	box := newE2EBox(t, map[string]string{"b1": e2eUsage(time.Now(), 5, 3*time.Hour, 10, 100*time.Hour)})
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)

	got, err := e2eDoBody(context.Background(), newProxyTestServer(t, laptop.server.Handler()).URL, mainModelSession,
		`{"model":"claude-opus-4-8","messages":[{"role":"user","content":"hi"}]}`, nil)
	if err != nil || got.Status != http.StatusOK || got.ServedBy != "b1" || got.Peer != "box" {
		t.Fatalf("calibration: %+v %v; want b1 on box", got, err)
	}
	if turns := box.seen(); len(turns) != 1 || turns[0].Target != "b1" {
		t.Fatalf("calibration: box turns %+v; want one targeted at b1", turns)
	}
	rows := e2eSessionRowsFor(e2eSessionRows(t, laptop.server), "claude", mainModelSession)
	if len(rows) != 1 || rows[0]["main_model"] != "claude-opus" || rows[0]["served_by"] != "remote" ||
		rows[0]["served_account"] != "b1" || rows[0]["account_id"] != "" {
		t.Fatalf("laptop rows %v; want one, main_model claude-opus, served by b1, no local account", rows)
	}
	if record, ok := box.store.Get("claude", mainModelSession); !ok || record.AccountID != "b1" || record.MainModel != "" {
		t.Fatalf("box record %+v (%v); want pinned to b1 with no main model", record, ok)
	}
}

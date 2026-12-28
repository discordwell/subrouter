package proxy

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/selectacct"
)

// A subagent's Fable turn in a session pinned to an account whose Fable meter
// is spent, but which still serves Opus, is served as Opus on that account.
// The session keeps its pin: no re-rank, no move. A main-thread Fable turn may
// still move the session to an account with Fable left. Owner, 2026-11-20:
// "Ideally, it doesn't switch. It just pins to Opus. The only thing that
// forces you to move to a Fable box is if you're switching the main model
// from Opus [to] Fable."
//
// Measured 2026-11-20 (session 5b3cd8a6): a subagent's Fable turn, held on
// the box account sixteen (Fable 100 % spent, week 73 %), was refused 409
// exhausted, the hold ended, the turn was re-ranked onto another box account
// with Fable left, and the main thread followed it there on a cold cache.

const (
	fablePinSession = "fable-pin-session"
	fablePinAgentID = "a7f3e9c2b1d04e5f"
)

// postFablePinTurn posts one Claude turn of model; a non-empty agentID marks it
// a subagent's, the two headers Claude Code sends on every subagent request
// and never on the main thread's.
func postFablePinTurn(t *testing.T, handler http.Handler, sessionID, model, agentID string) (int, string) {
	t.Helper()
	front := newProxyTestServer(t, handler)
	defer front.Close()
	got := fablePinTurnAt(front.URL, sessionID, model, agentID)
	if got.err != nil {
		t.Fatal(got.err)
	}
	return got.status, got.servedBy
}

type fablePinTurnResult struct {
	status   int
	servedBy string
	err      error
}

// fablePinTurnAt posts one turn to a running front; safe off the test
// goroutine.
func fablePinTurnAt(url, sessionID, model, agentID string) fablePinTurnResult {
	return subagentKindTurnAt(url, sessionID, model, agentID, "workflow-subagent")
}

// subagentKindTurnAt is fablePinTurnAt for a subagent of the named type.
func subagentKindTurnAt(url, sessionID, model, agentID, agentType string) fablePinTurnResult {
	req, err := http.NewRequest(http.MethodPost, url+"/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":8,"messages":[]}`))
	if err != nil {
		return fablePinTurnResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", sessionID)
	if agentID != "" {
		req.Header.Set("X-Claude-Code-Agent-Id", agentID)
		req.Header.Set("X-Claude-Code-Agent-Type", agentType)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return fablePinTurnResult{err: err}
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return fablePinTurnResult{status: response.StatusCode, servedBy: servedByOf(body)}
}

func fablePinLogLines(logs string, message string) []map[string]any {
	var out []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(logs))
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		var line map[string]any
		if json.Unmarshal(scanner.Bytes(), &line) == nil && line["msg"] == message {
			out = append(out, line)
		}
	}
	return out
}

const fablePinLogMessage = "claude subagent fable served as opus on pinned account"

func requireFablePinLog(t *testing.T, logs, path, remote, account string) {
	t.Helper()
	lines := fablePinLogLines(logs, fablePinLogMessage)
	if len(lines) != 1 {
		t.Fatalf("%d %q lines, want 1:\n%s", len(lines), fablePinLogMessage, logs)
	}
	line := lines[0]
	// A local pin names no peer: the field is absent.
	var wantRemote any = remote
	if remote == "" {
		wantRemote = nil
	}
	if line["level"] != "INFO" || line["path"] != path || line["session"] != fablePinSession ||
		line["agent_id"] != fablePinAgentID || line["remote"] != wantRemote || line["account"] != account {
		t.Fatalf("log line %v; want INFO, path=%s, session=%s, agent_id=%s, remote=%s, account=%s",
			line, path, fablePinSession, fablePinAgentID, remote, account)
	}
}

// fablePinLocalLaptop is a laptop whose session is pinned, warm, to its own
// account one: Fable spent, Opus healthy. two, when present, has Fable left.
func fablePinLocalLaptop(t *testing.T, peer *RemotePool, withTwo bool) (Server, *[]string, *syncBuffer) {
	t.Helper()
	server, served := opusCrossPoolLaptop(t, peer, 0, false)
	scores := opusPoolScores(0, 0.9, "one")
	if withTwo {
		scores = append(scores, opusPoolScores(0.9, 0.9, "two")...)
	} else {
		server.Accounts = server.Accounts[:1]
	}
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
	logs := &syncBuffer{}
	server.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	if _, err := server.Sessions.Put("claude", fablePinSession, "one", ""); err != nil {
		t.Fatal(err)
	}
	markIdle(server.ActiveSessions, fablePinSession, 2*time.Minute)
	return server, served, logs
}

// (d) The owner, 2026-11-20: "It just pins to Opus". The session is pinned,
// warm, to a local account whose Fable meter is spent and which still serves
// Opus: a subagent's Fable turn is served there as Opus, though another account
// has Fable left. A cold session, and a main-thread Fable turn, still move.
func TestASubagentFableTurnPinnedToAFableSpentLocalAccountIsServedThereAsOpus(t *testing.T) {
	for _, test := range []struct {
		name, agent string
		cold        bool
		served      string
	}{
		{"a subagent", fablePinAgentID, false, "one:" + claudeSubstituteOpusModel},
		{"a subagent of a cold session, which has no cache to keep", fablePinAgentID, true, "two:claude-fable-5"},
		{"the main thread", "", false, "two:claude-fable-5"},
	} {
		server, served, _ := fablePinLocalLaptop(t, nil, true)
		if test.cold {
			markIdle(server.ActiveSessions, fablePinSession, warmSessionIdleTTL+time.Minute)
		}
		status, _ := postFablePinTurn(t, server.Handler(), fablePinSession, "claude-fable-5", test.agent)
		pinned, _ := server.Sessions.Get("claude", fablePinSession)
		if status != http.StatusOK || len(*served) != 1 || (*served)[0] != test.served || !strings.HasPrefix(test.served, pinned.AccountID+":") {
			t.Errorf("%s: status %d, the provider saw %v, and the session is on %q; want %s", test.name, status, *served, pinned.AccountID, test.served)
		}
	}
}

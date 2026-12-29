package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const mainModelSession = "main-model-session"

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

// A chat's main model is the one of its own last turn, and decides where its cache is and whether a subagent gets a place of its own.
// Five things look like such a turn and are none.
// The tests of a chat that moves with its main model rest on this one for what is no main model.
func TestOnlyAMainThreadModelTurnSetsTheSessionsMainModel(t *testing.T) {
	laptop := newCrossPoolLaptop(t, opusPoolScores(0.9, 0.9, "one", "two"), nil)
	laptop.server.AdminToken = "admin"
	for _, step := range []struct {
		name, path, model string
		header            http.Header
		want              string
	}{
		{"its first turn, on Haiku, as Claude Code often begins", "/v1/messages", "claude-haiku-4-5-20251001", nil, ""},
		{"a turn on Fable", "/v1/messages", "claude-fable-5-2[1m]", nil, "claude-fable"},
		{"a turn on Opus", "/v1/messages", "claude-opus-5-5", nil, "claude-opus"},
		{"a subagent's", "/v1/messages", "claude-sonnet-4-6", subagentHeaders(), "claude-opus"},
		{"one on Haiku", "/v1/messages", "claude-haiku-4-5", nil, "claude-opus"},
		{"a count of tokens", "/v1/messages/count_tokens", "claude-fable-5", nil, "claude-opus"},
		{"a try that must not be repeated", "/v1/messages", "claude-fable-5", http.Header{subrouterNoRetryHeader: {"1"}}, "claude-opus"},
		{"a turn on Sonnet", "/v1/messages", "claude-sonnet-4-6", nil, "claude-sonnet"},
	} {
		r := requestFromHere(http.MethodPost, step.path, strings.NewReader(`{"model":"`+step.model+`","max_tokens":8,"messages":[]}`))
		r.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {mainModelSession}}
		for name, values := range step.header {
			r.Header[http.CanonicalHeaderKey(name)] = values
		}
		w := httptest.NewRecorder()
		laptop.server.Handler().ServeHTTP(w, r)
		if model, _ := sessionsMainModel(t, laptop.server, mainModelSession); w.Code != http.StatusOK || model != step.want {
			t.Errorf("after %s (%d) the main model is %q, want %q", step.name, w.Code, model, step.want)
		}
	}
}

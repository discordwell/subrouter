package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// opusMovePoolServer is opusPoolServer with the session pinned to
// one@example.com, whose Fable and Opus pools are both spent, so any Opus pick
// is two@example.com: a move, not a stay.
func opusMovePoolServer(t *testing.T, sessionID string) (Server, *session.Store) {
	t.Helper()
	server, store, _ := opusPoolServer(t, 0, 1.0)
	scores := opusPoolScores(0, 1.0, "one@example.com", "two@example.com")
	scores[0].ModelScores[selectacct.ModelKey(agentclaude.OpusFeature)] = selectacct.Score{
		AccountID: "one@example.com", Provider: accounts.ProviderClaude,
	}
	server.SchedulerRef.Set(selectacct.NewScheduler(scores))
	if _, err := store.Put("claude", sessionID, "one@example.com", ""); err != nil {
		t.Fatal(err)
	}
	return server, store
}

func pinnedAccount(t *testing.T, store *session.Store, sessionID string) string {
	t.Helper()
	assignment, ok := store.Get("claude", sessionID)
	if !ok {
		t.Fatalf("session %q has no pin", sessionID)
	}
	return assignment.AccountID
}

// An Opus account that refuses the substitution never served the turn, so the
// session stays where it was. The stage used to pin the session to its pick
// before sending, and a decline left it there.
func TestClaudeOpusSubstituteDeclineLeavesThePinWhereItWas(t *testing.T) {
	server, store := opusMovePoolServer(t, "session-opus-decline")
	server.Transport = &stubRoundTripper{responses: func(req *http.Request) *http.Response {
		if got := req.Header.Get("Authorization"); got != "Bearer tok-two" {
			t.Errorf("Authorization = %q, want the Opus pick two@example.com", got)
		}
		return opusRejected429()
	}}
	req := opusSubstituteRequest(t, `{"model":"claude-fable-5","max_tokens":8,"messages":[]}`)
	if _, ok := server.claudeOpusSubstituteResponse(req, "claude", "session-opus-decline", "", "one@example.com", "no_alternate_account"); ok {
		t.Fatal("a 429 from the Opus account must decline the substitution")
	}
	if got := pinnedAccount(t, store, "session-opus-decline"); got != "one@example.com" {
		t.Fatalf("pin = %q after a declined Opus substitution, want one@example.com (unchanged)", got)
	}
}

// The handler's own Opus stage (the Fable pool could not even start the
// request) re-runs selection on the Opus pool. That selection used to write the
// move at once; an Opus account that then refused left the session on it. Now
// the session moves when the Opus account answers.
func TestClaudeFableHandlerOpusSelectionDoesNotMoveThePinBeforeAnAnswer(t *testing.T) {
	for status, wantPin := range map[int]string{http.StatusTooManyRequests: "one@example.com", http.StatusOK: "two@example.com"} {
		rejected := map[int]http.Header{http.StatusTooManyRequests: {"Anthropic-Ratelimit-Unified-Status": {"rejected"}}}
		upstream := newOpusHandlerUpstream(t, status, rejected[status])
		server, store := opusMovePoolServer(t, "session-opus-select")
		server.ClaudeUpstream = mustParseURL(t, upstream.server.URL)

		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, opusHandlerRequest(t, "session-opus-select", `{"model":"claude-fable-5","max_tokens":8,"messages":[]}`))
		if recorder.Code != status {
			t.Fatalf("status = %d, want the Opus account's %d; body=%s", recorder.Code, status, recorder.Body.String())
		}
		if len(upstream.models) == 0 || upstream.models[0] != "claude-opus-5-6" {
			t.Fatalf("upstream models = %v, want the Opus substitution sent", upstream.models)
		}
		if got := pinnedAccount(t, store, "session-opus-select"); got != wantPin {
			t.Fatalf("pin = %q after the Opus account answered %d, want %s", got, status, wantPin)
		}
	}
}

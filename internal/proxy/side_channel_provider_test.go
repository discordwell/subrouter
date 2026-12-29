package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A turn is one by the pool that serves it and by its path, and not by what the client calls its agent. A lease's agent is always
// "pi", and any client may name its own. Judged by the name, none of their turns ever kept its account.
func TestAnAgentOfAnyNameKeepsItsAccount(t *testing.T) {
	server, _ := rolePoolServer(t, okUpstream(t))
	server.LocalProxyToken = ""
	handler := server.Handler()
	for _, agent := range []string{"codex", "opencode", "pi"} {
		r, w := requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5"}`)), httptest.NewRecorder()
		r.Header.Set("X-Subrouter-Agent", agent)
		r.Header.Set("X-Subrouter-Session", "chat")
		handler.ServeHTTP(w, r)
		if chat, ok := server.Sessions.Get(agent, "chat"); w.Code != http.StatusOK || !ok || chat.AccountID != w.Header().Get(subrouterAccountHeader) {
			t.Errorf("%s: answered %d by %q, and the chat is on %q", agent, w.Code, w.Header().Get(subrouterAccountHeader), chat.AccountID)
		}
	}
}

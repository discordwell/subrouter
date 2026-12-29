package proxy

import (
	"net/http"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

func deleteTestServer(t *testing.T) (admin http.Handler, public http.Handler, store agentclaude.Store) {
	t.Helper()
	store = agentclaude.Store{Dir: t.TempDir()}
	if _, err := store.CreateProfile("seven-alpha"); err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, nil)
	ref.claudeStore = store
	server := Server{AccountRef: ref, AdminToken: "admin-secret",
		LocalProxyToken: "proxy-secret", AccountImportToken: "import-secret"}
	// PublicHandler is a DIFFERENT mux from Handler. Asserting the public gate
	// against Handler() would pass no matter what the public listener does.
	return server.Handler(), server.PublicHandler(), store
}

// The proxy token is held by every pooled caller and reaches this path on the
// public listener. It must never be able to destroy an account.
func TestPublicListenerCannotDeleteAccounts(t *testing.T) {
	_, public, store := deleteTestServer(t)
	code := serveCode(public, http.MethodDelete, "/_subrouter/accounts?account=seven-alpha&confirm=seven-alpha", "203.0.113.7:5555", bearer("proxy-secret"))
	if _, ok := store.FindProfile("seven-alpha"); code == http.StatusOK || !ok {
		t.Fatalf("the proxy token's DELETE on the public listener = %d, and the account is still there: %v", code, ok)
	}
}

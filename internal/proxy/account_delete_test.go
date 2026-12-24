package proxy

import (
	"net/http"
	"net/http/httptest"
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

// The narrow key manages pool MEMBERSHIP: it can add (account-import) and now
// remove, but it still cannot enumerate accounts, and no route anywhere returns
// a credential. So a duplicate account is fixed by deleting the box's copy --
// there is no path that moves the secret back off the box.
func TestAccountImportTokenCanDeleteButNotEnumerate(t *testing.T) {
	admin, _, store := deleteTestServer(t)

	del := httptest.NewRequest(http.MethodDelete,
		"/_subrouter/accounts?account=seven-alpha&confirm=seven-alpha", nil)
	del.RemoteAddr = "100.64.0.20:4321"
	del.Header.Set("Authorization", "Bearer import-secret")
	delRec := httptest.NewRecorder()
	admin.ServeHTTP(delRec, del)
	if delRec.Code != http.StatusOK {
		t.Fatalf("import token delete = %d, want 200 (%s)", delRec.Code, delRec.Body.String())
	}
	if _, ok := store.FindProfile("seven-alpha"); ok {
		t.Fatal("profile survived a 200 delete")
	}

	// Reading the pool stays admin-only: the listing carries every account's
	// identity and spend.
	get := httptest.NewRequest(http.MethodGet, "/_subrouter/accounts", nil)
	get.RemoteAddr = "100.64.0.20:4321"
	get.Header.Set("Authorization", "Bearer import-secret")
	getRec := httptest.NewRecorder()
	admin.ServeHTTP(getRec, get)
	if getRec.Code != http.StatusUnauthorized {
		t.Fatalf("import token enumerated accounts with status %d", getRec.Code)
	}
}

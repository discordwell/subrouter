package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/tailnet"
)

type stubTailnetAuth struct {
	identity tailnet.Identity
	allow    bool
	seen     string
}

func (s *stubTailnetAuth) Authorize(_ context.Context, remoteAddr string) (tailnet.Identity, bool) {
	s.seen = remoteAddr
	return s.identity, s.allow
}

func tailnetTestServer(t *testing.T, auth TailnetAuthorizer) Server {
	t.Helper()
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	return Server{AccountRef: ref, TailnetAuth: auth}
}

func tailnetRequest(method, path string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = "100.82.214.112:52344"
	return req
}

// The whole point of the mode: no token anywhere, and a tailnet peer still gets
// in, on both the admin and the account-import surfaces.
func TestTailnetIdentityAuthorizesWithoutAnyToken(t *testing.T) {
	auth := &stubTailnetAuth{identity: tailnet.Identity{LoginName: "lawrence@manaflow.ai"}, allow: true}
	handler := tailnetTestServer(t, auth).Handler()

	for _, path := range []string{"/_subrouter/accounts", "/_subrouter/account-import"} {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, tailnetRequest(http.MethodGet, path))
		if resp.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200: %s", path, resp.Code, resp.Body.String())
		}
		// A page that is open on that peer has its identity too, and until 2026-12-28 it could write a login.
		page := tailnetRequest(http.MethodGet, path)
		page.Header.Set("Origin", "https://page.example")
		resp = httptest.NewRecorder()
		if handler.ServeHTTP(resp, page); resp.Code != http.StatusForbidden {
			t.Errorf("%s to a web page status = %d, want 403", path, resp.Code)
		}
	}
	if auth.seen != "100.82.214.112:52344" {
		t.Fatalf("authorizer saw %q, want the peer address", auth.seen)
	}
}

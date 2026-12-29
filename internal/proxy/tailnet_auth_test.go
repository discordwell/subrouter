package proxy

import (
	"context"
	"encoding/json"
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

func TestNonTailnetPeerStillDeniedWithoutToken(t *testing.T) {
	handler := tailnetTestServer(t, &stubTailnetAuth{allow: false}).Handler()

	for _, path := range []string{"/_subrouter/accounts", "/_subrouter/account-import"} {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, tailnetRequest(http.MethodGet, path))
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("%s status = %d, want 401", path, resp.Code)
		}
	}
}

// Tailnet auth adds a way in; it must not disable the token path a mixed
// deployment may still rely on.
func TestConfiguredTokenStillWorksAlongsideTailnetAuth(t *testing.T) {
	server := tailnetTestServer(t, &stubTailnetAuth{allow: false})
	server.AdminToken = "admin-secret"
	handler := server.Handler()

	req := tailnetRequest(http.MethodGet, "/_subrouter/accounts")
	req.Header.Set("Authorization", "Bearer admin-secret")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a valid admin token", resp.Code)
	}
}

// sr reads account_import before it uploads a login: a daemon that lets its
// tailnet in without a token takes one.
func TestHealthReportsTailnetAuthMode(t *testing.T) {
	resp := httptest.NewRecorder()
	tailnetTestServer(t, &stubTailnetAuth{allow: true}).Handler().ServeHTTP(resp, tailnetRequest(http.MethodGet, "/_subrouter/health"))
	var health map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &health); err != nil || health["auth"] != "tailnet" || health["account_import"] != AccountImportEnabled {
		t.Fatalf("health says %s: %v", resp.Body, err)
	}
}

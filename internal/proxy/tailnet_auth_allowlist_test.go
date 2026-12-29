package proxy

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/tailnet"
)

// Tailscale knows each machine that can reach this one. With nobody named in tailscale_access that would make each of them an
// administrator, so it makes none one. And a page that is open on a machine that is named comes as that machine: until 2026-12-28 it could
// write a login.
func TestTailnetAuthRefusesEmptyAllowlist(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the made-up tailscale is a shell script")
	}
	cli := filepath.Join(t.TempDir(), "tailscale")
	const says = `{"Node":{"Name":"peer.example.ts.net.","Tags":null},"UserProfile":{"LoginName":"peer@example.com"}}`
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho '"+says+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	resolver, err := tailnet.NewResolver(cli)
	if err != nil {
		t.Fatal(err)
	}
	resolver.Timeout = 30 * time.Second // of a script on a busy machine, and not of a tailscaled
	for want, users := range map[int][]string{http.StatusOK: {"peer@example.com"}, http.StatusUnauthorized: nil} {
		server := Server{Sessions: newSessionStore(t), AdminToken: "admin-token", TailnetAuth: &tailnet.Authorizer{Resolver: resolver, Users: users}}
		if got := roleRequest(server.Handler(), http.MethodGet, "/_subrouter/sessions", tailnetRemote, nil).Code; got != want {
			t.Errorf("with %q named, another machine's command is answered %d, want %d", users, got, want)
		}
		page := map[string]string{"Origin": "https://page.example"}
		if got := roleRequest(server.Handler(), http.MethodPost, "/_subrouter/account-import", tailnetRemote, page).Code; got/100 != 4 || got == http.StatusBadRequest {
			t.Errorf("with %q named, a page on another machine that brings a login is answered %d", users, got)
		}
	}
}

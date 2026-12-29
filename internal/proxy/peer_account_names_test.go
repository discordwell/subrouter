package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/discordwell/subrouter/internal/config"
)

// Tab names a peer's accounts (PATCHES §136) from the body that the peer link
// last read, and asks no peer, not even one that was never read. A Codex account
// is named by its login email or label, never by a stored key (§87), and an API
// key is not named. A field that a box of another build writes in another way costs no account.
func TestPeerAccountNamesStartNoPeerRead(t *testing.T) {
	const body = `[
	  {"id":"work","provider":"claude","auth_mode":"oauth","label":"work","login_ends_at":17,"session_burn":"fast"},
	  {"id":"codex-owner-0123456789abcdef","provider":"codex","auth_mode":"oauth","label":"alice@example.com [plus]","email":"codex-owner-0123456789abcdef"},
	  {"id":"bob@example.com#1111aaaa","provider":"codex","auth_mode":"oauth","label":"bob@example.com [workspace 1111aaaa]","email":"bob@example.com#1111aaaa"},
	  {"id":"codex-owner-fedcba9876543210","provider":"codex","auth_mode":"oauth","label":"codex-owner-fedcba9876543210","email":"codex-owner-fedcba9876543210"},
	  {"id":"apikey:team","provider":"codex","auth_mode":"api_key","label":"apikey:team"}
	]`
	peer := httptest.NewServer(asDaemon(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("a box is asked for %s", r.URL) })))
	defer peer.Close()
	box, unread := boxOf(config.Box{Name: "box", Address: peer.URL, Token: "peer-token"}), boxOf(config.Box{Name: "box2", Address: peer.URL, Token: "peer-token"})
	box.shows(body, 0)
	page := httptest.NewRecorder()
	peerViewServer(t, box, unread).Handler().ServeHTTP(page, loopbackRequest(http.MethodGet, PeerAccountNamesPath, ""))
	var got []PeerAccountName
	_ = json.Unmarshal(page.Body.Bytes(), &got)
	want := []PeerAccountName{
		{Peer: "box", Provider: "claude", Name: "work"},
		{Peer: "box", Provider: "codex", Name: "alice@example.com"},
		{Peer: "box", Provider: "codex", Name: "bob@example.com"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the names are %s, want %+v", page.Body, want)
	}
}

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/discordwell/subrouter/internal/config"
)

// PATCHES §136: /_subrouter/peers/account-names hands tab completion the
// names this daemon's peers hold, from the usage bodies its peer link already
// read, and starts no read of a peer.

// countingPeer is a peer daemon that answers usage-status with body and
// counts every request it gets but a front's looks (asDaemon).
func countingPeer(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	peer := httptest.NewServer(asDaemon(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})))
	t.Cleanup(peer.Close)
	return peer, &hits
}

func readPeerAccountNames(t *testing.T, server Server) []PeerAccountName {
	t.Helper()
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, loopbackRequest(http.MethodGet, PeerAccountNamesPath, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var names []PeerAccountName
	if err := json.Unmarshal(rec.Body.Bytes(), &names); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return names
}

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
	read, readHits := countingPeer(t, body)
	unread, unreadHits := countingPeer(t, `[]`)
	box := boxOf(config.Box{Name: "box", Address: read.URL, Token: "peer-token"})
	box.shows(body, 0)
	got := readPeerAccountNames(t, peerViewServer(t, box, boxOf(config.Box{Name: "box2", Address: unread.URL, Token: "peer-token"})))
	want := []PeerAccountName{
		{Peer: "box", Provider: "claude", Name: "work"},
		{Peer: "box", Provider: "codex", Name: "alice@example.com"},
		{Peer: "box", Provider: "codex", Name: "bob@example.com"},
	}
	if !reflect.DeepEqual(got, want) || readHits.Load()+unreadHits.Load() != 0 {
		t.Fatalf("names %+v, want %+v; and %d and %d questions to the peers, want none", got, want, readHits.Load(), unreadHits.Load())
	}
}

// The route answers this machine only (PATCHES §32). That the public listener
// has none of the private routes is TestPublicAdminMountsOnlyTheMarkedRoutes.
func TestPeerAccountNamesAreLoopbackOnlyAndPrivate(t *testing.T) {
	if got := roleRequest(peerViewServer(t).Handler(), http.MethodGet, PeerAccountNamesPath, tailnetRemote, bearer("admin-token")).Code; got != http.StatusForbidden {
		t.Fatalf("a tailnet caller with the admin token got %d, want 403", got)
	}
}

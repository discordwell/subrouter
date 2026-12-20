package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

// PATCHES §136: /_subrouter/peers/account-names hands tab completion the
// names this daemon's peers hold, from the usage bodies its peer link already
// read, and starts no read of a peer.

// countingPeer is a peer daemon that answers usage-status with body and
// counts every request it gets.
func countingPeer(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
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

// The names come from the body the peer link last read, and the route sends
// the peer nothing, not even for a peer whose body is stale or absent. A
// Codex account is named by its login email or label, never by a stored key
// (PATCHES §87), and an API key is not named.
func TestPeerAccountNamesStartNoPeerRead(t *testing.T) {
	const body = `[
	  {"id":"work","provider":"claude","auth_mode":"oauth","label":"work"},
	  {"id":"codex-owner-0123456789abcdef","provider":"codex","auth_mode":"oauth","label":"alice@example.com [plus]","email":"codex-owner-0123456789abcdef"},
	  {"id":"bob@example.com#1111aaaa","provider":"codex","auth_mode":"oauth","label":"bob@example.com [workspace 1111aaaa]","email":"bob@example.com#1111aaaa"},
	  {"id":"carol@example.com","provider":"codex","auth_mode":"oauth","label":"carol@example.com","email":"carol@example.com"},
	  {"id":"codex-owner-fedcba9876543210","provider":"codex","auth_mode":"oauth","label":"codex-owner-fedcba9876543210","email":"codex-owner-fedcba9876543210"},
	  {"id":"apikey:team","provider":"codex","auth_mode":"api_key","label":"apikey:team"}
	]`
	held, heldHits := countingPeer(t, body)
	empty, emptyHits := countingPeer(t, `[]`)
	heldPool := NewRemotePool(held.URL, "peer-token", "").WithName("box")
	emptyPool := NewRemotePool(empty.URL, "peer-token", "").WithName("box2")
	// What an earlier read left in box's cache, now long past its TTL; box2
	// was never read.
	heldPool.admin.store(remotePoolUsagePath, []byte(body), nil)
	heldPool.admin.mu.Lock()
	entry := heldPool.admin.entries[remotePoolUsagePath]
	entry.at = entry.at.Add(-10 * remotePoolAdminTTL)
	entry.tried = entry.at
	heldPool.admin.entries[remotePoolUsagePath] = entry
	heldPool.admin.mu.Unlock()
	server := peerViewServer(t, heldPool, emptyPool)

	got := readPeerAccountNames(t, server)
	want := []PeerAccountName{
		{Peer: "box", Provider: "claude", Name: "work"},
		{Peer: "box", Provider: "codex", Name: "alice@example.com"},
		{Peer: "box", Provider: "codex", Name: "bob@example.com"},
		{Peer: "box", Provider: "codex", Name: "carol@example.com"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("names = %+v\nwant %+v", got, want)
	}
	if heldHits.Load() != 0 || emptyHits.Load() != 0 {
		t.Fatalf("the route read a peer: box %d times, box2 %d times", heldHits.Load(), emptyHits.Load())
	}

	// Calibration: the usage view of the same peers does read them, so the
	// counts above could have seen a read.
	readPeerView(t, server)
	if heldHits.Load() == 0 || emptyHits.Load() == 0 {
		t.Fatalf("fixture: the usage view read box %d and box2 %d times; the doubles count nothing", heldHits.Load(), emptyHits.Load())
	}
}

// The route answers this machine only, on the private listener, and only a
// GET, as the usage view does (PATCHES §32).
func TestPeerAccountNamesAreLoopbackOnlyAndPrivate(t *testing.T) {
	peer, _ := countingPeer(t, `[]`)
	server := peerViewServer(t, NewRemotePool(peer.URL, "peer-token", "").WithName("box"))

	req := httptest.NewRequest(http.MethodGet, PeerAccountNamesPath, nil)
	req.RemoteAddr = "100.64.10.6:41000"
	req.Header.Set("Authorization", "Bearer admin-token")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a tailnet caller with the admin token got %d, want 403", rec.Code)
	}

	for _, remote := range []string{"127.0.0.1:5555", "203.0.113.9:5555"} {
		req := httptest.NewRequest(http.MethodGet, PeerAccountNamesPath, nil)
		req.RemoteAddr = remote
		req.Header.Set("Authorization", "Bearer admin-token")
		rec := httptest.NewRecorder()
		server.PublicHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("the public listener answered %s with %d, want 404", remote, rec.Code)
		}
	}

	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, loopbackRequest(http.MethodPost, PeerAccountNamesPath, ""))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d, want 405", rec.Code)
	}
}

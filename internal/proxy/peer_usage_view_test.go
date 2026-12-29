package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// PATCHES §32: /_subrouter/peers/usage-status hands `sr status` every peer's
// usage body as this daemon's peer link last read it.

// usagePeer is a peer daemon answering usage-status with body.
func usagePeer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != remotePoolUsagePath {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer peer-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(peer.Close)
	return peer
}

func peerViewServer(t *testing.T, peers ...*RemotePool) Server {
	t.Helper()
	server := testServer(t)
	server.PeerSet = boxes(peers...)
	return server
}

// readPeerView GETs the route through the private handler as the local CLI
// does: loopback, naming this machine, no credential.
func readPeerView(t *testing.T, server Server) PeersUsageStatus {
	t.Helper()
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, loopbackRequest(http.MethodGet, PeersUsageStatusPath, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var view PeersUsageStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return view
}

func sameJSON(t *testing.T, got, want []byte) bool {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("decode %s: %v", got, err)
	}
	if err := json.Unmarshal(want, &b); err != nil {
		t.Fatalf("decode %s: %v", want, err)
	}
	return reflect.DeepEqual(a, b)
}

// Every configured peer (P7), each with its body passed through untouched.
func TestPeersUsageStatusReturnsEveryPeerVerbatim(t *testing.T) {
	bodyA := `[{"id":"box-codex","provider":"codex","auth_mode":"oauth","auth_valid":true,
	  "windows":[{"Name":"primary","UsedPercent":10,"LimitWindowSeconds":604800,"ResetAfterSeconds":500000}],
	  "normalized":{"headroom":0.9,"short_headroom":0.9,"fresh":true,"new_session":{"eligible":true,"reason":"eligible"}}}]`
	bodyB := `[{"id":"two-claude","provider":"claude","auth_mode":"oauth","auth_valid":true,"label":"two"}]`
	a, b := usagePeer(t, bodyA), usagePeer(t, bodyB)
	server := peerViewServer(t,
		boxOf(config.Box{Name: "boxa", Address: a.URL, Token: "peer-token"}),
		boxOf(config.Box{Name: "boxb", Address: b.URL, Token: "peer-token"}),
	)

	before := time.Now().Add(-time.Second)
	view := readPeerView(t, server)
	if len(view.Peers) != 2 {
		t.Fatalf("peers = %+v, want both configured peers", view.Peers)
	}
	for i, want := range []struct {
		name, url, body string
	}{
		{"boxa", a.URL, bodyA},
		{"boxb", b.URL, bodyB},
	} {
		got := view.Peers[i]
		if got.Name != want.name || got.URL != want.url {
			t.Errorf("peer %d = %s at %s, want %s at %s", i, got.Name, got.URL, want.name, want.url)
		}
		if !got.Reachable || got.Error != "" {
			t.Errorf("peer %s: reachable=%v error=%q, want a live read", got.Name, got.Reachable, got.Error)
		}
		if at, err := time.Parse(time.RFC3339, got.AsOf); err != nil || at.Before(before.Truncate(time.Second)) {
			t.Errorf("peer %s: as_of = %q, want when it was just read", got.Name, got.AsOf)
		}
		if !sameJSON(t, got.Accounts, []byte(want.body)) {
			t.Errorf("peer %s: accounts = %s, want the peer's body %s", got.Name, got.Accounts, want.body)
		}
	}
}

// The token figures are most of a peer's page, so only somebody who looks for them
// (?detail=1) gets them. All else that such a look shows is what a plain one shows,
// also when the peer is slow or fails to give them: the owner reads there what is
// left now, and whether the peer answers.
func TestALookForTokenFiguresIsAPlainOneWithTokenFigures(t *testing.T) {
	const well, fails, hangs = "answers", "fails", "hangs"
	type row struct {
		Used       int
		Tokenomics *struct{}
	}
	for _, at := range []struct {
		plain, detailed   string
		reachable, tokens bool
	}{
		{well, well, true, true},
		{well, hangs, true, false},
		{well, fails, true, false},
		{fails, well, false, false},
	} {
		over := make(chan struct{})
		box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			does, tokens := at.plain, ""
			if r.URL.Query().Get("detail") != "" {
				does, tokens = at.detailed, `,"tokenomics":{}`
			}
			switch does {
			case hangs:
				<-over
			case fails:
				w.WriteHeader(http.StatusBadGateway)
			default:
				fmt.Fprintf(w, `[{"id":"a1","used":10%s}]`, tokens)
			}
		}))
		pool := boxOf(config.Box{Name: "box", Address: box.URL, Token: "peer-token"})
		pool.admin.entries = map[string]remotePoolAdminEntry{remotePoolUsagePath: {body: []byte(`[{"id":"a1","used":5}]`), at: time.Now().Add(-time.Hour)}}
		handler := peerViewServer(t, pool).Handler()
		look := func(query string) (PeerUsageView, row) {
			t.Helper()
			ctx, leave := context.WithTimeout(t.Context(), time.Second/2) // who looks at a box that hangs leaves
			defer leave()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, loopbackRequest(http.MethodGet, PeersUsageStatusPath+query, "").WithContext(ctx))
			var page PeersUsageStatus
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Peers) != 1 {
				t.Fatalf("status %d: %v in %s", rec.Code, err, rec.Body.String())
			}
			view, rows := page.Peers[0], []row{}
			if err := json.Unmarshal(view.Accounts, &rows); err != nil || len(rows) != 1 {
				t.Fatalf("%v in %s", err, view.Accounts)
			}
			view.Accounts = nil
			return view, rows[0]
		}
		got, its := look("?detail=1")
		want, plainly := look("")
		if !reflect.DeepEqual(got, want) || got.Reachable != at.reachable || its.Used != plainly.Used {
			t.Errorf("the peer %s, and for its token figures it %s: %+v with %d used, and a plain look has %+v with %d",
				at.plain, at.detailed, got, its.Used, want, plainly.Used)
		}
		if (its.Tokenomics != nil) != at.tokens || plainly.Tokenomics != nil {
			t.Errorf("the peer %s, and for its token figures it %s: a look for them has them: %v, and a plain one: %v",
				at.plain, at.detailed, its.Tokenomics != nil, plainly.Tokenomics != nil)
		}
		close(over)
		box.Close()
	}
}

// A box reads its providers anew when somebody asks half a minute after the last time,
// and one that is slow keeps that reader waiting. A look for token figures never is
// that reader.
func TestABoxGivesItsTokenFiguresWhileItsProviderIsSilent(t *testing.T) {
	box := newE2EBox(t, map[string]string{"a1": e2eUsage(time.Now(), 5, 3*time.Hour, 10, 90*time.Hour)})
	box.server.TokenUsage, _ = newTestTokenUsageRecorder("")
	ref, silent := box.server.AccountRef, make(chan struct{})
	provider := ref.client.Transport
	ref.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-silent:
			<-r.Context().Done()
			return nil, r.Context().Err()
		default:
			return provider.RoundTrip(r)
		}
	})}
	pool := named("box", box.newPool())
	e2ePrime(t, pool)
	close(silent)
	ref.usageWindowsMu.Lock()
	clear(ref.usageWindows)
	ref.usageWindowsMu.Unlock()
	ref.usageStatusMu.Lock()
	ref.usageStatusAt = time.Now().Add(-time.Hour)
	ref.usageStatusMu.Unlock()

	rec := httptest.NewRecorder()
	peerViewServer(t, pool).Handler().ServeHTTP(rec, loopbackRequest(http.MethodGet, PeersUsageStatusPath+"?detail=1", ""))
	if !strings.Contains(rec.Body.String(), `"tokenomics"`) {
		t.Fatalf("a box whose provider is silent gave no token figures: %s", rec.Body.String())
	}
}

// Garbage from a peer is reported as a failed read, never passed through as
// accounts: the CLI would render it as an empty box.
func TestPeersUsageStatusRefusesABodyThatIsNotAnArray(t *testing.T) {
	for name, body := range map[string]string{
		"an object":  `{"error":"maintenance"}`,
		"not json":   `<html>502</html>`,
		"a string":   `"accounts"`,
		"truncation": `[{"id":"box-codex"`,
	} {
		t.Run(name, func(t *testing.T) {
			server := peerViewServer(t, boxOf(config.Box{Name: "box", Address: usagePeer(t, body).URL, Token: "peer-token"}))
			got := readPeerView(t, server).Peers[0]
			if got.Reachable || got.Error == "" {
				t.Fatalf("reachable=%v error=%q, want an unreachable peer with a reason", got.Reachable, got.Error)
			}
			if len(got.Accounts) != 0 && string(got.Accounts) != "null" {
				t.Fatalf("accounts = %s, want none", got.Accounts)
			}
		})
	}
}

// A box with many accounts shows them all, and one whose page is too long says so. Until
// 2026-12-29 the page was cut at 1 MiB without a word, and the box could not be read.
func TestALongPageOfABoxIsShownWhole(t *testing.T) {
	page := func(size int) string {
		row := `{"id":"a","provider":"claude","label":"` + strings.Repeat("x", 10_000) + `"}`
		return "[" + strings.Repeat(row+",", size/len(row)) + row + "]"
	}
	long, tooLong := page(3<<20), page(remotePoolAdminMaxBody)
	server := peerViewServer(t,
		boxOf(config.Box{Name: "long", Address: usagePeer(t, long).URL, Token: "peer-token"}),
		boxOf(config.Box{Name: "too-long", Address: usagePeer(t, tooLong).URL, Token: "peer-token"}))
	peers := readPeerView(t, server).Peers
	if !peers[0].Reachable || !sameJSON(t, peers[0].Accounts, []byte(long)) {
		t.Errorf("a page of %d bytes: reachable %v, %q, %d bytes shown", len(long), peers[0].Reachable, peers[0].Error, len(peers[0].Accounts))
	}
	if peers[1].Reachable || !strings.Contains(peers[1].Error, "longer than") {
		t.Errorf("a page of %d bytes: reachable %v, %q", len(tooLong), peers[1].Reachable, peers[1].Error)
	}
}

// A peer that has never answered has no accounts at all (null), which is not
// the same thing as a box reporting none ([]).
func TestPeersUsageStatusSeparatesNoReadingFromAnEmptyBox(t *testing.T) {
	server := peerViewServer(t,
		boxOf(config.Box{Name: "dead", Address: "http://127.0.0.1:1", Token: "peer-token"}),
		boxOf(config.Box{Name: "empty", Address: usagePeer(t, `null`).URL, Token: "peer-token"}),
	)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, loopbackRequest(http.MethodGet, PeersUsageStatusPath, ""))
	var raw struct {
		Peers []map[string]json.RawMessage `json:"peers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || len(raw.Peers) != 2 {
		t.Fatalf("body = %s (%v)", rec.Body.String(), err)
	}
	if got := string(raw.Peers[0]["accounts"]); got != "null" {
		t.Fatalf("a peer never read has accounts %s, want null", got)
	}
	if got := string(raw.Peers[0]["reachable"]); got != "false" || string(raw.Peers[0]["error"]) == `""` {
		t.Fatalf("a peer never read: reachable=%s error=%s", got, raw.Peers[0]["error"])
	}
	if got := string(raw.Peers[1]["accounts"]); got != "[]" {
		t.Fatalf("a peer answering null has accounts %s, want []", got)
	}
}

// No peers is an empty list, not null and not an error.
func TestPeersUsageStatusWithNoPeersIsAnEmptyList(t *testing.T) {
	rec := httptest.NewRecorder()
	testServer(t).Handler().ServeHTTP(rec, loopbackRequest(http.MethodGet, PeersUsageStatusPath, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if !sameJSON(t, rec.Body.Bytes(), []byte(`{"peers":[]}`)) {
		t.Fatalf("body = %s, want {\"peers\":[]}", rec.Body.String())
	}
}

// The route relays another daemon's roster, so it answers loopback only: not
// the tailnet with this daemon's admin token, and nobody on the public
// listener.
func TestPeersUsageStatusIsLoopbackOnlyAndPrivate(t *testing.T) {
	server := peerViewServer(t, boxOf(config.Box{Name: "box", Address: usagePeer(t, `[]`).URL, Token: "peer-token"}))

	req := httptest.NewRequest(http.MethodGet, PeersUsageStatusPath, nil)
	req.RemoteAddr = "100.64.10.6:41000"
	req.Header.Set("Authorization", "Bearer admin-token")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a tailnet caller with the admin token got %d, want 403", rec.Code)
	}

	for _, remote := range []string{"127.0.0.1:5555", "203.0.113.9:5555"} {
		req := httptest.NewRequest(http.MethodGet, PeersUsageStatusPath, nil)
		req.RemoteAddr = remote
		req.Header.Set("Authorization", "Bearer admin-token")
		rec := httptest.NewRecorder()
		server.PublicHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("the public listener answered %s with %d, want 404", remote, rec.Code)
		}
	}

	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, loopbackRequest(http.MethodPost, PeersUsageStatusPath, ""))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d, want 405", rec.Code)
	}
}

// `sr status` stops waiting after 5 s. Its hang-up must not cut the peer read
// short, or the cache would record a failure the routing path then trusts.
func TestPeersUsageStatusReadOutlivesTheCaller(t *testing.T) {
	pool := boxOf(config.Box{Name: "box", Address: usagePeer(t, `[{"id":"box-codex","provider":"codex"}]`).URL, Token: "peer-token"})
	server := peerViewServer(t, pool)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := loopbackRequest(http.MethodGet, PeersUsageStatusPath, "").WithContext(ctx)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	pool.admin.mu.Lock()
	entry := pool.admin.entries[remotePoolUsagePath]
	pool.admin.mu.Unlock()
	if entry.err != "" || len(entry.body) == 0 {
		t.Fatalf("a caller that hung up left the peer cache holding err=%q body=%q", entry.err, entry.body)
	}
}

// A failing peer is dialled once per remotePoolAdminTTL, not once per `sr`:
// in between, the route answers from the cache with the last good body and
// the failure. A read on every call had each `sr` wait out the timeout of a
// black-holed peer.
func TestPeersUsageStatusReadsAFailingPeerOncePerTTL(t *testing.T) {
	const body = `[{"id":"box-codex","provider":"codex"}]`
	var hits atomic.Int32
	var failing atomic.Bool
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answeredHealth(w, r) {
			return
		}
		hits.Add(1)
		if failing.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(peer.Close)
	pool := boxOf(config.Box{Name: "box", Address: peer.URL, Token: "peer-token"})
	server := peerViewServer(t, pool)

	first := readPeerView(t, server).Peers[0]
	if !first.Reachable || !sameJSON(t, first.Accounts, []byte(body)) {
		t.Fatalf("first read = %+v, want the live body", first)
	}
	// The body ages past the TTL, and the peer goes down.
	pool.admin.mu.Lock()
	entry := pool.admin.entries[remotePoolUsagePath]
	entry.at = entry.at.Add(-2 * remotePoolAdminTTL)
	entry.tried = entry.at
	pool.admin.entries[remotePoolUsagePath] = entry
	pool.admin.mu.Unlock()
	idle := httptest.NewRecorder() // a chat that only stands open asks like this
	server.Handler().ServeHTTP(idle, loopbackRequest(http.MethodGet, PeersUsageStatusPath+"?snapshot=1", ""))
	if hits.Load() != 1 || !strings.Contains(idle.Body.String(), "box-codex") {
		t.Fatalf("the peer was read %d times, and what is known of it is %s", hits.Load(), idle.Body)
	}
	failing.Store(true)
	measured := entry.at.UTC().Format(time.RFC3339)

	for i := 0; i < 3; i++ {
		got := readPeerView(t, server).Peers[0]
		if got.Reachable || got.Error != "peer returned 502 Bad Gateway" {
			t.Fatalf("read %d: reachable=%v error=%q, want the failure", i, got.Reachable, got.Error)
		}
		if !sameJSON(t, got.Accounts, []byte(body)) || got.AsOf != measured {
			t.Fatalf("read %d: accounts=%s as_of=%s, want the last good body as of %s", i, got.Accounts, got.AsOf, measured)
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("the peer was read %d times, want 2: once live, once failing, then not until the TTL passes", got)
	}
}

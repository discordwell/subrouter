package proxy

import (
	"bytes"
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
		pool.shows(`[{"id":"a1","used":5}]`, time.Hour)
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

// A box reads its providers anew when somebody asks half a minute after the last time, and one that is slow keeps that reader
// waiting. A look for token figures never is that reader.
func TestABoxGivesItsTokenFiguresWhileItsProviderIsSilent(t *testing.T) {
	box := newE2EBox(t, map[string]string{"a1": e2eUsage(time.Now(), 5, 3*time.Hour, 10, 90*time.Hour)})
	box.server.TokenUsage, _ = newTestTokenUsageRecorder("")
	pool := named("box", box.newPool())
	e2ePrime(t, pool)
	pageAges(box.server.AccountRef)
	box.server.AccountRef.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	rec := httptest.NewRecorder()
	peerViewServer(t, pool).Handler().ServeHTTP(rec, loopbackRequest(http.MethodGet, PeersUsageStatusPath+"?detail=1", ""))
	if !strings.Contains(rec.Body.String(), `"tokenomics"`) {
		t.Fatalf("a box whose provider is silent gave no token figures: %s", rec.Body.String())
	}
}

// Each box is shown as its page has it, however long that is (until 2026-12-29 one was cut at 1 MiB without a word). One that
// answers nothing, or something else than its accounts, has none that are known (null), which is not the same as a box that
// has none ([]), and says what is wrong.
func TestEachBoxIsShownAsItsPageHasIt(t *testing.T) {
	long := func(size int) string {
		row := `{"id":"a","provider":"claude","label":"` + strings.Repeat("x", 10_000) + `"}`
		return "[" + strings.Repeat(row+",", size/len(row)) + row + "]"
	}
	const own = `[{"id":"a","provider":"codex","auth_valid":true,"windows":[{"Name":"primary","UsedPercent":10}],"of_a_later_build":{"x":[1]}}]`
	pages := map[string]struct{ page, shown, wrong string }{
		"own": {own, own, ""}, "empty": {`null`, `[]`, ""}, "long": {long(3 << 20), long(3 << 20), ""},
		"too long": {long(remotePoolAdminMaxBody), `null`, "longer than"}, "an object": {`{"error":"maintenance"}`, `null`, " "},
		"no json": {`<html>502</html>`, `null`, " "}, "cut short": {`[{"id":"box-codex"`, `null`, " "}, "dead": {"", `null`, " "},
	}
	var all []*RemotePool
	for name, c := range pages {
		address := "http://127.0.0.1:1"
		if c.page != "" {
			address = usagePeer(t, c.page).URL
		}
		all = append(all, boxOf(config.Box{Name: name, Address: address, Token: "peer-token"}))
	}
	rec := httptest.NewRecorder()
	peerViewServer(t, all...).Handler().ServeHTTP(rec, loopbackRequest(http.MethodGet, PeersUsageStatusPath, ""))
	var view struct {
		Peers []struct {
			Name, Error string
			AsOf        string `json:"as_of"`
			Reachable   bool
			Accounts    json.RawMessage
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || len(view.Peers) != len(all) {
		t.Fatalf("%d boxes in %.300s (%v)", len(view.Peers), rec.Body, err)
	}
	for _, box := range view.Peers {
		c := pages[box.Name]
		var shown bytes.Buffer
		_ = json.Compact(&shown, box.Accounts)
		if shown.String() != c.shown || box.Reachable != (c.wrong == "") || (box.Error == "") != box.Reachable || !strings.Contains(box.Error, strings.TrimSpace(c.wrong)) || (box.AsOf != "") != box.Reachable {
			t.Errorf("a box whose page is %s: %d bytes shown of %d, reachable %v as of %q, %q", box.Name, shown.Len(), len(c.page), box.Reachable, box.AsOf, box.Error)
		}
	}
}

// What this daemon knows of other machines' accounts stays on this one: not for the tailnet
// with the admin token, and for nobody on the public listener.
func TestPeersUsageStatusIsLoopbackOnlyAndPrivate(t *testing.T) {
	server := peerViewServer(t, boxOf(config.Box{Name: "box", Address: usagePeer(t, `[]`).URL, Token: "peer-token"}))
	for _, path := range []string{PeersUsageStatusPath, PeerAccountNamesPath} {
		for _, c := range []struct {
			handler http.Handler
			from    string
			want    int
		}{{server.Handler(), "100.64.10.6:41000", http.StatusForbidden}, {server.PublicHandler(), "127.0.0.1:5555", http.StatusNotFound}, {server.PublicHandler(), "203.0.113.9:5555", http.StatusNotFound}} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.RemoteAddr = c.from
			req.Header.Set("Authorization", "Bearer admin-token")
			rec := httptest.NewRecorder()
			if c.handler.ServeHTTP(rec, req); rec.Code != c.want {
				t.Errorf("%s from %s: %d, want %d", path, c.from, rec.Code, c.want)
			}
		}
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

	if page := pool.cachedUsage(); !page.Reachable || len(page.Rows) != 1 {
		t.Fatalf("a caller that hung up left a page with %d accounts, and %q", len(page.Rows), page.Err)
	}
}

// A dead box is read once in ten seconds and not once for each `sr`, which would wait for it each time. In between it is shown
// as it was read last, with the time of that and what is wrong now. A chat that only stands open has nobody asked.
func TestADeadBoxIsNotReadForEachWhoLooks(t *testing.T) {
	const body = `[{"id":"box-codex","provider":"codex"}]`
	var hits atomic.Int32
	var down atomic.Bool
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answeredHealth(w, r) {
			return
		}
		if hits.Add(1); down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(peer.Close)
	pool := boxOf(config.Box{Name: "box", Address: peer.URL, Token: "peer-token"})
	server := peerViewServer(t, pool)
	readPeerView(t, server)
	pool.pageAges(2 * remotePoolAdminTTL)
	down.Store(true)
	read := pool.cachedUsage().At.UTC().Format(time.RFC3339)
	open := httptest.NewRecorder()
	server.Handler().ServeHTTP(open, loopbackRequest(http.MethodGet, PeersUsageStatusPath+"?snapshot=1", ""))
	if hits.Load() != 1 || !strings.Contains(open.Body.String(), "box-codex") {
		t.Errorf("a chat that stands open had the box read %d times more, and shows %s", hits.Load()-1, open.Body)
	}
	for range 3 {
		if got := readPeerView(t, server).Peers[0]; got.Reachable || !strings.Contains(got.Error, "502") || got.AsOf != read || !strings.Contains(string(got.Accounts), "box-codex") {
			t.Errorf("it is shown as %+v, want what was read at %s, and that it fails", got, read)
		}
	}
	if hits.Load() != 2 {
		t.Errorf("three looks read a dead box %d times", hits.Load()-1)
	}
}

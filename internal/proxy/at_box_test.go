package proxy

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// wayIn is one of two addresses of a box, at the same port: 127.0.0.1 is its address, and another of this machine stands for its
// Tailscale address.
type wayIn struct {
	net.Listener
	how atomic.Value // "", "hangs up" once it has a connection, or "hangs up on a request"
}

// aBox is a made-up box that is reached both ways, and what it was asked by each.
type aBox struct {
	record config.Box
	asked  []string
	mu     sync.Mutex
	ways   map[string]*wayIn
}

func newBox(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *aBox {
	t.Helper()
	identity, err := LoadOrCreateBoxIdentity(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &aBox{ways: map[string]*wayIn{}}
	address, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := address.Addr().(*net.TCPAddr).Port
	second := "::1" // a Mac has no other
	near, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
	if err != nil { // and a container may have only this
		second = "127.0.0.2"
		if near, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.2:%d", port)); err != nil {
			t.Fatal(err)
		}
	}
	for name, listener := range map[string]net.Listener{"address": address, "near": near} {
		way := &wayIn{Listener: listener}
		b.ways[name] = way
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			b.mu.Lock()
			b.asked = append(b.asked, strings.TrimSpace(fmt.Sprintf("%s: %s %s %s %s", name, r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), body)))
			b.mu.Unlock()
			if way.how.Load() == "hangs up on a request" {
				panic(http.ErrAbortHandler)
			}
			answer(w, r)
		}), TLSConfig: &tls.Config{Certificates: []tls.Certificate{identity.Certificate}}, ErrorLog: log.New(io.Discard, "", 0)}
		go func() { _ = server.ServeTLS(way, "", "") }()
		t.Cleanup(func() { _ = server.Close() })
	}
	b.record = config.Box{Name: "one", Address: fmt.Sprintf("https://127.0.0.1:%d", port), Near: second, Pin: identity.Fingerprint, Token: "srk_peer", AdminToken: "srk_admin"}
	return b
}

func (w *wayIn) Accept() (net.Conn, error) {
	for {
		conn, err := w.Listener.Accept()
		if err != nil || w.how.Load() != "hangs up" {
			return conn, err
		}
		_ = conn.Close()
	}
}

func (b *aBox) was() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	asked := b.asked
	b.asked = nil
	return asked
}

// commands is control.sock of a daemon that knows these boxes.
func commands(boxes ...config.Box) func(method, path, body string) *httptest.ResponseRecorder {
	control := Server{Boxes: func() []config.Box { return boxes }, Settings: func() SettingsReport { return SettingsReport{} }}.ControlHandler()
	return func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://subrouter"+path, strings.NewReader(body))
		r.RemoteAddr = "control.sock uid=0 pid=7"
		w := httptest.NewRecorder()
		control.ServeHTTP(w, r)
		return w
	}
}

// A command goes to a box near first and then by its address, and never twice: the second way is taken only while nothing was sent
// by the first. The answer says whether anything was sent.
func TestACommandReachesABoxOnceByTheFirstWayThatTakesIt(t *testing.T) {
	box := newBox(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Its-Own", "yes")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, "its answer")
	})
	const what = ` POST /_subrouter/claude-reset?dry=1 Bearer srk_admin {"account":"a"}`
	for _, c := range []struct {
		name, near, address string
		off                 bool // this machine is not on the tailnet
		asked               []string
		failed              string
	}{
		{name: "both answer", asked: []string{"near:" + what}},
		{name: "this machine left the tailnet", off: true, asked: []string{"address:" + what}},
		{name: "near takes connections and nothing else", near: "hangs up", asked: []string{"address:" + what}},
		{name: "near got it and did not answer", near: "hangs up on a request", asked: []string{"near:" + what}, failed: "no answer"},
		{name: "neither answers", near: "hangs up", address: "hangs up", failed: AtNotSent},
		{name: "the address got it and did not answer", off: true, address: "hangs up on a request", asked: []string{"address:" + what}, failed: "no answer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			onTailnetForTest(t, !c.off)
			box.ways["near"].how.Store(c.near)
			box.ways["address"].how.Store(c.address)
			w := commands(box.record)(http.MethodPost, AtPath+"One/_subrouter/claude-reset?dry=1", `{"account":"a"}`)
			if got := box.was(); !slices.Equal(got, c.asked) {
				t.Errorf("the box was asked %q, want %q", got, c.asked)
			}
			if got := w.Header().Get(AtFailedHeader); got != c.failed {
				t.Errorf("the answer says %q, want %q", got, c.failed)
			}
			if c.failed == "" && (w.Code != http.StatusConflict || w.Body.String() != "its answer" || w.Header().Get("X-Its-Own") != "yes") {
				t.Errorf("the box's own answer came as %d %q", w.Code, w.Body)
			}
			if c.failed != "" && w.Code != http.StatusBadGateway {
				t.Errorf("without an answer it is %d", w.Code)
			}
		})
	}
}

// A claim waits minutes for its provider, so nothing between here and the box may give up before whoever asked.
func TestNothingCutsALongCommand(t *testing.T) {
	link := commandLink(config.Box{Name: "one", Address: "https://203.0.113.5:31416", AdminToken: "srk_admin"}, nearThenAddress)
	if wait := link.client.Transport.(*http.Transport).ResponseHeaderTimeout; wait != 0 || link.client.Timeout != 0 {
		t.Errorf("a command is given up after %s or %s", wait, link.client.Timeout)
	}
}

// A token and a login go to the box that is meant and to nobody else.
// The page of names and usage is read with the token for turns, which a box takes at its public address whatever public_admin says.
func TestABoxsPageIsReadWithTheTokenForTurns(t *testing.T) {
	onTailnetForTest(t, true)
	box := newBox(t, func(http.ResponseWriter, *http.Request) {})
	for path, want := range map[string]string{"usage-status": "srk_peer", "accounts": "srk_admin"} {
		commands(box.record)(http.MethodGet, AtPath+"one/_subrouter/"+path, "")
		if got := box.was(); !slices.Equal(got, []string{"near: GET /_subrouter/" + path + " Bearer " + want}) {
			t.Errorf("%s: the box was asked %q", path, got)
		}
	}
}

func TestACommandGoesToNobodyElse(t *testing.T) {
	onTailnetForTest(t, false)
	box := newBox(t, func(http.ResponseWriter, *http.Request) {})
	changed := func(change func(*config.Box)) config.Box {
		b := box.record
		change(&b)
		return b
	}
	login := `{"provider":"claude","claude":{"name":"a","credential":{}}}`
	for name, c := range map[string]struct {
		box        config.Box
		path, body string
		code       int
		says       string
	}{
		"another certificate":                               {changed(func(b *config.Box) { b.Pin = strings.Repeat("ab", 32) }), "one/_subrouter/accounts", "", http.StatusBadGateway, "another certificate"},
		"no pin, and a certificate that nobody vouches for": {changed(func(b *config.Box) { b.Pin = "" }), "one/_subrouter/accounts", "", http.StatusBadGateway, "does not answer"},
		"no admin token":                                    {changed(func(b *config.Box) { b.AdminToken = "" }), "one/_subrouter/accounts", "", http.StatusForbidden, "no admin token"},
		"no such box":                                       {box.record, "two/_subrouter/accounts", "", http.StatusNotFound, `no box "two"`},
		"a Claude login in the clear":                       {changed(func(b *config.Box) { b.Pin, b.Address = "", "http://100.64.0.9:1" }), "one/_subrouter/account-import", login, http.StatusForbidden, "over https alone"},
		"a Claude login in the clear, with a pin":           {changed(func(b *config.Box) { b.Address = "http://100.64.0.9:1" }), "one/_subrouter/account-import", login, http.StatusForbidden, "over https alone"},
		"a Claude login in the clear over Tailscale first":  {changed(func(b *config.Box) { b.Pin, b.Address, b.Near = "", "http://127.0.0.1:1", "100.64.0.9" }), "one/_subrouter/account-import", login, http.StatusForbidden, "over https alone"},
		"a turn":                  {box.record, "one/v1/messages", "", http.StatusNotFound, "only on the machine itself"},
		"no path":                 {box.record, "one/", "", http.StatusNotFound, "only on the machine itself"},
		"a turn behind a route":   {box.record, "one/_subrouter/%2e%2e/v1/messages", "", http.StatusNotFound, "only on the machine itself"},
		"a page of the box's own": {box.record, "one" + ErrorEventsPath, "", http.StatusNotFound, "only on the machine itself"},
		"plain http to anywhere":  {changed(func(b *config.Box) { b.Pin, b.Address, b.Near = "", "http://127.0.0.1.invalid:1", "" }), "one/_subrouter/accounts", "", http.StatusBadGateway, "does not answer"},
	} {
		w := commands(c.box)(http.MethodPost, AtPath+c.path, c.body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.says) || w.Header().Get(AtFailedHeader) != AtNotSent || strings.Contains(w.Body.String(), "srk_") {
			t.Errorf("%s: %d %q %q, want %d with %q, and nothing sent", name, w.Code, w.Header().Get(AtFailedHeader), w.Body, c.code, c.says)
		}
		if asked := box.was(); len(asked) > 0 {
			t.Errorf("%s: the box was asked %q", name, asked)
		}
	}
	for at, want := range map[string]bool{"127.0.0.1:31415": true, "[::1]:31415": true, "100.64.0.9:31415": false, "192.168.1.5:31415": false, "203.0.113.5:31415": false} {
		if got := goesInTheClear(t, at); got != want {
			t.Errorf("plain http to %s, off the tailnet: %v, want %v", at, got, want)
		}
	}
	onTailnetForTest(t, true)
	for at, want := range map[string]bool{"100.64.0.9:31415": true, "192.168.1.5:31415": false, "203.0.113.5:31415": false} {
		if got := goesInTheClear(t, at); got != want {
			t.Errorf("plain http to %s, on the tailnet: %v, want %v", at, got, want)
		}
	}
}

// A command goes to the box that it began with. The record can change while it runs, and then the box under that name is another one.
func TestACommandStaysWithTheRecordThatItBeganWith(t *testing.T) {
	onTailnetForTest(t, false)
	box := newBox(t, func(http.ResponseWriter, *http.Request) {})
	control := Server{Boxes: func() []config.Box { return []config.Box{box.record} }}.ControlHandler()
	for place, want := range map[string]int{box.record.Place(): http.StatusOK, "https://203.0.113.5:31416 " + box.record.Pin: http.StatusConflict, box.record.Address: http.StatusConflict} {
		r := httptest.NewRequest(http.MethodGet, "http://subrouter"+AtPath+"one/_subrouter/accounts", nil)
		r.RemoteAddr = "control.sock uid=0 pid=7"
		r.Header.Set(AtPlaceHeader, place)
		w := httptest.NewRecorder()
		control.ServeHTTP(w, r)
		if asked := box.was(); w.Code != want || (len(asked) > 0) != (want == http.StatusOK) || want != http.StatusOK && w.Header().Get(AtFailedHeader) != AtNotSent {
			t.Errorf("begun with %q: %d %q, and the box was asked %q", place, w.Code, w.Body, asked)
		}
	}
}

type connTo struct {
	net.Conn
	at string
}

func (c connTo) RemoteAddr() net.Addr { return addressText(c.at) }

type addressText string

func (addressText) Network() string  { return "tcp" }
func (a addressText) String() string { return string(a) }

func goesInTheClear(t *testing.T, at string) bool {
	t.Helper()
	here, there := net.Pipe()
	defer there.Close()
	conn, err := inTheClear(func(context.Context, string, string) (net.Conn, error) { return connTo{here, at}, nil })(t.Context(), "tcp", "a-name:31415")
	if err == nil {
		_ = conn.Close()
	}
	return err == nil
}

// Each way is asked by itself, so that a hole shows while the other way still works.
func TestTheWaysToABoxAreAskedOneByOne(t *testing.T) {
	onTailnetForTest(t, true)
	var address, near atomic.Int32
	address.Store(http.StatusOK)
	near.Store(http.StatusOK)
	box := newBox(t, func(w http.ResponseWriter, r *http.Request) {
		code := &near
		if strings.HasPrefix(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String(), "127.0.0.1:") {
			code = &address
		}
		w.WriteHeader(int(code.Load()))
	})
	ask := func(boxes ...config.Box) map[string]BoxWays {
		t.Helper()
		var report SettingsReport
		w := commands(boxes...)(http.MethodGet, SettingsPath+"?ways=1", "")
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
			t.Fatal(err, w.Body)
		}
		return report.Ways
	}
	if got := ask(box.record); got["one"] != (BoxWays{}) || len(got) != 1 {
		t.Errorf("both ways work, and the daemon says %+v", got)
	}
	address.Store(http.StatusNotFound)
	near.Store(http.StatusUnauthorized)
	if got := ask(box.record)["one"]; got != (BoxWays{Near: TokenRefused, Address: NoPublic}) {
		t.Errorf("the daemon says %+v", got)
	}
	box.ways["near"].how.Store("hangs up")
	address.Store(http.StatusOK)
	if got := ask(box.record)["one"]; got.Address != "" || !strings.Contains(got.Near, "does not answer") {
		t.Errorf("without the first way the daemon says %+v", got)
	}
	alone, spends := box.record, box.record
	alone.Near = ""
	spends.Name, spends.Address, spends.AdminToken = "two", "https://203.0.113.5:31416", ""
	if got := ask(alone, spends); len(got) != 1 || got["one"] != (BoxWays{Near: NoNear}) {
		t.Errorf("of one box with one way and one that takes no commands from here the daemon says %+v", got)
	}
	// It is asked once a minute, and again at once when the record changes.
	box.was()
	kept := &boxWays{}
	for range 3 {
		kept.look(t.Context(), []config.Box{alone})
	}
	if asked := box.was(); len(asked) != 1 {
		t.Errorf("looked at three times in a row, the box was asked %d times", len(asked))
	}
	kept.at = time.Now().Add(-2 * waysKept)
	kept.look(t.Context(), []config.Box{alone})
	kept.look(t.Context(), []config.Box{box.record})
	if asked := box.was(); len(asked) != 2 {
		t.Errorf("a minute later and after a change the box was asked %d times, want 2", len(asked))
	}
	renewed := box.record
	renewed.AdminToken = "srk_another"
	kept.look(t.Context(), []config.Box{renewed})
	if asked := box.was(); len(asked) != 1 || !strings.Contains(asked[0], "srk_another") {
		t.Errorf("with a new admin token the box was asked %q", asked)
	}
	// A look that whoever asked for it did not wait for says nothing, and is not kept.
	gone, leave := context.WithCancel(t.Context())
	leave()
	kept = &boxWays{}
	kept.look(gone, []config.Box{alone})
	if got := kept.look(t.Context(), []config.Box{alone})["one"]; got != (BoxWays{Near: NoNear}) {
		t.Errorf("after a look that was cut the daemon says %+v", got)
	}
}

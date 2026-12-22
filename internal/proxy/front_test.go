package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// laptop is box a with a front of its own, as a machine that people work on. ask
// sends it a turn from that machine, or with a client's token from another one.
func (p *pair) laptop(t *testing.T) (ask func(sessionID, token string, body io.Reader, extra http.Header) *httptest.ResponseRecorder) {
	t.Helper()
	server := p.a.server
	server.Front, server.FrontPin = server.NewFront(t.Context()), p.a.pin
	server.Front.Moves = true
	go server.Front.Run()
	private, public := server.Handler(), server.PublicHandler()
	return func(sessionID, token string, body io.Reader, extra http.Header) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", body)
		request.Header = claudeCodeHeaders()
		request.Header.Set("X-Claude-Code-Session-Id", sessionID)
		request.Header.Set("Authorization", "Bearer "+token)
		for name, values := range extra {
			request.Header[name] = values
		}
		handler := private
		if request.RemoteAddr = "127.0.0.1:5000"; token == p.token {
			handler, request.RemoteAddr = public, "203.0.113.4:5000"
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
}

func ownToken(b *pairBox) string { return b.server.LocalProxyToken }

type countedReader struct {
	io.Reader
	read int
}

func (r *countedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += n
	return n, err
}

// The front would keep a whole body to send it on. A caller that is refused
// must not have it keep 128 MiB (PATCHES §58).
func TestAStrangersBodyIsNotReadForTheFront(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	body := &countedReader{Reader: strings.NewReader(claudeBody(1 << 20))}
	if got := p.laptop(t)("s1", "somebody", body, nil); got.Code != http.StatusUnauthorized || body.read > 0 {
		t.Errorf("status %d after %d bytes, want 401 after none", got.Code, body.read)
	}
}

// The owner, 2026-12-22: "The 2x priority is only for local system accounts".
// An agent on this machine has it through the front too, though the front marks
// its turns as a relay does.
func TestAnAgentHereKeepsItsPreferenceBehindTheFront(t *testing.T) {
	// The other box's account is better, and not twice as good.
	p := newPair(t, map[string]string{"ann": usageRolling(20, 100*time.Hour)}, map[string]string{"bee": usageRolling(0, 90*time.Hour)}, nil, nil)
	ask := p.laptop(t)
	for sessionID, want := range map[string]struct{ token, account string }{"of an agent here": {ownToken(p.a), "tok-ann"}, "from elsewhere": {p.token, "tok-bee"}} {
		if got := ask(sessionID, want.token, strings.NewReader(claudeBody(10)), nil); got.Code != http.StatusOK || p.provider.last(t).Token != want.account {
			t.Errorf("a chat %s: status %d on %s, want %s\n%s", sessionID, got.Code, p.provider.last(t).Token, want.account, p.logged())
		}
	}
}

// A client's token opens turns and tells nothing of the accounts, also when its
// turn goes on to another box, which this daemon asks with a token of its own.
func TestAClientsTokenLearnsOfNoAccountBehindTheFront(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	ask := p.laptop(t)
	pinned := http.Header{"X-Subrouter-Account-Id": {"nobody"}}
	got := ask("s1", p.token, strings.NewReader(claudeBody(10)), pinned)
	if got.Code != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Fatalf("status %d on %s: a client's token cannot pin\n%s", got.Code, p.provider.last(t).Token, p.logged())
	}
	if names := got.Header().Get("X-Subrouter-Account") + got.Header().Get("X-Subrouter-Peer"); names != "" {
		t.Errorf("it is told who served it: %s", names)
	}
	p.provider.setAnswer(func(_ providerRequest, w http.ResponseWriter) bool {
		http.Error(w, `{"type":"error"}`, 401)
		return true
	})
	got = ask("s1", p.token, strings.NewReader(claudeBody(10)), nil)
	if body := got.Body.String(); got.Code != http.StatusServiceUnavailable || strings.Contains(body, "bee") || strings.Contains(body, "ann") {
		t.Errorf("status %d, and it is told: %s", got.Code, body)
	}
}

// The daemon's list of sessions is what the status line and srq read. A chat
// that the front takes to a box never comes by the handler again.
func TestTheListSaysWhichBoxServesAChat(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	server := p.a.server
	server.Front = server.NewFront(t.Context())
	go server.Front.Run()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(claudeBody(10)))
	request.Header = claudeCodeHeaders()
	request.Header.Set("Authorization", "Bearer "+ownToken(p.a))
	server.Handler().ServeHTTP(recorder, request)
	for _, view := range server.sessionViews() {
		if view.SessionID == "cc-session" && view.ServedBy == "remote" && view.ServedPeer == "b" && view.ServedAccount == "bee" {
			return
		}
	}
	t.Errorf("status %d, and the list is %+v\n%s", recorder.Code, server.sessionViews(), p.logged())
}

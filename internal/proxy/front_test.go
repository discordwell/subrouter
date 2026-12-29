package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/session"
)

// laptop is box a with a front of its own, as a machine that people work on. ask
// sends it a turn from that machine, or with a client's token from another one.
func (p *pair) laptop(t *testing.T) (ask func(sessionID, token string, body io.Reader, extra http.Header) *httptest.ResponseRecorder) {
	t.Helper()
	p.a.server.Front, p.a.server.FrontPin = p.a.server.NewFront(t.Context()), p.a.pin
	server := p.a.server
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
		if request.RemoteAddr, request.Host = "127.0.0.1:5000", "127.0.0.1:31415"; token == p.token {
			handler, request.RemoteAddr = public, "203.0.113.4:5000"
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
}

func ownToken(b *pairBox) string { return b.server.LocalProxyToken }

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type countedReader struct {
	io.Reader
	read int
}

func (r *countedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += n
	return n, err
}

// The front keeps a whole body to send it on, and saved transcripts (--transcripts) write one down. Neither reads that of a
// caller who is refused, or anybody could have it keep 128 MiB (PATCHES §58).
func TestAStrangersBodyIsNotRead(t *testing.T) {
	for _, saved := range []*transcript.Recorder{nil, transcript.NewRecorder(t.TempDir())} {
		p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
		p.a.server.Transcripts = saved
		body := &countedReader{Reader: strings.NewReader(claudeBody(1 << 20))}
		if got := p.laptop(t)("s1", "somebody", body, nil); got.Code != http.StatusUnauthorized || body.read > 0 {
			t.Errorf("transcripts are saved: %v. Status %d after %d bytes, want 401 after none", saved != nil, got.Code, body.read)
		}
	}
}

// Of two accounts that are as good, an agent on this machine gets the one here, through the
// front too, though the front marks its turns as a relay does. The owner, 2026-12-22, of the
// others: "all box accounts are considered the same."
func TestOfTwoAsGoodAnAgentHereGetsItsOwnMachines(t *testing.T) {
	usage := usageRolling(10, 120*time.Hour)
	p := newPair(t, map[string]string{"zoe": usage}, map[string]string{"bee": usage}, nil, nil)
	ask := p.laptop(t)
	for sessionID, want := range map[string]struct{ token, account string }{"of an agent here": {ownToken(p.a), "tok-zoe"}, "from elsewhere": {p.token, "tok-bee"}} {
		if got := ask(sessionID, want.token, strings.NewReader(claudeBody(10)), nil); got.Code != http.StatusOK || p.provider.last(t).Token != want.account {
			t.Errorf("a chat %s: status %d on %s, want %s\n%s", sessionID, got.Code, p.provider.last(t).Token, want.account, p.logged())
		}
	}
}

// A box that serves a turn for another one counts it for the client whose token it
// came with, and not for that box (PATCHES §166).
func TestABoxCountsATurnForTheClientBehindTheFront(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	if got := p.laptop(t)("s1", p.token, strings.NewReader(claudeBody(10)), nil); got.Code != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Fatalf("status %d on %s\n%s", got.Code, p.provider.last(t).Token, p.logged())
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) { // it is counted once its answer has ended
		rows, err := p.b.server.TokenUsage.Rows(time.Time{})
		if len(rows) == 1 && rows[0].Client == "client" {
			return
		}
		if len(rows) > 0 || time.Now().After(deadline) {
			t.Fatalf("box b counts %+v, %v; want one turn of the token \"client\"", rows, err)
		}
	}
}

// The list of chats, which the status line and claude-route read, says that a chat is on a box, though its turns go past the
// handler here, and though the last account that it had here is still written down for it after a restart.
func TestTheListSaysWhichBoxServesAChat(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	ask := p.laptop(t)
	if _, err := p.a.server.Sessions.Put("claude", "s1", "ann", ""); err != nil {
		t.Fatal(err)
	}
	if got := ask("s1", ownToken(p.a), strings.NewReader(claudeBody(10)), nil); got.Code != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Fatalf("status %d on %s\n%s", got.Code, p.provider.last(t).Token, p.logged())
	}
	page := httptest.NewRecorder()
	p.a.server.Handler().ServeHTTP(page, loopbackAdminRequest(http.MethodGet, "/_subrouter/sessions", nil))
	if said := page.Body.String(); !strings.Contains(said, `"served_peer": "b"`) || !strings.Contains(said, `"served_account": "bee"`) {
		t.Errorf("the list says %d %s", page.Code, said)
	}
}

// A restart forgets where a chat is. Of one that goes on with two main models the record on the disk says where it was sent, so
// it goes on there, where its cache is, though an account here is as good.
func TestAChatWithTwoModelsKeepsItsBoxOverARestart(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	ask, record, b := p.laptop(t), p.a.server.Sessions, session.Place{Account: "bee", On: p.a.server.peers()[0].name()}
	_, first := record.NoteMainModel("claude", "s1", models.Fable, session.Place{})
	answered := record.NoteAnswered("claude", "s1", time.Now().Add(-20*time.Minute))
	_, second := record.NoteMainModel("claude", "s1", models.Opus, session.Place{})
	if err := errors.Join(first, answered, second, record.Choose("claude", "s1", session.Chosen{Place: b})); err != nil {
		t.Fatal(err)
	}
	if got := ask("s1", ownToken(p.a), strings.NewReader(claudeBody(10)), nil); got.Code != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Errorf("status %d on %s, want b's account\n%s", got.Code, p.provider.last(t).Token, p.logged())
	}
}

// Box a has placed a chat on box b, and b is gone. A front that has seen b gone for so long that the chat has left it is served
// by a at once: a sent it on, and it waited for hours (2026-12-22). A front that still knows b is told that the chat lives
// there, and never to come back later. With "later" the front waited for a, and a for b, without end (2026-12-23). Once the
// chat's cache there has gone cold, a serves it.
func TestABoxHasNoFrontWaitForAnotherBox(t *testing.T) {
	for _, left := range []bool{true, false} {
		p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
		box := p.a.server.PublicHandler()
		turn := func(body, reaches string, leaves bool) *httptest.ResponseRecorder {
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			request.Header, request.RemoteAddr = claudeCodeHeaders(), "203.0.113.4:5000"
			request.Header.Set("Authorization", "Bearer "+p.token)
			request.Header.Set(relay.FrontHeader, "1")
			request.Header.Set(relay.ReachesHeader, reaches)
			if leaves {
				request.Header.Set(relay.LeftHeader, "1")
			}
			recorder := httptest.NewRecorder()
			box.ServeHTTP(recorder, request)
			return recorder
		}
		if got := turn(claudeBody(10), p.b.pin, false); got.Code != http.StatusMisdirectedRequest {
			t.Fatalf("status %d: b's account was to be the better one\n%s", got.Code, p.logged())
		}
		for _, srv := range []*httptest.Server{p.b.front, p.b.back} {
			srv.CloseClientConnections()
			srv.Close()
		}
		last := turn(claudeBody(10), map[bool]string{false: p.b.pin}[left], left)
		if !left {
			if last.Header().Get(relay.GoToHeader) != p.b.pin || last.Header().Get(relay.ReasonHeader) == relay.ReasonPlaced {
				t.Errorf("a front that knows b: status %d %v, want it told that the chat lives there\n%s", last.Code, last.Header(), p.logged())
			}
			held := &p.a.peer().delegations
			held.mu.Lock()
			for key, hold := range held.entries {
				hold.Until = hold.Until.Add(-10 * time.Minute) // since its last answer
				held.entries[key] = hold
			}
			held.mu.Unlock()
			last = turn(shortCacheBody, p.b.pin, false)
		}
		if last.Code != http.StatusOK || p.provider.last(t).Token != "tok-ann" {
			t.Errorf("it has left b: %v. Status %d %v, want a's own account\n%s", left, last.Code, last.Header(), p.logged())
		}
	}
}

const shortCacheBody = `{"model":"claude-opus-5-6","stream":true,"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"x"}]}`

// A front numbers its turns, and asks a box whether it has one whose answer did not come. The box tells that only to who may
// send it turns. Once it has said "no" the front sends the turn again, so if it comes after all it does not run: the front is
// told so, and the box does not even read it.
func TestABoxKnowsATurnByItsNumber(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	body := claudeBody(10)
	worker := p.comesToB(int64(len(body)), strings.NewReader(body), relay.NumberHeader, "THAT-RAN").Header().Get(relay.WorkerHeader)
	if got := p.provider.last(t); worker == "" || strings.Contains(fmt.Sprint(got.Header, got.Body), "THAT-RAN") {
		t.Errorf("the process %q told the provider %v", worker, got.Header)
	}
	for _, row := range [][3]string{{p.token, worker + " THAT-RAN", "ended"}, {p.token, "another THAT-RAN", "unknown"}, {p.token, worker + " NEVER-CAME", "no"}, {"somebody", worker + " THAT-RAN", ""}} {
		r, answer := httptest.NewRequest(http.MethodGet, "/_subrouter/ready", nil), httptest.NewRecorder()
		r.RemoteAddr = "203.0.113.4:5000"
		r.Header.Set("Authorization", "Bearer "+row[0])
		r.Header.Set(relay.HasHeader, row[1]+" 5000")
		p.b.server.PublicHandler().ServeHTTP(answer, r)
		if got := answer.Header().Get(relay.HasHeader); got != row[2] {
			t.Errorf("asked by %s for %q the box says %q, want %q", row[0], row[1], got, row[2])
		}
	}
	late, asked := &countedReader{Reader: strings.NewReader(body)}, len(p.provider.requests())
	if got := p.comesToB(int64(len(body)), late, relay.NumberHeader, "NEVER-CAME"); got.Code < 500 || got.Header().Get(relay.AgainHeader) == "" || late.read > 0 || len(p.provider.requests()) > asked {
		t.Errorf("it comes after all: status %d %v after %d bytes, and the provider got %d turns", got.Code, got.Header(), late.read, len(p.provider.requests())-asked)
	}
}

// comesToB is a turn that a front on another machine brings to box b.
func (p *pair) comesToB(length int64, body io.Reader, headers ...string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", body)
	request.Header, request.RemoteAddr, request.ContentLength = claudeCodeHeaders(), "203.0.113.4:5000", length
	headers = append(headers, "Authorization", "Bearer "+p.token, relay.ReachesHeader, "", relay.FrontHeader, "1")
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	recorder := httptest.NewRecorder()
	p.b.server.PublicHandler().ServeHTTP(recorder, request)
	return recorder
}

// 2026-12-27: chats of 5 to 25 MB came over a thin line. The box opened the request to the
// provider when a chat began to come, and the provider closes a connection on which nothing
// follows the head for 15 seconds. So 83 turns in two hours failed there and went again.
func TestATurnThatIsStillComingOpensNothingAtTheProvider(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	body := claudeBody(60_000)
	comes := func(sessionID string, from io.Reader) {
		got := p.comesToB(int64(len(body)), from, "Expect", "100-continue", "X-Subrouter-Session", sessionID, "X-Subrouter-Model", "claude-opus-5-6")
		if got.Code != http.StatusOK {
			t.Errorf("the turn of %s: status %d %s", sessionID, got.Code, got.Body)
		}
	}
	coming, rest := make(chan struct{}), make(chan struct{})
	stops := readerFunc(func([]byte) (int, error) { close(coming); <-rest; return 0, io.EOF })
	var slow sync.WaitGroup
	slow.Go(func() {
		comes("slow", io.MultiReader(strings.NewReader(body[:len(body)-1]), stops, strings.NewReader(body[len(body)-1:])))
	})
	<-coming
	comes("quick", strings.NewReader(body))
	if opened := p.provider.opened.Load(); opened != 1 {
		t.Errorf("one turn has come and another is still coming, and the provider has %d requests", opened)
	}
	close(rest)
	slow.Wait()
	for _, r := range p.provider.requests() {
		if r.Body != body {
			t.Errorf("the provider got %d bytes of %d, or others", len(r.Body), len(body))
		}
	}
}

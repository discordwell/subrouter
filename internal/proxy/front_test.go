package proxy

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/session"
)

// laptop is box a with a front of its own, as a machine that people work on. ask
// sends it a turn from that machine, or with a client's token from another one.
func (p *pair) laptop(t *testing.T) (ask func(sessionID, token string, body io.Reader, extra http.Header) *httptest.ResponseRecorder) {
	t.Helper()
	server := p.a.server
	server.Front, server.FrontPin = server.NewFront(t.Context()), p.a.pin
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

// The daemon's list of sessions is what the status line and srq read. A chat
// that the front takes to a box never comes by the handler again.
func TestTheListSaysWhichBoxServesAChat(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	server := p.a.server
	server.Front = server.NewFront(t.Context())
	go server.Front.Run()
	recorder := httptest.NewRecorder()
	request := requestFromHere(http.MethodPost, "/v1/messages", strings.NewReader(claudeBody(10)))
	request.Header = claudeCodeHeaders()
	request.Header.Set("Authorization", "Bearer "+ownToken(p.a))
	server.Handler().ServeHTTP(recorder, request)
	// A chat that had to leave an account of this machine is still pinned to the next one
	// here. A restart forgets where the chat was sent, and a reset of that account is not
	// to be used for it.
	if _, err := server.Sessions.Put("claude", "cc-session", "ann", ""); err != nil {
		t.Fatal(err)
	}
	server.clearHoldElsewhere("claude:cc-session", nil)
	markIdle(server.ActiveSessions, "cc-session", time.Minute)
	if server.autoResetWarmSessionOn(accounts.Account{ID: "ann", Provider: accounts.ProviderClaude}) {
		t.Error("the chat counts as one of ann's")
	}
	if account, _, _ := server.warmHere("claude", "cc-session"); account != "" {
		t.Errorf("another box is told that the chat lives here, on %s", account)
	}
	for _, view := range server.sessionViews() {
		if view.SessionID == "cc-session" && view.ServedBy == "remote" && view.ServedPeer == "b" && view.ServedAccount == "bee" {
			return
		}
	}
	t.Errorf("status %d, and the list is %+v\n%s", recorder.Code, server.sessionViews(), p.logged())
}

// A box that has handed a chat to another one waits for that when it is away, and
// so did the turns of a front that had seen the other box gone for hours
// (2026-12-22).
func TestABoxLetsGoOfAChatThatHasLeft(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	defer client.CloseIdleConnections()
	turn := func(headers http.Header) *http.Response {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, p.a.front.URL+"/v1/messages", strings.NewReader(claudeBody(100)))
		if err != nil {
			t.Fatal(err)
		}
		request.Header = claudeCodeHeaders()
		request.Header.Set("Authorization", "Bearer "+p.token)
		request.Header.Set(relay.FrontHeader, "1")
		for name, values := range headers {
			request.Header[name] = values
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return response
	}
	if got := turn(http.Header{relay.ReachesHeader: {p.b.pin}}); got.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("status %d: b's account was to be the better one\n%s", got.StatusCode, p.logged())
	}
	for _, srv := range []*httptest.Server{p.b.front, p.b.back} {
		srv.CloseClientConnections()
		srv.Close()
	}
	if got := turn(http.Header{relay.ReachesHeader: {""}, relay.LeftHeader: {"1"}}); got.StatusCode != http.StatusOK || p.provider.last(t).Token != "tok-ann" {
		t.Errorf("status %d %v on %s, want this box's own account\n%s", got.StatusCode, got.Header, p.provider.last(t).Token, p.logged())
	}
}

// A box that had placed a chat on another one said "later" while that was away. A
// front in whose book the chat still lived here waited for this box, and this box
// for the other one: four times eight minutes, and no end (2026-12-23).
func TestABoxHasNoFrontWaitForAnotherBox(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	box := p.a.server.PublicHandler()
	turn := func(body, reaches string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		request.Header, request.RemoteAddr = claudeCodeHeaders(), "203.0.113.4:5000"
		request.Header.Set("Authorization", "Bearer "+p.token)
		request.Header.Set(relay.FrontHeader, "1")
		request.Header.Set(relay.ReachesHeader, reaches)
		recorder := httptest.NewRecorder()
		box.ServeHTTP(recorder, request)
		return recorder
	}
	if got := turn(claudeBody(10), p.b.pin); got.Code != http.StatusMisdirectedRequest {
		t.Fatalf("status %d: b's account was to be the better one\n%s", got.Code, p.logged())
	}
	for _, srv := range []*httptest.Server{p.b.front, p.b.back} {
		srv.CloseClientConnections()
		srv.Close()
	}
	if got := turn(claudeBody(10), p.b.pin); got.Header().Get(relay.GoToHeader) != p.b.pin || got.Header().Get(relay.ReasonHeader) == relay.ReasonPlaced {
		t.Errorf("a front that knows the other box: status %d %v, want it told that the chat lives there\n%s", got.Code, got.Header(), p.logged())
	}
	held := &p.a.peer().delegations
	held.mu.Lock()
	for key, hold := range held.entries {
		hold.Until = hold.Until.Add(-10 * time.Minute) // since its last answer
		held.entries[key] = hold
	}
	held.mu.Unlock()
	if got := turn(claudeBody(10), ""); got.Header().Get(relay.AgainHeader) == "" {
		t.Errorf("a front that does not reach the other box: status %d %v, want it to wait while the chat's cache is there\n%s", got.Code, got.Header(), p.logged())
	}
	if got := turn(shortCacheBody, ""); got.Code != http.StatusOK || p.provider.last(t).Token != "tok-ann" {
		t.Errorf("its cache there is gone: status %d %v, want this box's own account\n%s", got.Code, got.Header(), p.logged())
	}
}

const shortCacheBody = `{"model":"claude-opus-5-6","stream":true,"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"x"}]}`

// A client reaches this box and not the one that has room, so this one passes the
// turn on. The answer there may take as long to begin as the provider thinks: a
// limit of 30 seconds had the turn sent twice, or refused (2026-12-22).
func TestATurnThatIsPassedOnHasTimeToBegin(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	server := p.a.server
	server.Front, server.FrontPin = server.NewFront(t.Context()), p.a.pin
	p.a.peer().client.Transport.(*http.Transport).ResponseHeaderTimeout = 20 * time.Millisecond // the old way's
	p.provider.setAnswer(func(providerRequest, http.ResponseWriter) bool {
		time.Sleep(200 * time.Millisecond)
		return false
	})
	for _, sessionID := range []string{"s1", ""} {
		before := len(p.provider.requests())
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(claudeBody(10)))
		request.Header, request.RemoteAddr = claudeCodeHeaders(), "203.0.113.4:5000"
		request.Header.Del("X-Claude-Code-Session-Id")
		if sessionID != "" {
			request.Header.Set("X-Claude-Code-Session-Id", sessionID)
		}
		request.Header.Set("Authorization", "Bearer "+p.token)
		request.Header.Set(relay.FrontHeader, "1")
		request.Header.Set(relay.ReachesHeader, "")
		recorder := httptest.NewRecorder()
		server.PublicHandler().ServeHTTP(recorder, request)
		if n := len(p.provider.requests()) - before; recorder.Code != http.StatusOK || n != 1 {
			t.Errorf("the chat %q: status %d %s after %d requests to the provider\n%s", sessionID, recorder.Code, recorder.Body, n, p.logged())
		}
	}
}

// A box serves Fable as Opus once no account has any left. A front that runs alone
// leaves that to it. One with a daemon behind it sees more accounts than the box,
// and asks them first.
func TestFableBecomesOpusWhereNobodyElseCanHaveIt(t *testing.T) {
	noFable := strings.TrimSuffix(boxUsage(20), "}") + `,"seven_day_oauth_apps":{"utilization":100,"resets_at":"` + time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339) + `"}}`
	for _, front := range []string{"1", relay.FrontDecides} {
		p := newPair(t, map[string]string{"ann": noFable}, map[string]string{"bee": noFable}, nil, nil)
		box := p.a.server
		box.PeerSet = nil // it is about this box alone
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(strings.Replace(claudeBody(10), "claude-opus-5-6", "claude-fable-5-2", 1)))
		request.Header, request.RemoteAddr = claudeCodeHeaders(), "203.0.113.4:5000"
		request.Header.Set("Authorization", "Bearer "+p.token)
		request.Header.Set(relay.FrontHeader, front)
		request.Header.Set(relay.ReachesHeader, "")
		recorder := httptest.NewRecorder()
		box.PublicHandler().ServeHTTP(recorder, request)
		asked := p.provider.requests()
		if alone := front == "1"; alone && (recorder.Code != http.StatusOK || !strings.Contains(asked[len(asked)-1].Body, "claude-opus")) ||
			!alone && (recorder.Code != http.StatusServiceUnavailable || len(asked) > 0) {
			t.Errorf("a front that says %q: status %d %s after %d requests to the provider\n%s", front, recorder.Code, recorder.Body, len(asked), p.logged())
		}
	}
}

// The other box may be running a turn that was passed on when its connection
// breaks. This box forgets that with its answer, so it must not say "again",
// and not send the front there either: a chat with two main models is passed on by
// this daemon though the front reaches that box too, and ran twice (2026-12-26).
func TestATurnThatAnotherBoxMayRunIsNotAskedForAgain(t *testing.T) {
	for name, c := range map[string]struct {
		idle            time.Duration
		models, reaches bool
	}{
		"a warm chat":             {},
		"one whose cache is gone": {idle: 10 * time.Minute},
		"a warm chat with two models, and the front reaches its box":             {models: true, reaches: true},
		"one with two models whose cache is gone, and the front reaches its box": {idle: 10 * time.Minute, models: true, reaches: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
			server := p.a.server
			server.Front, server.FrontPin = server.NewFront(t.Context()), p.a.pin
			shortCache := `{"cache_control":{"type":"ephemeral"},` + claudeBody(10)[1:]
			reaches := ""
			turn := func() *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(shortCache))
				request.Header, request.RemoteAddr = claudeCodeHeaders(), "203.0.113.4:5000"
				request.Header.Set("Authorization", "Bearer "+p.token)
				request.Header.Set(relay.FrontHeader, "1")
				request.Header.Set(relay.ReachesHeader, reaches)
				recorder := httptest.NewRecorder()
				server.PublicHandler().ServeHTTP(recorder, request)
				return recorder
			}
			if got := turn(); got.Code != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
				t.Fatalf("status %d: the chat was to live on b\n%s", got.Code, p.logged())
			}
			if c.reaches {
				reaches = p.b.pin
			}
			if c.models {
				for _, model := range []string{agentclaude.FableFeature, agentclaude.OpusFeature} {
					if _, err := server.Sessions.NoteMainModel("claude", "cc-session", model, session.Place{}); err != nil {
						t.Fatal(err)
					}
					if err := server.Sessions.NoteAnswered("claude", "cc-session", time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				if !server.remembersModels("claude", "cc-session") {
					t.Fatal("the chat has one model only")
				}
			}
			for _, pool := range server.peers() {
				pool.delegations.clear("claude:cc-session")
				pool.delegations.set("claude:cc-session", time.Now().Add(-c.idle), PeerHoldIdleTTL, "bee", pool.name())
				pool.delegations.answered("claude:cc-session", time.Now().Add(-c.idle))
			}
			p.provider.setAnswer(func(providerRequest, http.ResponseWriter) bool {
				p.b.back.CloseClientConnections()
				return false
			})
			before := len(p.provider.requests())
			got := turn()
			if n := len(p.provider.requests()) - before; n != 1 || got.Code < 500 || got.Header().Get(relay.AgainHeader) != "" {
				t.Errorf("status %d %v after %d requests to the provider, want a failure that only the client tries again\n%s", got.Code, got.Header(), n, p.logged())
			}
		})
	}
}

// A restart forgets which box a chat with two main models is on. The files say where it
// was sent and when it was answered last, and it is that answer that keeps the cache.
func TestAChatWithTwoModelsKeepsItsBoxOverARestart(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	server := p.a.server
	server.Front = server.NewFront(t.Context())
	path := filepath.Join(t.TempDir(), "sessions.json")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	before, err := session.NewStore(path)
	must(err)
	_, err = before.NoteMainModel("claude", "cc-session", agentclaude.FableFeature, session.Place{})
	must(err)
	must(before.NoteAnswered("claude", "cc-session", time.Now().Add(-20*time.Minute)))
	_, err = before.NoteMainModel("claude", "cc-session", agentclaude.OpusFeature, session.Place{})
	must(err)
	must(before.Choose("claude", "cc-session", session.Chosen{Place: session.Place{Account: "bee", On: server.peers()[0].name()}}))
	must(before.SaveAtOnce())
	written, err := os.ReadFile(path)
	must(err)
	longAgo := regexp.MustCompile(`"since":\s*"[^"]*"`).ReplaceAll(written, []byte(`"since":"`+time.Now().Add(-90*time.Minute).Format(time.RFC3339Nano)+`"`))
	if bytes.Equal(longAgo, written) {
		t.Fatalf("no choice is written down:\n%s", written)
	}
	must(os.WriteFile(path, longAgo, 0o600))
	server.Sessions, err = session.NewStore(path)
	must(err)

	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(claudeBody(10)))
	request.Header = claudeCodeHeaders()
	start := server.startOf(request)
	if _, hold, held := server.peerHold("claude:cc-session"); start != relay.ViaHere || !held || hold.Account != "bee" {
		t.Errorf("answered 20 minutes ago at b, and after a restart it starts at %v with the account %q", start, hold.Account)
	}
}

// A front numbers its turns and asks a box whether it has one. The number stays
// between them, and the box answers only who may send it turns.
func TestABoxKnowsATurnByItsNumber(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableCompression: true}}
	defer client.CloseIdleConnections()
	do := func(method, path, token string, body io.Reader, headers ...string) *http.Response {
		t.Helper()
		request, err := http.NewRequest(method, p.b.front.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		request.Header = claudeCodeHeaders()
		request.Header.Set("Authorization", "Bearer "+token)
		for i := 0; i < len(headers); i += 2 {
			request.Header.Set(headers[i], headers[i+1])
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return response
	}
	turn := func(number string) *http.Response {
		headers := []string{relay.ReachesHeader, "", relay.FrontHeader, "1"}
		if number != "" {
			headers = append(headers, relay.NumberHeader, number)
		}
		return do(http.MethodPost, "/v1/messages", p.token, strings.NewReader(claudeBody(100)), headers...)
	}
	has := func(token, question string) string {
		return do(http.MethodGet, "/_subrouter/ready", token, nil, relay.HasHeader, question).Header.Get(relay.HasHeader)
	}

	const ran, late = "NUMBER-OF-ONE-THAT-RAN", "NUMBER-OF-ONE-THAT-IS-LATE"
	answer := turn(ran)
	worker := answer.Header.Get(relay.WorkerHeader)
	if answer.StatusCode != http.StatusOK || worker == "" {
		t.Fatalf("status %d by the process %q\n%s", answer.StatusCode, worker, p.logged())
	}
	got := p.provider.last(t)
	if told := fmt.Sprint(got.Path, got.Header, got.Body); strings.Contains(strings.ToLower(told), "x-subrouter") || strings.Contains(told, ran) || strings.Contains(told, worker) {
		t.Errorf("the provider is told: %s", told)
	}
	if got := has(p.token, worker+" "+ran+" 5000"); got != "ended" {
		t.Errorf("of a turn that ran the box says %q", got)
	}
	if got := has("somebody", worker+" "+late+" 5000"); got != "" {
		t.Errorf("a stranger is told %q", got)
	}
	if got := has(p.token, "another-process "+late+" 5000"); got != "unknown" {
		t.Errorf("of a turn that went to another process it says %q", got)
	}
	if got := has(p.token, worker+" "+late+" 5000"); got != "no" {
		t.Errorf("of a turn that never came it says %q", got)
	}
	if got := turn(""); got.StatusCode != http.StatusOK || p.provider.last(t).Body == "" {
		t.Errorf("a front of an older build gives no number: status %d", got.StatusCode)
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

// Of a turn that has stopped coming a box says "no", and the front sends it again.
// If it comes after all, it does not run, and the front is told so once more: it
// may never have heard the "no". One that comes slowly is still coming.
func TestATurnThatComesLateOrSlowly(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	body, turns := claudeBody(100), p.b.server.Lifecycle.turns
	has := func(number string) string { return turns.Has(turns.Worker() + " " + number + " 5000") }
	comes := func(number string, body io.Reader) *httptest.ResponseRecorder {
		return p.comesToB(int64(len(claudeBody(100))), body, relay.NumberHeader, number)
	}
	ran := func() int { return len(p.provider.requests()) }
	takenBack := func(when string, got *httptest.ResponseRecorder) {
		t.Helper()
		if got.Code < 500 || got.Header().Get(relay.AgainHeader) != "taken_back" || ran() > 0 {
			t.Errorf("%s: status %d %v, and the provider got %d turns, want the front told to send it again", when, got.Code, got.Header(), ran())
		}
	}

	if said := has("late"); said != "no" {
		t.Fatalf("of a turn that never came the box says %q", said)
	}
	unread := &countedReader{Reader: strings.NewReader(body)}
	if takenBack("it comes after all", comes("late", unread)); unread.read > 0 {
		t.Errorf("the box took in %d bytes of a turn that it won't run", unread.read)
	}

	stops := readerFunc(func([]byte) (int, error) { // until the box says "no", which it does after five seconds without a byte
		for deadline := time.Now().Add(30 * time.Second); has("stuck") != "no"; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				return 0, errors.New("the box waits for the rest of a turn for ever")
			}
		}
		return 0, io.EOF
	})
	takenBack("its second half comes after all", comes("stuck", io.MultiReader(strings.NewReader(body[:20]), stops, strings.NewReader(body[20:]))))

	var pieces []io.Reader
	for from := 0; from < len(body); from += len(body)/4 + 1 {
		pause := readerFunc(func([]byte) (int, error) {
			time.Sleep(2 * time.Second)
			if said := has("slow"); said != "running" {
				t.Errorf("of a turn that is still coming the box says %q", said)
			}
			return 0, io.EOF
		})
		pieces = append(pieces, pause, strings.NewReader(body[from:min(from+len(body)/4+1, len(body))]))
	}
	if got := comes("slow", io.MultiReader(pieces...)); got.Code != http.StatusOK || ran() != 1 {
		t.Errorf("a turn that comes slowly: status %d %s", got.Code, got.Body)
	}
}

// 2026-12-27: chats of 5 to 25 MB came over a thin line. The box opened the request to the
// provider when a chat began to come, and the provider closes a connection on which nothing
// follows the head for 15 seconds. So 83 turns in two hours failed there and went again. Four
// of them held every place for a large upload, and 18 other turns waited 30 seconds for one.
func TestATurnThatIsStillComingOpensNothingAtTheProvider(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	body := claudeBody(largeUploadMinBytes)
	comes := func(sessionID string, from io.Reader) {
		got := p.comesToB(int64(len(body)), from, "Expect", "100-continue", "X-Subrouter-Session", sessionID, "X-Subrouter-Model", "claude-opus-5-6")
		if got.Code != http.StatusOK {
			t.Errorf("the turn of %s: status %d %s", sessionID, got.Code, got.Body)
		}
	}
	var coming, turns sync.WaitGroup
	rest := make(chan struct{})
	for i := range maxLargeUploads {
		coming.Add(1)
		stops := readerFunc(func([]byte) (int, error) { coming.Done(); <-rest; return 0, io.EOF })
		turns.Go(func() {
			comes(fmt.Sprint("slow-", i), io.MultiReader(strings.NewReader(body[:len(body)-1]), stops, strings.NewReader(body[len(body)-1:])))
		})
	}
	coming.Wait()
	began := time.Now()
	if comes("quick", strings.NewReader(body)); time.Since(began) > largeUploadMaxWait/2 {
		t.Errorf("a turn that had come waited %v for those that had not", time.Since(began))
	}
	if opened := p.provider.opened.Load(); opened != 1 {
		t.Errorf("one turn has come and %d are still coming, and the provider has %d requests", maxLargeUploads, opened)
	}
	close(rest)
	turns.Wait()
	for _, r := range p.provider.requests() {
		if r.Body != body {
			t.Errorf("the provider got %d bytes of %d, or others", len(r.Body), len(body))
		}
	}
}

// A worker that the next one has replaced sends the turns that wait in its front
// there.
func TestALeavingWorkersFrontLetsItsTurnsGo(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	server := p.a.server
	server.Front, server.FrontPin = server.NewFront(t.Context()), p.a.pin
	go server.Front.Run()
	turn := func() *httptest.ResponseRecorder {
		request := requestFromHere(http.MethodPost, "/v1/messages", strings.NewReader(claudeBody(10)))
		request.Header = claudeCodeHeaders()
		request.Header.Set("Authorization", "Bearer "+ownToken(p.a))
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		return recorder
	}
	if got := turn(); got.Code != http.StatusOK || p.provider.last(t).Token != "tok-bee" {
		t.Fatalf("status %d: the chat was to live on b\n%s", got.Code, p.logged())
	}
	for _, srv := range []*httptest.Server{p.b.front, p.b.back} {
		srv.CloseClientConnections()
		srv.Close()
	}
	waits := make(chan *httptest.ResponseRecorder)
	go func() { waits <- turn() }()
	for server.Front.Room.Waiting() == 0 {
		select {
		case got := <-waits:
			t.Fatalf("it did not wait: status %d %s", got.Code, got.Body)
		case <-time.After(10 * time.Millisecond):
		}
	}
	server.Lifecycle.Retire()
	if got := <-waits; got.Code != http.StatusBadGateway || !strings.Contains(got.Body.String(), "restarting") {
		t.Errorf("status %d %s", got.Code, got.Body)
	}
}

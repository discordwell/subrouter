package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accesstoken"
)

// laptopAndBox is a person's daemon, a, whose turns are held as at home, and
// its box, b.
type laptopAndBox struct {
	*pair
	tokens string // b's list of tokens
	home   string // where the person's agents go
}

func newLaptopAndBox(t *testing.T, claudeA, claudeB map[string]string, codexA, codexB []string) laptopAndBox {
	t.Helper()
	p := newPair(t, claudeA, claudeB, codexA, codexB)
	p.a.server.Hold = holdTestPolicy(20 * time.Second)
	p.a.server.Hold.maxBackoff = 200 * time.Millisecond
	p.token = p.a.server.LocalProxyToken
	home := httptest.NewServer(p.a.server.Handler())
	t.Cleanup(home.Close)
	return laptopAndBox{p, accesstoken.PathIn(p.b.dir), home.URL}
}

// forget has the box know no token until the returned func is called.
func (l laptopAndBox) forget(t *testing.T) (remember func()) {
	t.Helper()
	list, err := os.ReadFile(l.tokens)
	if err != nil {
		t.Fatal(err)
	}
	write := func(text []byte) {
		if err := os.WriteFile(l.tokens, text, 0o600); err != nil {
			t.Error(err)
		}
	}
	write([]byte(`{"tokens":[]}`))
	return func() { write(list) }
}

// lasts has the box refuse the token for longer than a moment already.
func (l laptopAndBox) lasts() {
	l.a.peer().refusal.Heard(http.StatusUnauthorized, http.Header{}, time.Now().Add(-2*time.Minute))
}

func (l laptopAndBox) lastOn(t *testing.T) string { return l.provider.last(t).Token }

// A box that forgets the laptop's token for a moment, as while its list is
// written anew, refuses with a 401. The agent read that as its own login's and
// changed to another. Its chat waits for the box now, and a new one goes on.
func TestABoxThatForgetsTheTokenForAMomentMovesNoChat(t *testing.T) {
	l := newLaptopAndBox(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)},
		nil, []string{"cody@example.com"})
	if got := l.claude(t, l.home, "s1", nil); got.status != http.StatusOK || l.lastOn(t) != "tok-bee" {
		t.Fatalf("the first turn: %d on %s\n%s", got.status, l.lastOn(t), l.logged())
	}
	if got := l.codex(t, l.home, "c1"); got.status != http.StatusOK {
		t.Fatalf("Codex's first turn: %d %s", got.status, got.body)
	}

	remember := l.forget(t)
	if got := l.claude(t, l.home, "new", nil); got.status != http.StatusOK || l.lastOn(t) != "tok-ann" {
		t.Errorf("a new chat: %d %s on %s, want this machine's own account", got.status, got.body, l.lastOn(t))
	}
	time.AfterFunc(time.Second, remember)
	if got := l.claude(t, l.home, "s1", nil); got.status != http.StatusOK || l.lastOn(t) != "tok-bee" {
		t.Errorf("the warm chat: %d %s on %s, want its own account\n%s", got.status, got.body, l.lastOn(t), l.logged())
	}

	remember = l.forget(t)
	time.AfterFunc(time.Second, remember)
	if got := l.codex(t, l.home, "c1"); got.status != http.StatusOK {
		t.Errorf("a warm Codex chat: %d %s", got.status, got.body)
	}
	remember = l.forget(t)
	time.AfterFunc(time.Second, remember)
	if got := l.codex(t, l.home, "c2"); got.status != http.StatusOK {
		t.Errorf("a new Codex chat that the box alone can serve: %d %s\n%s", got.status, got.body, l.logged())
	}
}

// After a minute nobody waits: each turn goes on with this machine's own
// account, and the chat goes home with the first one that the box takes.
func TestATurnDoesNotWaitForABoxThatKeepsRefusingTheToken(t *testing.T) {
	l := newLaptopAndBox(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	l.claude(t, l.home, "s1", nil)
	remember := l.forget(t)
	l.lasts()
	for range 2 {
		began := time.Now()
		if got := l.claude(t, l.home, "s1", nil); got.status != http.StatusOK || l.lastOn(t) != "tok-ann" || time.Since(began) > 5*time.Second {
			t.Errorf("%d %s on %s after %v\n%s", got.status, got.body, l.lastOn(t), time.Since(began), l.logged())
		}
	}
	remember()
	if got := l.claude(t, l.home, "s1", nil); got.status != http.StatusOK || l.lastOn(t) != "tok-bee" {
		t.Errorf("once the box takes the token again: %d on %s, want the chat back home", got.status, l.lastOn(t))
	}
}

// Another box takes the turn that one refused for the token: the refusal costs
// none of the tries that a turn has, and none of the first box's other accounts
// is tried.
func TestAnotherBoxTakesTheTurn(t *testing.T) {
	closed := newContractBox(t, eligibleBoxAccount("acct-a"), eligibleBoxAccount("acct-b"), eligibleBoxAccount("acct-c"))
	open := newContractBox(t, eligibleBoxAccount("acct-d"))
	closed.turnStatus = http.StatusUnauthorized
	rig := newHoldRig(t, holdRigOptions{hold: holdTestPolicy(5 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
		peers: []*RemotePool{closed.pool, open.pool}})
	response, body, err := rig.turn(t, t.Context(), nil)
	if err != nil || response.StatusCode != http.StatusOK || len(open.seen()) != 1 || len(closed.seen()) > 1 {
		t.Errorf("%v %q, %v: %d tries at the box that refuses, %d turns at the other", response, body, err, len(closed.seen()), len(open.seen()))
	}
}

// Nobody can serve the turn: a 503, which is tried again, says that the box and
// this machine disagree. The login is not named, neither the client's nor the
// provider's.
func TestARefusalNamesTheBoxThatDoesNotTakeTheToken(t *testing.T) {
	l := newLaptopAndBox(t, nil, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, []string{"cody@example.com"})
	l.claude(t, l.home, "s1", nil)
	l.codex(t, l.home, "c1")
	l.forget(t)
	l.lasts()
	want := func(turn string, got turnResult) {
		t.Helper()
		if got.status != http.StatusServiceUnavailable || !strings.Contains(got.body, `"b"`) || !strings.Contains(got.body, "sr peer add") {
			t.Errorf("%s: %d %q\n%s", turn, got.status, got.body, l.logged())
		}
		for _, word := range []string{"revoked", "oauth", "expired", "unauthorized"} {
			if strings.Contains(strings.ToLower(got.body), word) {
				t.Errorf("%s: %q says %q, which Claude Code takes for its own login", turn, got.body, word)
			}
		}
	}
	want("a warm Claude chat", l.claude(t, l.home, "s1", nil))
	want("a new Claude chat", l.claude(t, l.home, "s2", nil))
	want("a pinned one", l.claude(t, l.home, "s3", http.Header{"X-Subrouter-Account": {"bee"}}))
	want("one try only", l.claude(t, l.home, "s1", http.Header{"X-Subrouter-No-Retry": {"0"}}))
	want("a warm Codex chat", l.codex(t, l.home, "c1"))
	want("a new Codex chat", l.codex(t, l.home, "c2"))
	for _, chat := range []string{"c1", "c3"} {
		header := codexHeaders()
		header.Set("Session-Id", chat)
		header.Set("Authorization", "Bearer "+l.token)
		_, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(l.home, "http")+"/backend-api/codex/responses", header)
		if response == nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		want("a Codex socket of "+chat, turnResult{response.StatusCode, response.Header, string(body)})
	}
	// A client machine learns no box's name.
	guest := l.a.mint(t, "guest", accesstoken.RoleMembership)
	l.token = guest
	got := l.claude(t, l.home, "g1", nil)
	if got.status != http.StatusServiceUnavailable || strings.Contains(got.body, `"b"`) || !strings.Contains(got.body, "token") {
		t.Errorf("a client machine: %d %q", got.status, got.body)
	}
}

// A provider that refuses the box's own account is another case: the refusal
// names the login, and says nothing of the token between the machines.
func TestAProvidersRefusalThroughABoxIsNotTheTokens(t *testing.T) {
	l := newLaptopAndBox(t, nil, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	l.provider.setAnswer(func(_ providerRequest, w http.ResponseWriter) bool {
		http.Error(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid"}}`, http.StatusUnauthorized)
		return true
	})
	for range 2 {
		got := l.claude(t, l.home, "s1", nil)
		if got.status != http.StatusServiceUnavailable || strings.Contains(got.body, "sr peer add") {
			t.Errorf("%d %q", got.status, got.body)
		}
	}
}

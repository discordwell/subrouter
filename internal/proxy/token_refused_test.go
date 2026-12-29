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
	waitsFor(20 * time.Second).on(&p.a.server)
	p.token = p.a.server.LocalProxyToken
	home := httptest.NewServer(p.a.server.Handler())
	t.Cleanup(home.Close)
	return laptopAndBox{p, accesstoken.PathIn(p.b.dir), home.URL}
}

func (l laptopAndBox) lastOn(t *testing.T) string { return l.provider.last(t).Token }

// Another box takes the turn that one refused for the token: the refusal costs
// none of the tries that a turn has, and none of the first box's other accounts
// is tried.
func TestAnotherBoxTakesTheTurn(t *testing.T) {
	closed := newContractBox(t, eligibleBoxAccount("acct-a"), eligibleBoxAccount("acct-b"), eligibleBoxAccount("acct-c"))
	open := newContractBox(t, eligibleBoxAccount("acct-d"))
	closed.turnStatus = http.StatusUnauthorized
	rig := newHoldRig(t, holdRigOptions{hold: waitsFor(5 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
		peers: []*RemotePool{closed.pool, open.pool}})
	response, body, err := rig.turn(t, t.Context(), nil)
	if err != nil || response.StatusCode != http.StatusOK || len(open.seen()) != 1 || len(closed.seen()) > 1 {
		t.Errorf("%v %q, %v: %d tries at the box that refuses, %d turns at the other", response, body, err, len(closed.seen()), len(open.seen()))
	}
}

// The box has refused the laptop's token for longer than a moment, and nobody else can serve: a 503, which is tried again, says that
// the box and this machine disagree. No word in it is one that Claude Code takes for its own login's end. A provider's refusal through
// the box is another case and says nothing of the token between the machines. (For a moment the chat waits: the story
// a-box-forgets-the-tokens-for-a-moment.)
func TestARefusalNamesTheBoxThatDoesNotTakeTheToken(t *testing.T) {
	l := newLaptopAndBox(t, nil, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, []string{"cody@example.com"})
	l.claude(t, l.home, "warm", nil)
	l.codex(t, l.home, "warm-codex")
	l.provider.setAnswer(func(_ providerRequest, w http.ResponseWriter) bool {
		http.Error(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid"}}`, http.StatusUnauthorized)
		return true
	})
	if got := l.claude(t, l.home, "warm", nil); got.status != http.StatusServiceUnavailable || strings.Contains(got.body, "sr box add") {
		t.Errorf("the provider refuses the box's account: %d %q", got.status, got.body)
	}

	if err := os.WriteFile(l.tokens, []byte(`{"tokens":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	l.a.peer().refusal.Heard(http.StatusUnauthorized, http.Header{}, time.Now().Add(-2*time.Minute))
	socket := func(chat string) turnResult {
		header := codexHeaders()
		header.Set("Session-Id", chat)
		header.Set("Authorization", "Bearer "+l.token)
		_, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(l.home, "http")+"/backend-api/codex/responses", header)
		if response == nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		return turnResult{response.StatusCode, response.Header, string(body)}
	}
	for turn, got := range map[string]turnResult{
		"a warm Claude chat":     l.claude(t, l.home, "warm", nil),
		"a new Claude chat":      l.claude(t, l.home, "new", nil),
		"a pinned one":           l.claude(t, l.home, "pinned", http.Header{"X-Subrouter-Account": {"bee"}}),
		"one try only":           l.claude(t, l.home, "warm", http.Header{"X-Subrouter-No-Retry": {"0"}}),
		"a warm Codex chat":      l.codex(t, l.home, "warm-codex"),
		"a new Codex chat":       l.codex(t, l.home, "new-codex"),
		"a socket of a warm one": socket("warm-codex"),
		"a socket of a new one":  socket("new-socket"),
	} {
		if got.status != http.StatusServiceUnavailable || !strings.Contains(got.body, `"b"`) || !strings.Contains(got.body, "sr box add") {
			t.Errorf("%s: %d %q\n%s", turn, got.status, got.body, l.logged())
		}
		for _, word := range []string{"revoked", "oauth", "expired", "unauthorized"} {
			if strings.Contains(strings.ToLower(got.body), word) {
				t.Errorf("%s: %q says %q", turn, got.body, word)
			}
		}
	}
	l.token = l.a.mint(t, "guest", accesstoken.RoleMembership)
	if got := l.claude(t, l.home, "guest", nil); got.status != http.StatusServiceUnavailable || strings.Contains(got.body, `"b"`) || !strings.Contains(got.body, "token") {
		t.Errorf("a client machine, which learns no box's name: %d %q", got.status, got.body)
	}
}

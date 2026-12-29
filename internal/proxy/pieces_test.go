package proxy

import (
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/discordwell/subrouter/internal/pieces"
	"github.com/discordwell/subrouter/internal/relay"
)

// pictures is so many bytes of a chat that nothing makes small, another one for each seed.
func pictures(seed uint64, size int) string {
	raw, random := make([]byte, size*3/4), rand.New(rand.NewPCG(seed, 1))
	for i := range raw {
		raw[i] = byte(random.Uint32())
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func chatOf(messages string) string {
	return `{"model":"claude-opus-5-6","stream":true,"messages":[{"role":"user","content":"` + messages + `"}]}`
}

// pausing is the two boxes and the front of a client's machine, whose chats all live on
// box b. sends has a chat go there whole, as after a pause, and is what crossed.
func pausing(t *testing.T) (p *pair, sends func(sessionID, body string) (crossed int64)) {
	t.Helper()
	p = newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	waitUntil(t, "the front to know what the boxes take", func() bool {
		return p.a.clients.bytes.Load() > 0 && p.b.clients.bytes.Load() > 0
	})
	return p, func(sessionID, body string) int64 {
		t.Helper()
		before, atA, header := p.b.clients.bytes.Load(), p.a.clients.bytes.Load(), claudeCodeHeaders()
		header.Set("X-Claude-Code-Session-Id", sessionID)
		got := p.post(t, p.address, "/v1/messages", body, header)
		if got.status != http.StatusOK || got.header.Get(relay.LacksHeader) != "" {
			t.Fatalf("status %d %s, and the client reads %q of the pieces\n%s", got.status, got.body, got.header.Get(relay.LacksHeader), p.logged())
		}
		if sent := p.provider.last(t).Body; sent != body {
			t.Fatalf("the provider got %d bytes of %d, or others", len(sent), len(body))
		}
		if crossed := p.a.clients.bytes.Load() - atA; crossed > mb/8 {
			t.Errorf("box a only said where the chat lives, and %d bytes went there", crossed)
		}
		return p.b.clients.bytes.Load() - before
	}
}

const mb = 1 << 20

// The owner, 2026-12-23: "send only what is new". And whatever crosses, the provider
// gets the agent's own bytes.
func TestAChatThatPausedSendsOnlyWhatIsNew(t *testing.T) {
	p, sends := pausing(t)
	old := pictures(1, 6*mb)
	if crossed := sends("s", chatOf(old)); crossed < 4*mb || crossed > 5*mb {
		t.Errorf("the first time %d bytes crossed", crossed)
	}
	if crossed := sends("s", chatOf(old+"and a word more")); crossed > mb/4 {
		t.Errorf("of a word more %d bytes crossed", crossed)
	}
	// Another chat, and its line breaks in the middle.
	p.b.clients.breaks.Store(4 * mb)
	if crossed := sends("t", chatOf(pictures(2, 8*mb))); p.b.clients.breaks.Load() != 0 || crossed > 7*mb {
		t.Errorf("over a line that broke after 4 MB %d bytes crossed for 6", crossed)
	}
	waitUntil(t, "the boxes to give back what the turns took", func() bool {
		status := p.b.server.bodyBudget().status()
		return status["turns"] == 0 && status["kept_bytes"] == 0 && status["for_later_bytes"] > 14*mb
	})
}

// What is kept is a help. It takes no turn's room, and the chat that comes back finds
// its own, though it is the oldest and other turns are open.
func TestWhatIsKeptTakesNoTurnsRoom(t *testing.T) {
	p, sends := pausing(t)
	kept := p.b.server.bodyBudget()
	kept.limit, kept.help = 17*mb, 8*mb
	old := pictures(1, 4*mb)
	sends("s", chatOf(old))
	sends("another", chatOf(pictures(2, 3*mb)))

	answer := make(chan struct{})
	open := sync.OnceFunc(func() { close(answer) })
	t.Cleanup(open)
	p.provider.setAnswer(func(r providerRequest, _ http.ResponseWriter) bool {
		if !strings.Contains(r.Body, "goes on") {
			<-answer
		}
		return false
	})
	var turns sync.WaitGroup
	opens := func(count int) {
		before := len(p.provider.requests())
		for i := range count {
			turns.Go(func() {
				header, name := claudeCodeHeaders(), before+i
				header.Set("X-Claude-Code-Session-Id", fmt.Sprint("open-", name))
				if got := p.post(t, p.address, "/v1/messages", chatOf(pictures(uint64(10+name), 3*mb)), header); got.status != http.StatusOK {
					t.Errorf("status %d %s, though no turn needs that room", got.status, got.body)
				}
			})
		}
		waitUntil(t, "the turns to be open", func() bool { return len(p.provider.requests()) == before+count })
	}
	opens(3)
	if crossed := sends("s", chatOf(old+"it goes on")); crossed > mb/4 {
		t.Errorf("of the oldest chat %d bytes crossed again", crossed)
	}
	opens(1)
	if now := kept.status(); now["kept_bytes"] < 12*mb || now["kept_bytes"]+now["for_later_bytes"] > now["limit_bytes"] {
		t.Errorf("open turns and what is kept beside them take more than the limit: %v", now)
	}
	open()
	turns.Wait()
	waitUntil(t, "no more to be kept than there is room for", func() bool { return kept.status()["for_later_bytes"] <= 8*mb })
}

// A turn for which there is no room is refused by its head. To read the body would be to
// ask for it.
func TestATurnWithoutRoomIsNotAskedForItsBody(t *testing.T) {
	p, _ := pausing(t)
	if budget := p.b.server.bodyBudget(); !budget.take(budget.limit) {
		t.Fatal("the room is taken already")
	}
	body := &countedReader{Reader: strings.NewReader(chatOf(pictures(1, mb)))}
	if got := p.comesToB(mb, body, "Expect", "100-continue"); got.Code != http.StatusServiceUnavailable || body.read > 0 {
		t.Errorf("status %d, and %d bytes were asked for", got.Code, body.read)
	}
}

// On 2026-12-27 a box without memory for one more turn had its refusal handed to the agent, which
// lost a try, though the front is there to wait.
func TestAFrontWaitsForABoxThatHasNoRoom(t *testing.T) {
	p, _ := pausing(t)
	budget := p.b.server.bodyBudget()
	if !budget.take(budget.limit) {
		t.Fatal("the room is taken already")
	}
	answer := make(chan turnResult, 1)
	go func() { answer <- p.post(t, p.address, "/v1/messages", chatOf(pictures(1, mb)), claudeCodeHeaders()) }()
	waitUntil(t, "the box to refuse the turn", func() bool { return strings.Contains(p.b.logs.String(), "turn refused") })
	budget.add(-budget.limit, -1)
	if got := <-answer; got.status != http.StatusOK {
		t.Errorf("the agent reads %d %s", got.status, got.body)
	}
}

// Beside the next worker there is no room for what the last one kept, and no chat comes
// back to it.
func TestAWorkerThatLeavesKeepsNoChat(t *testing.T) {
	p, sends := pausing(t)
	sends("s", chatOf(pictures(1, 2*mb)))
	kept := func() int64 { return p.b.server.bodyBudget().status()["for_later_bytes"] }
	waitUntil(t, "the box to keep the chat", func() bool { return kept() > 2*mb })
	p.b.server.Lifecycle.Retire()
	waitUntil(t, "the worker to drop it", func() bool { return kept() == 0 })
}

// A front that takes its list from one body and its pieces from another gets nothing
// run, and is told to send the turn again without a list.
func TestABodyThatIsNotAsNamedRunsNowhere(t *testing.T) {
	p, _ := pausing(t)
	body := chatOf(pictures(1, mb))
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	inPieces(request, body)
	other := []byte(strings.Replace(body, "opus", "opas", 1))
	got := p.comesToB(-1, pieces.NewParcel(pieces.Cut(other), other), relay.PackedHeader, request.Header.Get(relay.PackedHeader), relay.PiecesHeader, request.Header.Get(relay.PiecesHeader))
	if got.Code < 500 || got.Header().Get(relay.AgainHeader) != relay.NotAsNamed || len(p.provider.requests()) > 0 {
		t.Errorf("status %d, again %q, and the provider got %d requests", got.Code, got.Header().Get(relay.AgainHeader), len(p.provider.requests()))
	}
}

// Several people can share a token. None learns from what crosses what another one sent.
func TestABoxKeepsWhatEachClientSentApart(t *testing.T) {
	p, _ := pausing(t)
	body := chatOf(pictures(1, mb))
	for i, name := range []string{"ann", "bob", "bob"} {
		request := httptest.NewRequest(http.MethodPost, "/", nil)
		inPieces(request, body)
		if got := p.comesToB(-1, request.Body, relay.PackedHeader, request.Header.Get(relay.PackedHeader), relay.PiecesHeader, request.Header.Get(relay.PiecesHeader), ClientNameHeader, name); got.Code != http.StatusOK {
			t.Fatalf("status %d %s", got.Code, got.Body)
		}
		want := int64(min(i+1, 2) * len(body)) // one for each client
		waitUntil(t, fmt.Sprintf("%d bytes to be kept", want), func() bool { return p.b.server.bodyBudget().status()["for_later_bytes"] == want })
	}
}

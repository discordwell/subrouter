package proxy

import (
	"encoding/base64"
	"fmt"
	"io"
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

// pausing is the two boxes and the front of a client's machine, whose chats all live on box b. That a chat which goes on after a
// pause sends "only what is new" (the owner, 2026-12-23) is held by the story a-long-chat-pauses; here is what the box does with what it keeps for that.
func pausing(t *testing.T) *pair {
	t.Helper()
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{"bee": boxUsage(0)}, nil, nil)
	waitUntil(t, "the front to know what the boxes take", func() bool {
		return p.a.clients.bytes.Load() > 0 && p.b.clients.bytes.Load() > 0
	})
	return p
}

// sends has a chat go to box b whole, as after a pause.
func (p *pair) sends(t *testing.T, chat, body string) turnResult {
	header := claudeCodeHeaders()
	header.Set("X-Claude-Code-Session-Id", chat)
	return p.post(t, p.address, "/v1/messages", body, header)
}

const mb = 1 << 20

// What is kept is a help. It takes no turn's room, and the chat that comes back finds its own, though it is the oldest and other
// turns are open. A process that leaves keeps none of it: beside the next one there is no room, and no chat comes back to it.
func TestWhatIsKeptTakesNoTurnsRoom(t *testing.T) {
	p := pausing(t)
	budget := p.b.server.bodyBudget()
	budget.limit, budget.help = 17*mb, 8*mb
	kept := func() int64 { return budget.status()["for_later_bytes"] }
	old := pictures(1, 4*mb)
	p.sends(t, "s", chatOf(old))
	p.sends(t, "another", chatOf(pictures(2, 3*mb)))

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
				name := before + i
				if got := p.sends(t, fmt.Sprint("open-", name), chatOf(pictures(uint64(10+name), 3*mb))); got.status != http.StatusOK {
					t.Errorf("status %d %s, though no turn needs that room", got.status, got.body)
				}
			})
		}
		waitUntil(t, "the turns to be open", func() bool { return len(p.provider.requests()) == before+count })
	}
	opens(3)
	before := p.b.clients.bytes.Load()
	got := p.sends(t, "s", chatOf(old+"it goes on"))
	if crossed := p.b.clients.bytes.Load() - before; got.status != http.StatusOK || crossed > mb/4 {
		t.Errorf("of the oldest chat %d bytes crossed again, and it is answered %d", crossed, got.status)
	}
	opens(1)
	if now := budget.status(); now["kept_bytes"] < 12*mb || now["kept_bytes"]+now["for_later_bytes"] > now["limit_bytes"] {
		t.Errorf("open turns and what is kept beside them take more than the limit: %v", now)
	}
	open()
	turns.Wait()
	waitUntil(t, "no more to be kept than there is room for", func() bool { return kept() > 0 && kept() <= 8*mb })
	p.b.server.Lifecycle.Retire()
	waitUntil(t, "the process that leaves to drop it", func() bool { return kept() == 0 })
}

// A turn for which there is no room is refused by its head, since to read the body would be to ask for it. Its front brings it
// again: on 2026-12-27 such a refusal went to the agent, which lost a try.
func TestATurnWithoutRoomIsRefusedByItsHeadAndWaitsAtItsFront(t *testing.T) {
	p := pausing(t)
	budget := p.b.server.bodyBudget()
	if !budget.take(budget.limit) {
		t.Fatal("the room is taken already")
	}
	body := &countedReader{Reader: strings.NewReader(chatOf(pictures(1, mb)))}
	if got := p.comesToB(mb, body, "Expect", "100-continue"); got.Code != http.StatusServiceUnavailable || body.read > 0 {
		t.Errorf("status %d, and %d bytes were asked for", got.Code, body.read)
	}
	refusals := func() int { return strings.Count(p.b.logs.String(), "turn refused") }
	answer, before := make(chan turnResult, 1), refusals()
	go func() { answer <- p.sends(t, "s", chatOf(pictures(1, mb))) }()
	waitUntil(t, "the box to refuse the turn of the front", func() bool { return refusals() > before })
	budget.add(-budget.limit, -1)
	if got := <-answer; got.status != http.StatusOK {
		t.Errorf("the agent reads %d %s", got.status, got.body)
	}
}

// inPiecesToB brings box b a body with the list of its pieces, and the pieces of another one if there is one.
func (p *pair) inPiecesToB(body, other string, header ...string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	inPieces(request, body)
	from := io.Reader(request.Body)
	if other != "" {
		from = pieces.NewParcel(pieces.Cut([]byte(other)), []byte(other))
	}
	return p.comesToB(-1, from, append(header, relay.PackedHeader, request.Header.Get(relay.PackedHeader), relay.PiecesHeader, request.Header.Get(relay.PiecesHeader))...)
}

// A front that takes its list from one body and its pieces from another gets nothing run, and is told to send the turn again
// without a list.
func TestABodyThatIsNotAsNamedRunsNowhere(t *testing.T) {
	p, body := pausing(t), chatOf(pictures(1, mb))
	got := p.inPiecesToB(body, strings.Replace(body, "opus", "opas", 1))
	if got.Code < 500 || got.Header().Get(relay.AgainHeader) != relay.NotAsNamed || len(p.provider.requests()) > 0 {
		t.Errorf("status %d, again %q, and the provider got %d requests", got.Code, got.Header().Get(relay.AgainHeader), len(p.provider.requests()))
	}
}

// Several people can share a token. None learns from what crosses what another one sent.
func TestABoxKeepsWhatEachClientSentApart(t *testing.T) {
	p, body := pausing(t), chatOf(pictures(1, mb))
	for i, name := range []string{"ann", "bob", "bob"} {
		if got := p.inPiecesToB(body, "", ClientNameHeader, name); got.Code != http.StatusOK {
			t.Fatalf("status %d %s", got.Code, got.Body)
		}
		want := int64(min(i+1, 2) * len(body)) // one for each client
		waitUntil(t, fmt.Sprintf("%d bytes to be kept", want), func() bool { return p.b.server.bodyBudget().status()["for_later_bytes"] == want })
	}
}

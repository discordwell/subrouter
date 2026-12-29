package proxy

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/session"
)

const askedChat = "5f3c1a20-0000-4000-8000-000000000001"

// askedOf is what the box's daemon tells a person on its machine about a chat.
func (b *pairBox) askedOf(t *testing.T, id string) ChatViews {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, ChatPath+"?id="+id, nil)
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()
	b.server.Handler().ServeHTTP(w, r)
	var views ChatViews
	if err := json.Unmarshal(w.Body.Bytes(), &views); w.Code != http.StatusOK || err != nil {
		t.Fatalf("%s: status %d, %v: %s", b.name, w.Code, err, w.Body)
	}
	return views
}

// lineOf is what the chat shows under its prompt on the box's machine.
func (b *pairBox) lineOf(t *testing.T, agent, id string) (line ChatLine) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, ChatLinePath+"?agent="+agent+"&id="+id, nil)
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()
	b.server.Handler().ServeHTTP(w, r)
	if err := json.Unmarshal(w.Body.Bytes(), &line); w.Code != http.StatusOK || err != nil {
		t.Fatalf("%s: status %d, %v: %s", b.name, w.Code, err, w.Body)
	}
	return line
}

func (b *pairBox) theChat(t *testing.T) *ChatView {
	t.Helper()
	views := b.askedOf(t, askedChat[:ChatIDMin])
	if len(views.Chats) != 1 || views.Chats[0].Chat != askedChat {
		t.Fatalf("%s knows %+v", b.name, views)
	}
	return views.Chats[0]
}

// Whichever machine is asked, it says where the chat is, since when, why, and
// where it was before.
func TestEveryDaemonSaysWhereAChatIsAndWhy(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 20*time.Hour)}, nil, nil)
	began := time.Now().Add(-time.Second)
	p.claude(t, p.address, askedChat, nil)
	for i := range 3 {
		p.claude(t, p.address, askedChat, http.Header{"X-Claude-Code-Agent-Id": {"agent" + string(rune('a'+i))}, "X-Claude-Code-Agent-Type": {"general-purpose"}})
	}
	for _, box := range []*pairBox{p.a, p.b} {
		got := box.theChat(t)
		if got.Account != "bee" || cmp.Or(got.On, box.name) != "b" || got.At.Before(began) || got.From.Account != "" || got.Left != "" || got.Told ||
			got.Why != "loses a full week in 19h, when its week rolls" || got.Subagents != 3 || got.SubagentsThere != 3 {
			t.Errorf("a new chat, asked at %s: %+v\n%s", box.name, got, p.logged())
		}
	}

	p.provider.setAnswer(func(r providerRequest, w http.ResponseWriter) bool {
		if r.Token == "tok-bee" {
			e2eRejected(w)
			return true
		}
		return false
	})
	if got := p.claude(t, p.address, askedChat, nil); got.status != http.StatusOK {
		t.Fatalf("status %d", got.status)
	}
	for _, box := range []*pairBox{p.a, p.b} {
		got := box.theChat(t)
		if got.Account != "ann" || cmp.Or(got.On, box.name) != "a" || got.From.Account != "bee" || cmp.Or(got.From.On, box.name) != "b" ||
			got.Left != "the provider refused a turn there" || got.Subagents != 3 || got.SubagentsThere != 0 {
			t.Errorf("moved at its limit, asked at %s: %+v\n%s", box.name, got, p.logged())
		}
	}
	if views := p.a.askedOf(t, "00000000"); len(views.Chats) != 0 || len(views.Unread) != 0 {
		t.Errorf("a chat that nobody knows: %+v", views)
	}
}

// The daemon that chose knows why. One that was only told says where the chat is,
// and nothing that it does not know. A pin that nobody recorded is told of too, and
// a peer's goes before one's own, on which its answers are noted as well.
func TestWhoeverChoseKnowsMost(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 20*time.Hour), "bob": usageRolling(0, 90*time.Hour)}, nil, nil)
	a, b := p.a.server.Sessions, p.b.server.Sessions
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pin := func(store *session.Store, account string) {
		t.Helper()
		_, err := store.Put("claude", askedChat, account, "")
		must(err)
		must(store.NoteAnswered("claude", askedChat, time.Now()))
	}
	choose := func(store *session.Store, account, on, why string, told bool) {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		must(store.Choose("claude", askedChat, session.Chosen{Place: session.Place{Account: account, On: on}, Why: why, Told: told}))
	}
	says := func(step, account, why string, told bool) {
		t.Helper()
		for _, box := range []*pairBox{p.a, p.b} {
			if box == p.b && step == "from before the records" {
				continue // a box does not have a laptop as its peer
			}
			if got := box.theChat(t); got.Account != account || got.Why != why || got.Told != told {
				t.Errorf("%s, asked at %s: %+v", step, box.name, got)
			}
		}
	}
	pin(b, "bee")
	pin(a, "ann")
	says("from before the records", "bee", "", true)
	choose(b, "bee", "", "", true)
	choose(a, "bee", "b", "bee is first", false)
	says("the laptop chose, the box was told", "bee", "bee is first", false)
	pin(b, "bob")
	choose(a, "bob", "b", "bob is first", false)
	choose(b, "bob", "", "", true) // by a clock that is a little ahead
	says("the box was told a moment later", "bob", "bob is first", false)
	pin(b, "bee")
	choose(b, "bee", "", "bee is next", false)
	says("the box went on by itself", "bee", "bee is next", false)
	choose(a, "bee", "b", "back on bee", false)
	p.b.back.Close()
	if views := p.a.askedOf(t, askedChat); len(views.Chats) != 1 || views.Chats[0].Account != "bee" || views.Chats[0].On != "b" || views.Unread["b"] == "" {
		t.Errorf("with the box silent: %+v", views)
	}

	// What the chat shows under its prompt: where it is, how that account stands, and where it was. Nobody else is asked for it.
	choose(a, "ann", "", "ann is next", false)
	line := p.a.lineOf(t, "claude", askedChat)
	if line.Account != "ann" || line.On != "" || line.Row == nil || line.Row.ID != "ann" || len(line.Row.Windows) == 0 ||
		line.From.Account != "bee" || line.From.On != "b" || line.Before == nil || line.Before.ID != "bee" {
		t.Errorf("the line of the chat: %+v\n%+v\n%+v", line.Chosen, line.Row, line.Before)
	}
	if line := p.a.lineOf(t, "codex", askedChat); line.Account != "" {
		t.Errorf("a chat of another agent has the same id: %+v", line.Chosen)
	}
}

// What a ranking says of the account that it chose is not said of the one that a
// failover then takes.
func TestAFailoverHasNoReasonForItsAccount(t *testing.T) {
	s, store, _, _ := e2eMeasuredServer(t, map[string]string{"ann": usageRolling(0, 20*time.Hour), "bee": usageRolling(0, 40*time.Hour)})
	if _, err := store.Put("claude", askedChat, "ann", ""); err != nil {
		t.Fatal(err)
	}
	placement := s.openPlacement("claude", askedChat)
	defer placement.end()
	_ = placement.choose(func(map[string]int) (placedAccount, error) {
		return placedAccount{key: "claude\x00ann"}, nil
	})
	placement.speaksFor("ann", "ann is first")
	for _, c := range []struct{ account, reason, why, left string }{
		{"ann", "", "ann is first", ""},
		{"bee", string(accountMoveUsageLimit), "", "it was at its limit"},
	} {
		s.chose("claude", askedChat, c.account, "", c.reason)
		if got, _ := store.Get("claude", askedChat); got.Chosen.Account != c.account || got.Chosen.Why != c.why || got.Chosen.Left != c.left {
			t.Errorf("on %s: %+v", c.account, got.Chosen)
		}
	}
}

// The record decides nothing, so a store that cannot be written (a full disk) costs
// a turn of a chat that is already here nothing but the note.
func TestATurnIsServedWithoutTheRecordOfItsChoice(t *testing.T) {
	box, dir := newTargetBox(t), filepath.Join(t.TempDir(), "store")
	store, err := session.NewStore(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	box.store, box.server.Sessions = store, store
	box.pin(t, askedChat, "roomy")
	markIdle(box.active, askedChat, warmSessionIdleTTL()+time.Minute)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := store.Choose("claude", askedChat, session.Chosen{Place: session.Place{Account: "steady"}}); err == nil {
		t.Skip("this user writes into a read-only directory (root), so the store cannot be made to fail")
	}
	if got := box.turn(t, askedChat, "roomy", nil); got.StatusCode != http.StatusOK || !slices.Equal(box.upstream.accounts(), []string{"roomy"}) {
		t.Errorf("status %d, sent to %v", got.StatusCode, box.upstream.accounts())
	}
	if !strings.Contains(box.logs.String(), "where a session went was not saved") {
		t.Errorf("the log does not say so:\n%s", box.logs.String())
	}
}

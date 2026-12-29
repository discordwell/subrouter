package proxy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tokencount"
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

// A chat that is older than the counting says since when its sum holds, also where all that it took before was at a daemon that has
// counted nothing of it since.
func TestTheSumOfAChatThatIsOlderThanTheCountingSaysSo(t *testing.T) {
	path, began := filepath.Join(t.TempDir(), "sessions.json"), time.Now().UTC().Add(-36*time.Hour)
	body, _ := json.Marshal(map[string]session.Assignment{"claude:quiet": {AgentType: "claude", SessionID: "quiet", AccountID: "a", CreatedAt: began, UpdatedAt: time.Now()},
		"claude:busy": {AgentType: "claude", SessionID: "busy", AccountID: "a", CreatedAt: began, UpdatedAt: time.Now()}})
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s := Server{Sessions: store}
	if _, err := store.Put("claude", "new", "a", ""); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{"busy", "new"} {
		s.noteSpent("claude", chat, "a", "claude-opus-5-6", tokencount.Usage{InputTokens: 10, OutputTokens: 1}, time.Now())
	}
	key := func(chat string) string { return session.ScopedSessionKey("claude", chat) }
	said := s.spentHere([]string{key("quiet"), key("busy"), key("new")})
	for chat, want := range map[string]struct {
		partly bool
		tokens int64
	}{"quiet": {true, 0}, "busy": {true, 11}, "new": {false, 11}} {
		if got := said[key(chat)]; len(got) != 1 || got[0].Since.IsZero() == want.partly || got[0].InputTokens+got[0].OutputTokens != want.tokens {
			t.Errorf("%s: %+v, want a sum of %d tokens that says since when: %v", chat, got, want.tokens, want.partly)
		}
	}
}

// Upstream's `sr sessions` showed what each chat took of which account, as Claude Code counted it. The daemons count it now, and a chat
// has lived on more than one: so whichever is asked adds up what all of them say, a subagent's turns too, and says of one that is
// silent that it does not know.
func TestEveryDaemonSaysWhatAChatTookOfEachAccount(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 20*time.Hour)}, nil, nil)
	const other = "7d3c1a20-0000-4000-8000-000000000002"
	p.claude(t, p.address, askedChat, nil)
	p.claude(t, p.address, askedChat, http.Header{"X-Claude-Code-Agent-Id": {"agenta"}, "X-Claude-Code-Agent-Type": {"general-purpose"}})
	p.claude(t, p.a.front.URL, other, nil) // through the daemon of a, so that a knows of it
	p.provider.setAnswer(func(r providerRequest, w http.ResponseWriter) bool {
		if r.Token == "tok-bee" && strings.Contains(r.Header.Get("X-Claude-Code-Session-Id"), askedChat) {
			e2eRejected(w)
			return true
		}
		return false
	})
	p.claude(t, p.address, askedChat, nil)
	price, _, _ := models.PriceOn("claude-opus-5-6", time.Now().UTC().Format(time.DateOnly))
	turn := (990*price.Read + 10*price.New + 42*price.Output) / 1e6
	took := func(box *pairBox) (said map[string]string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/_subrouter/sessions?spent=1", nil)
		r.RemoteAddr = "127.0.0.1:40000"
		r.Header.Set("Authorization", "Bearer admin")
		w := httptest.NewRecorder()
		box.server.Handler().ServeHTTP(w, r)
		var views []SessionView
		if err := json.Unmarshal(w.Body.Bytes(), &views); err != nil {
			t.Fatalf("%v: %s", err, w.Body)
		}
		said = map[string]string{}
		for _, view := range views {
			var each []string
			for _, s := range view.Spent {
				each = append(each, fmt.Sprintf("%s at %s: %d in, %d out, %.1f turns' price", s.Account, cmp.Or(s.On, box.name), s.InputTokens, s.OutputTokens, s.CostUSD/turn))
			}
			if view.ParentSessionID == "" {
				for _, box := range view.SpentUnread {
					each = append(each, box+" unread")
				}
				said[view.SessionID] = strings.Join(each, "; ")
			} else if len(each) > 0 {
				t.Errorf("a subagent's row at %s counts its turns again: %s", box.name, each)
			}
		}
		return said
	}
	// A box may have a subagent and know nothing of its chat.
	const lent, model = "9f3c1a20-0000-4000-8000-000000000003", "claude-opus-5-6"
	alone := subagentSessionID(lent, "agentb")
	for box, id := range map[*pairBox]string{p.a: lent, p.b: alone} {
		if _, err := box.server.Sessions.Put("claude", id, "it", ""); err != nil {
			t.Fatal(err)
		}
		box.server.noteSpent("claude", alone, "it", model, tokencount.Usage{InputTokens: 1000, CachedInputTokens: 990, OutputTokens: 42}, time.Now().Add(time.Duration(len(id))*time.Second))
	}
	if got := took(p.a)[lent]; got != "it at a: 1000 in, 42 out, 1.0 turns' price; it at b: 1000 in, 42 out, 1.0 turns' price" {
		t.Errorf("of a chat whose subagent also ran on a box: %s", got)
	}
	for _, box := range []*pairBox{p.a, p.b} {
		if got := took(box)[askedChat]; got != "bee at b: 2000 in, 84 out, 2.0 turns' price; ann at a: 1000 in, 42 out, 1.0 turns' price" {
			t.Errorf("%s says that the chat took %s\n%s", box.name, got, p.logged())
		}
	}
	// More chats than one answer of a box has room for.
	p.a.server.Sessions.SaveBehind()
	p.b.server.Sessions.SaveBehind()
	for n := range 3 * spentAsked {
		id := fmt.Sprintf("7d3c1a20-0000-4000-8000-%012d", 100+n)
		for _, box := range []*pairBox{p.a, p.b} {
			if _, err := box.server.Sessions.Put("claude", id, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		for account := range 4 {
			at := time.Now().Add(time.Duration(account) * time.Second)
			p.b.server.Sessions.Spend("claude", []string{id}, session.Spent{Place: session.Place{Account: fmt.Sprintf("somebody-%d@example.com", account)}, From: at, To: at, InputTokens: 123456789, OutputTokens: 7, CostUSD: 1. / 3})
		}
	}
	for id, said := range took(p.a) {
		if strings.Contains(said, "unread") || strings.HasSuffix(id, "100") && strings.Count(said, " at b: 123456789 in") != 4 {
			t.Errorf("of many chats, %s took %s", id, said)
		}
	}
	p.b.back.Close()
	if got := took(p.a); got[askedChat] != "ann at a: 1000 in, 42 out, 1.0 turns' price; b unread" || got[other] != "b unread" {
		t.Errorf("with the box gone: %q and %q", got[askedChat], got[other])
	}
	// A box from before 2026-12-29 takes the question for another one, and says nothing of it.
	older := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, whoseAnswer{}) }))
	defer older.Close()
	p.a.server.PeerSet.Take(config.Settings{Boxes: []config.Box{{Name: "older", Address: older.URL, Token: "a-token"}}})
	if got := took(p.a); !strings.HasSuffix(got[askedChat], "; older unread") {
		t.Errorf("with a box of an older build: %q", got[askedChat])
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

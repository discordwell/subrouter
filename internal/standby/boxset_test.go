package standby_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/internal/standby"
)

// A token file that somebody writes, repairs or takes away counts from then on, without a restart. One
// that is no use says so with a word (install-standby.sh reads file_missing, untested and ok), and its
// box is sent nothing.
func TestATokenFileCountsAsSoonAsItIsWritten(t *testing.T) {
	box := startBox(t, "a", nil)
	m := newMac(t, box).start(t, time.Hour)
	const file = "standby-tokens/a"
	path := filepath.Join(m.dir, file)
	for _, c := range []struct {
		name  string
		write func()
		want  standby.State
	}{
		{"none", func() {}, standby.StateFileMissing},
		{"others can read it", func() { m.file(t, file, box.token, 0o644) }, standby.StateFileMode},
		{"two words", func() { m.file(t, file, box.token+" "+box.token, 0o600) }, standby.StateFileMalformed},
		{"empty", func() { m.file(t, file, "\n", 0o600) }, standby.StateFileMalformed},
		{"longer than a token", func() { m.file(t, file, strings.Repeat("k", 5<<10), 0o600) }, standby.StateFileMalformed},
		{"a folder", func() { _ = os.Mkdir(path, 0o700) }, standby.StateFileUnreadable},
	} {
		m.file(t, file, box.token, 0o600)
		eventually(t, "a good file serves, before: "+c.name, func() bool { return m.state("a") == standby.StateOK && m.turn(t, "chat").body == "a" })
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		c.write()
		eventually(t, c.name+" shows "+string(c.want), func() bool { return m.state("a") == c.want })
		sent := box.turns()
		if why := m.turn(t, "chat").tryAgain(); why != "" || box.turns() != sent {
			t.Errorf("%s: %s; the box was sent %d turns, want 0", c.name, why, box.turns()-sent)
		}
		if err := os.Remove(path); err != nil && c.want != standby.StateFileMissing {
			t.Fatal(err)
		}
	}
	m.file(t, file, box.token, 0o600)
	eventually(t, "a good file serves once more", func() bool { return m.turn(t, "chat").body == "a" })
	box.revoke("srk_standin_of_today")
	m.file(t, file, "srk_standin_of_today", 0o600)
	eventually(t, "a new token in the place of one that the box takes no more serves", func() bool { return m.turn(t, "chat").body == "a" })
}

// sr box add and sr box rm change config.json under a stand-in that runs. A box that stays keeps what is
// known of it. One that takes commands alone, or that nothing pins, gets no turn.
func TestAChangedConfigCountsWithoutARestart(t *testing.T) {
	a, b := startBox(t, "a", nil), startBox(t, "b", nil)
	m := newMac(t, a, b)
	m.config(t, a.record())
	m.start(t, time.Hour)
	eventually(t, "a was tested", func() bool { return m.state("a") == standby.StateOK })

	commands, plain, unpinned := b.record(), b.record(), b.record()
	commands.Name, commands.Address, commands.Token, commands.AdminToken = "commands", "https://127.0.0.1:2", "", "srk_admin"
	plain.Name, plain.Address, plain.Pin = "plain", "http://127.0.0.1:1", ""
	unpinned.Name, unpinned.Address, unpinned.Pin = "unpinned", "https://127.0.0.1:3", ""
	m.file(t, "standby-tokens/plain", b.token, 0o600)
	m.file(t, "standby-tokens/unpinned", b.token, 0o600)
	m.config(t, a.record(), b.record(), commands, plain, unpinned)
	eventually(t, "b was tested", func() bool { return m.state("b") == standby.StateOK })
	if got := m.turn(t, m.chatOn(t, "b")); got.body != "b" {
		t.Errorf("a new box gets no turn: %+v", got)
	}
	if n := len(a.got(true)); n != 1 {
		t.Errorf("a was tested %d times, want once: nothing of it has changed", n)
	}
	if got := len(m.set.Candidates("chat")); got != 2 || m.state("commands") != "absent" || m.state("plain") != standby.StateBoxInvalid || m.state("unpinned") != standby.StateBoxInvalid {
		t.Errorf("a chat has %d ways, want a and b alone: %+v", got, m.set.Status())
	}

	m.config(t, b.record())
	eventually(t, "a is gone", func() bool { return m.state("a") == "absent" && m.order("chat") == "b" })
}

// A config.json that does not load costs no box: the ones of before stay, those of the last good copy at
// a start, as with the daemon, and the status has a word for it.
func TestABrokenConfigCostsNoBox(t *testing.T) {
	box := startBox(t, "a", nil)
	m := newMac(t, box)
	good, err := os.ReadFile(config.PathIn(m.dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := config.KeepGood(m.dir); err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(config.PathIn(m.dir))
	m.file(t, name, `{"boxes": [`, 0o600)
	m.start(t, time.Hour)
	for _, c := range []struct {
		name  string
		write func()
		want  standby.State
	}{
		{"broken at the start", func() {}, standby.StateFileMalformed},
		{"whole again, and the good copy is gone", func() { _ = os.Remove(config.Files(m.dir)[1]); m.file(t, name, string(good), 0o600) }, standby.StateOK},
		{"others can read it", func() { m.file(t, name, string(good), 0o644) }, standby.StateFileMode},
		{"gone", func() { _ = os.Remove(config.PathIn(m.dir)) }, standby.StateFileMissing},
		{"a folder", func() { _ = os.Mkdir(config.PathIn(m.dir), 0o700) }, standby.StateFileUnreadable},
	} {
		c.write()
		eventually(t, c.name+" shows "+string(c.want), func() bool { return m.set.Status().PeersFile == c.want })
		if got := m.turn(t, "chat"); got.body != "a" {
			t.Errorf("%s: the box gets no turn: %+v", c.name, got)
		}
	}
	if said, _ := os.ReadFile(m.log); strings.Count(string(said), "WARN") < 4 { // once for each
		t.Errorf("nobody is told why:\n%s", said)
	}
}

// A box whose own account was barred passes Anthropic's 401 on, for the limits of Claude Code, and serves
// every turn: it stays, and is asked once whether it takes its token. A box that refuses the token gets
// nothing more until it takes it again.
func TestOnlyARefusedTokenTakesABoxOut(t *testing.T) {
	barred := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				w.WriteHeader(http.StatusUnauthorized)
				name = `{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked"}}`
			}
			_, _ = io.WriteString(w, name)
		}
	}
	a, b := startBox(t, "a", barred("a")), startBox(t, "b", nil)
	m := newMac(t, a, b).start(t, time.Hour)
	chat := m.chatOn(t, "a")
	eventually(t, "both were tested", func() bool { return m.state("a") == standby.StateOK && m.state("b") == standby.StateOK })
	if why := m.ask(t, chat, http.MethodGet, "/api/claude_code/policy_limits").tryAgain(); why != "" {
		t.Error(why)
	}
	eventually(t, "the 401 had the token tested", func() bool { return len(a.got(true)) > 1 })
	time.Sleep(300 * time.Millisecond) // it looks for such boxes every 20 ms
	if n := len(a.got(true)); n != 2 || m.state("a") != standby.StateOK {
		t.Errorf("one 401 had the token tested %d times more, want once, and the box is %s", n-1, m.state("a"))
	}

	a.revoke("another")
	if why := m.turn(t, chat).tryAgain(); why != "" {
		t.Error(why)
	}
	eventually(t, "a shows that it refuses the token", func() bool { return m.state("a") == standby.StateRefused })
	sent := a.turns()
	if got := m.turn(t, chat); got.body != "b" || a.turns() != sent {
		t.Errorf("a turn after that: %+v, and a was sent %d, want b to have it at once", got, a.turns()-sent)
	}
}

// A box that is down is tried last, by the next turn already, and gets its chats again when it is back,
// though nothing but the regular test of its token looks for it. So does one that refused its token.
func TestABoxThatIsBackGetsItsChatsAgain(t *testing.T) {
	a, b := startBox(t, "a", nil), startBox(t, "b", nil)
	m := newMac(t, a, b).start(t, 200*time.Millisecond)
	onA, onB := m.chatOn(t, "a"), m.chatOn(t, "b")

	a.revoke("another")
	eventually(t, "a refuses its token", func() bool { return m.order(onA) == "b" })
	a.revoke("srk_standin_a")
	eventually(t, "a takes its token again", func() bool { return m.order(onA) == "a b" })

	still := newMac(t, a, b).start(t, 0) // it hears of a box from its turns alone
	a.Close()
	eventually(t, "the test of a's token finds it down", func() bool { return m.state("a") == standby.StateUnreachable })
	for _, on := range []*mac{still, m} {
		if got := on.turn(t, onA); got.body != "b" {
			t.Errorf("while a is down: %+v, want b's answer", got)
		}
		if on.order(onA) != "b a" || on.order(onB) != "b a" || on.state("a") != standby.StateUnreachable {
			t.Errorf("after a turn that a did not take the ways are %q and %q, and a is %s", on.order(onA), on.order(onB), on.state("a"))
		}
	}
}

// The stand-in reads by itself where the front wrote down that each chat lives. A chat goes on at its
// box, where its cache is, also when the time of its hold is over: nobody renews one while the daemon is down.
func TestAChatGoesOnAtTheBoxWhereTheFrontHadIt(t *testing.T) {
	a, b := startBox(t, "a", nil), startBox(t, "b", nil)
	m := newMac(t, a, b).start(t, 0)
	onA := m.chatOn(t, "a")
	chats := map[string]string{onA: "b", m.chatOn(t, "b"): "a"} // each on the box that it would not go to
	was := map[string]any{}
	for chat, box := range chats {
		was["claude:"+chat] = map[string]any{"Peer": box, "Until": time.Now().Add(time.Hour), "AnsweredAt": time.Now()}
	}
	raw, _ := json.Marshal(was)
	m.file(t, "peer-holds-before.json", string(raw), 0o600)
	front := relay.NewFront(t.Context(), func() []*relay.Box { return []*relay.Box{{Name: "a"}, {Name: "b"}} }, nil)
	if _, err := front.Save(filepath.Join(m.dir, "peer-holds.json"), true); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(m.dir, "peer-holds-before.json")); err != nil {
		t.Fatal(err)
	}
	m.start(t, 0)
	for chat, box := range chats {
		if got := m.turn(t, chat); got.body != box {
			t.Errorf("the chat that the front had on %s: %+v", box, got)
		}
	}

	m.file(t, "peer-holds-b.json", strings.ReplaceAll(string(raw), time.Now().Format("2006-"), "2020-"), 0o600)
	m.start(t, 0)
	for chat, box := range chats {
		if got := m.turn(t, chat); got.body != box {
			t.Errorf("the chat whose time on %s is over: %+v", box, got)
		}
	}

	// Somebody puts b first while the daemon is down, and the file of the first box is still a's.
	m.file(t, "peer-holds.json", strings.ReplaceAll(string(raw), `"Peer":"b"`, `"Peer":"a"`), 0o600)
	m.config(t, b.record(), a.record())
	m.start(t, 0)
	if got := m.turn(t, onA); got.body != "a" {
		t.Errorf("a chat that lived on a goes to the box that is first now: %+v", got)
	}
}

// A box's tailnet address goes before its own. On a machine that is not on the tailnet each turn goes by
// the box's own address, at once from the second turn on, and the box is not taken for one that is down.
func TestABoxIsReachedByTheTailnetFirst(t *testing.T) {
	var m *mac
	var chat, meanwhile string
	a := startBox(t, "a", func(w http.ResponseWriter, _ *http.Request) {
		meanwhile = m.order(chat)
		_, _ = io.WriteString(w, "a")
	})
	b := startBox(t, "b", nil)
	near, far := a.record(), b.record()
	near.Near, far.Near = "100.64.0.7", "fd7a:115c:a1e0::10:7"
	m = newMac(t, a, b)
	m.config(t, near, far)
	m.start(t, 0)
	chat = m.chatOn(t, "a")
	if got := m.order(chat); got != "a/tailnet a b/tailnet b" {
		t.Fatalf("the ways are %q", got)
	}
	for _, way := range m.set.Candidates(chat) {
		if strings.HasSuffix(way.Name(), "/tailnet") {
			way.NoRoute()
		}
	}
	const next = "a a/tailnet b/tailnet b"
	if got := m.turn(t, chat); got.body != "a" || meanwhile != next || m.order(chat) != next {
		t.Errorf("off the tailnet: %+v; the ways are %q while a has the turn and %q after it, want %q", got, meanwhile, m.order(chat), next)
	}
}

package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §125: a box is added or removed while the daemon serves.

func slogTo(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// boxOf is the box of a record, which is called by its address where the test has no name for it.
func boxOf(record config.Box) *RemotePool {
	if record.Name == "" {
		_, record.Name, _ = strings.Cut(record.Address, "://")
	}
	box, err := poolOf(record)
	if err != nil {
		panic(err)
	}
	return box
}

func named(name string, box *RemotePool) *RemotePool {
	box.Name, box.link.Name = name, name
	return box
}

// shows is what a read of the box's page got that long ago.
func (p *RemotePool) shows(page string, ago time.Duration) {
	p.page.take([]byte(page), nil)
	p.pageAges(ago)
}

func (p *RemotePool) pageAges(by time.Duration) {
	p.page.mu.Lock()
	defer p.page.mu.Unlock()
	p.page.last.At, p.page.tried = p.page.last.At.Add(-by), p.page.tried.Add(-by)
}

// boxes is a list of boxes that no setting changes.
func boxes(of ...*RemotePool) *PeerSet {
	return &PeerSet{peers: slices.DeleteFunc(slices.Clone(of), func(p *RemotePool) bool { return p == nil })}
}

func (s Server) firstPeer() *RemotePool { return s.peers()[0] }

// boxesNow has set go on with these boxes, name=address each.
func boxesNow(set *PeerSet, boxes ...string) {
	var settings config.Settings
	for _, box := range boxes {
		name, address, _ := strings.Cut(box, "=")
		settings.Boxes = append(settings.Boxes, config.Box{Name: name, Address: address, Token: "t"})
	}
	set.Take(settings)
}

func peerNamed(set *PeerSet, name string) *RemotePool {
	for _, p := range set.Peers() {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func peerServing(t *testing.T, rig *holdRig, boxes map[string]*contractBox) string {
	t.Helper()
	before := map[string]int{}
	for name, box := range boxes {
		before[name] = len(box.seen())
	}
	resp, body, err := rig.turn(t, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("%d", resp.StatusCode)
	}
	for name, box := range boxes {
		if len(box.seen()) > before[name] {
			return name
		}
	}
	return "local? " + body
}

// A running daemon with no box: one is added and then serves turns; a second is added and the first keeps its pool and its hold; the
// first is removed and gets no more turns.
func TestARunningDaemonPicksUpAddedAndRemovedPeers(t *testing.T) {
	set := &PeerSet{}
	boxA, boxB := newContractBox(t, eligibleBoxAccount("acct-a")), newContractBox(t, eligibleBoxAccount("acct-b"))
	boxes := map[string]*contractBox{"a": boxA, "b": boxB}
	rig := newHoldRig(t, holdRigOptions{upstream: noLocalUpstream(t), exhausted: true, peerSet: set})

	if got := peerServing(t, rig, boxes); got != "503" {
		t.Fatalf("with no box a turn was served by %s, want the spent pool's 503", got)
	}

	boxesNow(set, "a="+boxA.srv.URL)
	if got := peerServing(t, rig, boxes); got != "a" {
		t.Fatalf("after a was added a turn went to %s; logs:\n%s", got, rig.logs.String())
	}
	poolA := peerNamed(set, "a")
	key := session.ScopedSessionKey("claude", "hold-session")
	if _, held := poolA.delegations.lookup(key, time.Now()); !held {
		t.Fatal("the turn a served left no hold on a")
	}

	boxesNow(set, "a="+boxA.srv.URL, "b="+boxB.srv.URL)
	if peerNamed(set, "a") != poolA || peerNamed(set, "b") == nil {
		t.Fatal("an unchanged peer got a new pool when another was added, or the other is not there")
	}
	if got := peerServing(t, rig, boxes); got != "a" {
		t.Fatalf("the session held on a went to %s after b was added", got)
	}

	boxesNow(set, "b="+boxB.srv.URL)
	turnsOnA := len(boxA.seen())
	if got := peerServing(t, rig, boxes); got != "b" {
		t.Fatalf("after a was removed a turn went to %s; logs:\n%s", got, rig.logs.String())
	}
	if len(boxA.seen()) != turnsOnA {
		t.Fatal("a removed peer was sent a turn")
	}
	boxesNow(set)
	if got := peerServing(t, rig, boxes); got != "503" {
		t.Fatalf("with no box left a turn went to %s", got)
	}
}

// A changed record is dialed at what it says now.
func TestAChangedBoxIsDialedAnew(t *testing.T) {
	set := &PeerSet{}
	box := config.Box{Name: "a", Address: "https://a.example:31416", Token: "t"}
	set.Take(config.Settings{Boxes: []config.Box{box}})
	for field, change := range map[string]func(){
		"address": func() { box.Address = "https://new.example:31416" }, "near": func() { box.Near = "100.64.0.7" }, "pin": func() { box.Pin = strings.Repeat("cd", 32) },
		"token": func() { box.Token = "another" }, "shares_clients": func() { box.SharesClients = true },
	} {
		before := peerNamed(set, "a")
		change()
		if set.Take(config.Settings{Boxes: []config.Box{box}}); peerNamed(set, "a") == before {
			t.Errorf("a box goes on as it was after a change of its %s", field)
		}
	}
	same := peerNamed(set, "a")
	if same.Address != "https://new.example:31416" {
		t.Fatalf("a is dialed at %s", same.Address)
	}
	box.SSH = "root@a"
	if set.Take(config.Settings{Boxes: []config.Box{box}}); peerNamed(set, "a") != same {
		t.Error("a box loses its connections and what is known of its chats over the word that ssh has for it, which only sr update reads")
	}
}

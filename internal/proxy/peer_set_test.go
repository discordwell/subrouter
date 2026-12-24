package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §125: serve re-reads the boxes of config.json
// while it serves, so one is added or removed without a restart.

func slogTo(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// writeBoxes has the config.json in dir name these boxes and nothing else.
func writeBoxes(t testing.TB, dir string, boxes ...config.Box) {
	t.Helper()
	settings := config.Default()
	settings.Boxes = boxes
	if err := config.Write(dir, settings); err != nil {
		t.Fatal(err)
	}
}

type peerFileFixture struct {
	t    *testing.T
	dir  string
	set  *PeerSet
	logs *syncBuffer
}

// newPeerFileFixture starts a set on a machine without a config.json,
// checked on every read rather than once a second.
func newPeerFileFixture(t *testing.T, holds bool) *peerFileFixture {
	t.Helper()
	f := &peerFileFixture{t: t, dir: t.TempDir(), logs: &syncBuffer{}}
	cfg := PeerSetConfig{StateDir: f.dir, Logger: slogTo(f.logs)}
	if holds {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		cfg.HoldsPath, cfg.Generation = filepath.Join(f.dir, "peer-holds.json"), ctx
	}
	f.begin(cfg)
	return f
}

func (f *peerFileFixture) begin(cfg PeerSetConfig) {
	f.set = NewPeerSet(cfg)
	f.set.every = 0
	f.set.next.Store(0)
}

// write has config.json name these boxes, name=address each.
func (f *peerFileFixture) write(boxes ...string) {
	f.t.Helper()
	var rows []config.Box
	for _, box := range boxes {
		name, address, _ := strings.Cut(box, "=")
		rows = append(rows, config.Box{Name: name, Address: address, Token: "t"})
	}
	writeBoxes(f.t, f.dir, rows...)
}

func (f *peerFileFixture) writeRaw(body string) {
	f.t.Helper()
	if err := accesstoken.WritePrivate(config.PathIn(f.dir), []byte(body)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *peerFileFixture) peer(name string) *RemotePool {
	peers := f.set.Peers()
	for _, p := range peers {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func (f *peerFileFixture) names() string {
	var names []string
	for _, p := range f.set.Peers() {
		names = append(names, p.Name)
	}
	return strings.Join(names, ",")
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

// A running daemon with no config.json: the file appears with one peer, which
// then serves turns; a second peer is added and the first keeps its pool, its
// hold and its breaker; the first is removed and gets no more turns; a file
// that does not parse or is gone keeps the last good set.
func TestARunningDaemonPicksUpAddedAndRemovedPeers(t *testing.T) {
	f := newPeerFileFixture(t, false)
	boxA, boxB := newContractBox(t, eligibleBoxAccount("acct-a")), newContractBox(t, eligibleBoxAccount("acct-b"))
	boxes := map[string]*contractBox{"a": boxA, "b": boxB}
	rig := newHoldRig(t, holdRigOptions{upstream: noLocalUpstream(t), exhausted: true, peerSet: f.set})

	if got := peerServing(t, rig, boxes); got != "503" {
		t.Fatalf("with no config.json a turn was served by %s, want the spent pool's 503", got)
	}

	f.write("a=" + boxA.srv.URL)
	if got := peerServing(t, rig, boxes); got != "a" {
		t.Fatalf("after a was added a turn went to %s; logs:\n%s", got, rig.logs.String())
	}
	poolA := f.peer("a")
	key := session.ScopedSessionKey("claude", "hold-session")
	if _, held := poolA.delegations.lookup(key, time.Now()); !held {
		t.Fatal("the turn a served left no hold on a")
	}
	poolA.breaker.mu.Lock()
	poolA.breaker.failures = 1
	poolA.breaker.mu.Unlock()

	f.write("a="+boxA.srv.URL, "b="+boxB.srv.URL)
	if got := f.names(); got != "a,b" {
		t.Fatalf("after b was added the set is %s", got)
	}
	if f.peer("a") != poolA {
		t.Fatal("an unchanged peer got a new pool when the file was re-read")
	}
	if _, held := poolA.delegations.lookup(key, time.Now()); !held {
		t.Fatal("an unchanged peer lost its hold when the file was re-read")
	}
	poolA.breaker.mu.Lock()
	failures := poolA.breaker.failures
	poolA.breaker.mu.Unlock()
	if failures != 1 {
		t.Fatalf("an unchanged peer's breaker has %d strikes after the re-read, want 1", failures)
	}
	if got := peerServing(t, rig, boxes); got != "a" {
		t.Fatalf("the session held on a went to %s after b was added", got)
	}

	f.write("b=" + boxB.srv.URL)
	turnsOnA := len(boxA.seen())
	if got := peerServing(t, rig, boxes); got != "b" {
		t.Fatalf("after a was removed a turn went to %s; logs:\n%s", got, rig.logs.String())
	}
	if len(boxA.seen()) != turnsOnA {
		t.Fatal("a removed peer was sent a turn")
	}

	f.writeRaw(`{"boxes":[{"name":"b",`)
	if got := f.names(); got != "b" {
		t.Fatalf("a file that does not parse left the set %s, want the last good one", got)
	}
	if got := peerServing(t, rig, boxes); got != "b" {
		t.Fatalf("with a bad file a turn went to %s", got)
	}

	if err := os.Remove(config.PathIn(f.dir)); err != nil {
		t.Fatal(err)
	}
	if got := peerServing(t, rig, boxes); got != "b" {
		t.Fatalf("with the file gone a turn went to %s", got)
	}
	f.write()
	if got := peerServing(t, rig, boxes); got != "503" {
		t.Fatalf("with no box in the file a turn went to %s", got)
	}

	logs := f.logs.String()
	for _, line := range []string{
		`msg="the boxes changed" boxes=1 added=a removed="" changed=""`,
		`msg="the boxes changed" boxes=2 added=b removed="" changed=""`,
		`msg="the boxes changed" boxes=1 added="" removed=a changed=""`,
		`config.json cannot be used; the boxes stay as they were`,
		`msg="the boxes changed" boxes=0 added="" removed=b changed=""`,
	} {
		if !strings.Contains(logs, line) {
			t.Fatalf("the reload log lacks %q:\n%s", line, logs)
		}
	}
}

// A changed record is dialed at what it says now.
func TestAChangedBoxIsDialedAnew(t *testing.T) {
	f := newPeerFileFixture(t, false)
	f.write("a=https://a.example:31416")
	before := f.peer("a")
	f.write("a=https://new.example:31416")
	after := f.peer("a")
	if after == before || after.URL.Host != "new.example:31416" {
		t.Fatalf("a is dialed at %s", after.URL)
	}
	if !strings.Contains(f.logs.String(), `added="" removed="" changed=a`) {
		t.Fatalf("the log does not name the changed box:\n%s", f.logs)
	}
	box := config.Box{Name: "a", Address: "https://new.example:31416", Token: "t"}
	writeBoxes(t, f.dir, box)
	for field, change := range map[string]func(){
		"near": func() { box.Near = "100.64.0.7" }, "pin": func() { box.Pin = strings.Repeat("cd", 32) }, "token": func() { box.Token = "another" },
		"shares_clients": func() { box.SharesClients = true },
	} {
		before := f.peer("a")
		change()
		if writeBoxes(t, f.dir, box); f.peer("a") == before {
			t.Errorf("a box goes on as it was after a change of its %s", field)
		}
	}
}

// Each peer keeps one holds file for its life: the first of the first read
// gets peer-holds.json and a peer added later its own, and a removed peer's
// holds are written once more as it goes. No two peers write one file.
func TestAReloadKeepsEachPeersHoldsFileItsOwn(t *testing.T) {
	f := newPeerFileFixture(t, true)
	f.write("a=https://a.example:31416")
	key := session.ScopedSessionKey("claude", "held")
	f.peer("a").delegations.set(key, time.Now(), warmSessionIdleTTL, "acct-of-a", "a")
	f.write("b=https://b.example:31416", "a=https://a.example:31416")
	f.peer("b").delegations.set(key, time.Now(), warmSessionIdleTTL, "acct-of-b", "b")
	f.write("b=https://b.example:31416")
	f.write()
	if got := f.names(); got != "" {
		t.Fatalf("set = %s after the last box was removed", got)
	}
	holds := func(name, account string) string {
		deadline := time.Now().Add(5 * time.Second)
		for {
			body, _ := os.ReadFile(filepath.Join(f.dir, name))
			if strings.Contains(string(body), account) || time.Now().After(deadline) {
				return string(body)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if body := holds("peer-holds.json", "acct-of-a"); !strings.Contains(body, "acct-of-a") || strings.Contains(body, "acct-of-b") {
		t.Fatalf("peer-holds.json holds %q; want a's hold, written as a was removed, and not b's", body)
	}
	if body := holds("peer-holds-b.json", "acct-of-b"); !strings.Contains(body, "acct-of-b") {
		t.Fatalf("peer-holds-b.json holds %q; want b's hold, written as b was removed", body)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "peer-holds-a.json")); err == nil {
		t.Fatal("a wrote a second holds file")
	}
}

// config.json as serve reads it while it runs, for the boxes and the turns. A box that was removed does not come back when the
// file breaks: on 2026-12-23 the copy of the worker's start counted then, with the box in it.
func TestABrokenConfigJSONLeavesTheBoxesAndTurnsThatRun(t *testing.T) {
	f := &peerFileFixture{t: t, dir: t.TempDir(), logs: &syncBuffer{}}
	box := func(name string) string {
		return fmt.Sprintf(`{"name":%q,"address":"https://%s.example.com:31416","token":"t","pin":%q}`, name, name, strings.Repeat("ab", 32))
	}
	f.writeRaw(`{"turns":12,"boxes":[` + box("one") + `,` + box("two") + `]}`)
	if err := config.KeepGood(f.dir); err != nil { // serve's start
		t.Fatal(err)
	}
	f.begin(PeerSetConfig{StateDir: f.dir, Logger: slogTo(f.logs)})
	control := &admissionControl{limits: defaultAdmissionLimits()}
	limits := &turnsFile{stateDir: f.dir, control: control, logger: slogTo(f.logs)}
	runs := func(when string, turns int, want ...string) {
		t.Helper()
		var names []string
		peers := f.set.Peers()
		for _, peer := range peers {
			names = append(names, peer.Name)
		}
		limits.poll()
		if !slices.Equal(names, want) || control.limits.Limit != turns {
			t.Errorf("%s: boxes %v and %d turns, want %v and %d\n%s", when, names, control.limits.Limit, want, turns, f.logs.String())
		}
	}
	runs("at the start", 12, "one", "two")
	two := f.peer("two")
	f.writeRaw(`{"turns":9,"boxes":[` + box("two") + `]}`)
	runs("without one", 9, "two")
	f.writeRaw(`{"turns":9,"boxes":[`)
	runs("torn", 9, "two")
	f.writeRaw(`{"turns":9,"boxes":[` + strings.Replace(box("two"), "abab", "ab-b", 1) + `]}`)
	runs("with a slip in the pin", 9, "two")
	if f.peer("two") != two {
		t.Error("the box is another one than before: its holds and its connections are gone")
	}
	f.writeRaw(`{"boxes":[]}`)
	runs("with no box", config.DefaultTurns)

	// A mode is no other file: neither its size nor its time changes.
	f.writeRaw(`{"boxes":[` + box("one") + `]}`)
	mode := func(mode os.FileMode) {
		if err := os.Chmod(config.PathIn(f.dir), mode); err != nil {
			t.Fatal(err)
		}
	}
	mode(0o644)
	runs("open to others", config.DefaultTurns)
	runs("and again", config.DefaultTurns)
	if n := strings.Count(f.logs.String(), "is mode 0644"); n != 1 {
		t.Errorf("the log says %d times that the file is open to others:\n%s", n, f.logs)
	}
	mode(0o600)
	runs("private again", config.DefaultTurns, "one")
}

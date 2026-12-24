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

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §125: serve re-reads its peers file
// while it serves, so a peer is added or removed without a restart.

func slogTo(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type peerFileFixture struct {
	t    *testing.T
	dir  string
	path string
	set  *PeerSet
	logs *syncBuffer
}

// newPeerFileFixture starts a set on a peers file that does not exist yet,
// checked on every read rather than once a second.
func newPeerFileFixture(t *testing.T, holds bool) *peerFileFixture {
	t.Helper()
	f := &peerFileFixture{t: t, dir: t.TempDir(), logs: &syncBuffer{}}
	f.path = filepath.Join(f.dir, "peers.json")
	cfg := PeerSetConfig{Path: f.path, Source: f.path, Logger: slogTo(f.logs)}
	if holds {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		cfg.HoldsPath, cfg.Generation = filepath.Join(f.dir, "peer-holds.json"), ctx
	}
	f.set = NewPeerSet(cfg)
	f.set.every = 0
	f.set.next.Store(0)
	return f
}

// write replaces the peers file with these peers, name=URL each, as `sr peer`
// does: whole, by rename, mode 0600.
func (f *peerFileFixture) write(peers ...string) {
	f.t.Helper()
	rows := make([]string, 0, len(peers))
	for _, peer := range peers {
		name, url, _ := strings.Cut(peer, "=")
		rows = append(rows, fmt.Sprintf(`{"name":%q,"url":%q,"token":"t"}`, name, url))
	}
	f.writeRaw("peers.json", `{"peers":[`+strings.Join(rows, ",")+`]}`)
}

func (f *peerFileFixture) writeRaw(name, body string) {
	f.t.Helper()
	tmp := filepath.Join(f.dir, "."+name+".tmp")
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(f.dir, name)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *peerFileFixture) peer(name string) *RemotePool {
	peers, _ := f.set.Peers()
	for _, p := range peers {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func (f *peerFileFixture) names() string {
	peers, present := f.set.Peers()
	if !present {
		return "(no file)"
	}
	names := make([]string, 0, len(peers))
	for _, p := range peers {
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

// A running daemon with no peers file: the file appears with one peer, which
// then serves turns; a second peer is added and the first keeps its pool, its
// hold and its breaker; the first is removed and gets no more turns; a file
// that does not parse keeps the last good set; the file removed leaves none.
func TestARunningDaemonPicksUpAddedAndRemovedPeers(t *testing.T) {
	f := newPeerFileFixture(t, false)
	boxA, boxB := newContractBox(t, eligibleBoxAccount("acct-a")), newContractBox(t, eligibleBoxAccount("acct-b"))
	boxes := map[string]*contractBox{"a": boxA, "b": boxB}
	rig := newHoldRig(t, holdRigOptions{upstream: noLocalUpstream(t), exhausted: true, peerSet: f.set})

	if got := peerServing(t, rig, boxes); got != "503" {
		t.Fatalf("with no peers file a turn was served by %s, want the spent pool's 503", got)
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

	f.writeRaw("peers.json", `{"peers":[{"name":"b","url":"`+boxB.srv.URL+`","token":"t","shell":true}]}`)
	if got := f.names(); got != "b" {
		t.Fatalf("a file that does not parse left the set %s, want the last good one", got)
	}
	if got := peerServing(t, rig, boxes); got != "b" {
		t.Fatalf("with a bad file a turn went to %s", got)
	}

	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	if got := peerServing(t, rig, boxes); got != "503" {
		t.Fatalf("with the file gone a turn went to %s", got)
	}

	logs := f.logs.String()
	for _, line := range []string{
		`msg="peers file reloaded" path=` + f.path + ` file=present peers=1 added=a removed="" changed=""`,
		`msg="peers file reloaded" path=` + f.path + ` file=present peers=2 added=b removed="" changed=""`,
		`msg="peers file reloaded" path=` + f.path + ` file=present peers=1 added="" removed=a changed=""`,
		`the last good peers stay`,
		`msg="peers file reloaded" path=` + f.path + ` file=absent peers=0 added="" removed=b`,
	} {
		if !strings.Contains(logs, line) {
			t.Fatalf("the reload log lacks %q:\n%s", line, logs)
		}
	}
}

// A peers file that does not parse at the start arms no peer, as before §125,
// and a good one written later is read.
func TestABadPeersFileAtTheStartArmsNoPeerUntilItIsFixed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "peers.json")
	if err := os.WriteFile(path, []byte(`{"peers":[{"name":"a","url":"not a url","token":"t"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var startup strings.Builder
	set := NewPeerSet(PeerSetConfig{Path: path, Source: "SUBROUTER_REMOTE_POOLS_FILE", Startup: &startup, Logger: slogTo(&syncBuffer{})})
	set.every = 0
	set.next.Store(0)
	if peers, present := set.Peers(); !present || len(peers) != 0 {
		t.Fatalf("a bad file at the start armed %d peers (present %v), want none and the file in charge", len(peers), present)
	}
	if !strings.Contains(startup.String(), "SUBROUTER_REMOTE_POOLS_FILE: remote peers file entry 0 (a): field url") ||
		!strings.Contains(startup.String(), "no remote peers are configured") {
		t.Fatalf("startup said %q", startup.String())
	}
	f := &peerFileFixture{t: t, dir: dir, path: path, set: set}
	f.write("a=http://a.example:31416")
	if got := f.names(); got != "a" {
		t.Fatalf("after the file was fixed the set is %s", got)
	}
}

// Each peer keeps one holds file for its life: the first of the first read
// gets peer-holds.json and a peer added later its own, and a removed peer's
// holds are written once more as it goes. No two peers write one file.
func TestAReloadKeepsEachPeersHoldsFileItsOwn(t *testing.T) {
	f := newPeerFileFixture(t, true)
	f.write("a=http://a.example:31416")
	key := session.ScopedSessionKey("claude", "held")
	f.peer("a").delegations.set(key, time.Now(), warmSessionIdleTTL, "acct-of-a", "a")
	f.write("b=http://b.example:31416", "a=http://a.example:31416")
	f.peer("b").delegations.set(key, time.Now(), warmSessionIdleTTL, "acct-of-b", "b")
	f.write("b=http://b.example:31416")
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	if got := f.names(); got != "(no file)" {
		t.Fatalf("set = %s after the file was removed", got)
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
	f.path = config.PathIn(f.dir)
	box := func(name string) string {
		return fmt.Sprintf(`{"name":%q,"address":"https://%s.example.com:31416","token":"t","pin":%q}`, name, name, strings.Repeat("ab", 32))
	}
	f.writeRaw(config.FileName, `{"turns":12,"boxes":[`+box("one")+`,`+box("two")+`]}`)
	if err := config.KeepGood(f.dir); err != nil { // serve's start
		t.Fatal(err)
	}
	f.set = NewPeerSet(PeerSetConfig{Path: f.path, Source: f.path, Logger: slogTo(f.logs)})
	f.set.every = 0
	f.set.next.Store(0)
	control := &admissionControl{limits: defaultAdmissionLimits()}
	limits := newAdmissionLimitsFile(f.path, control, slogTo(f.logs))
	runs := func(when string, turns int, want ...string) {
		t.Helper()
		var names []string
		peers, _ := f.set.Peers()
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
	f.writeRaw(config.FileName, `{"turns":9,"boxes":[`+box("two")+`]}`)
	runs("without one", 9, "two")
	f.writeRaw(config.FileName, `{"turns":9,"boxes":[`)
	runs("torn", 9, "two")
	f.writeRaw(config.FileName, `{"turns":9,"boxes":[`+strings.Replace(box("two"), "abab", "ab-b", 1)+`]}`)
	runs("with a slip in the pin", 9, "two")
	if f.peer("two") != two {
		t.Error("the box is another one than before: its holds and its connections are gone")
	}
	f.writeRaw(config.FileName, `{"boxes":[]}`)
	runs("with no box", config.DefaultTurns)
}

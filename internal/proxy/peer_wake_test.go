package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// PATCHES §119: a peer that does not answer is woken by its wake command, and
// the turns that found it stopped are held and served once it answers, each
// sent to it once.

const wakeTestPeerToken = "peer-wake-test-s3cr3t"

// wakeBox is a peer whose daemon is up only while its flag file exists. The
// wake command the tests give it creates the file, as a real one resumes a
// box. stopped says what the peer does meanwhile.
type wakeBox struct {
	box     *contractBox
	pool    *RemotePool
	flag    string
	dir     string
	health  atomic.Int64 // health checks the daemon answered
	mu      sync.Mutex
	silent  []string // request lines a stopped edge took and never answered
	stopped string
}

const (
	// refusing: nothing listens; every dial is refused.
	refusing = "refusing"
	// blackholing: an edge takes the connection and never answers, as a
	// stopped box's URL did for 40 s and more.
	blackholing = "blackholing"
)

func newWakeBox(t *testing.T, stopped string) *wakeBox {
	t.Helper()
	box := newContractBox(t, eligibleBoxAccount("acct-a"))
	w := newWakeBoxServing(t, stopped, http.HandlerFunc(box.serve))
	w.box = box
	return w
}

// newWakeBoxServing is newWakeBox in front of another daemon: daemon answers
// everything but the health check.
func newWakeBoxServing(t *testing.T, stopped string, daemonHandler http.Handler) *wakeBox {
	t.Helper()
	dir, err := os.MkdirTemp("", "wake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	w := &wakeBox{flag: filepath.Join(dir, "up"), dir: dir, stopped: stopped}
	daemon := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_subrouter/health" {
			w.health.Add(1)
			_, _ = io.WriteString(rw, `{"ok":true}`)
			return
		}
		daemonHandler.ServeHTTP(rw, r)
	}))
	t.Cleanup(daemon.Close)
	target := daemon.URL
	if stopped == blackholing {
		target = "http://" + w.edge(t, daemon.Listener.Addr().String())
	}
	w.pool = NewRemotePool(target, wakeTestPeerToken, "").WithName("box")
	transport := w.pool.client.Transport.(*http.Transport)
	transport.DisableKeepAlives = true
	if stopped == refusing {
		dial := transport.DialContext
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !w.up() {
				return nil, refusedFailure()
			}
			return dial(ctx, network, addr)
		}
	}
	return w
}

func (w *wakeBox) up() bool {
	_, err := os.Stat(w.flag)
	return err == nil
}

// edge is the box's URL at its provider: while the box is stopped it takes
// each connection, reads the request line and never answers; once up it
// passes the connection to the daemon.
func (w *wakeBox) edge(t *testing.T, daemon string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if !w.up() {
					line, _ := bufio.NewReader(conn).ReadString('\n')
					w.mu.Lock()
					w.silent = append(w.silent, strings.TrimSpace(line))
					w.mu.Unlock()
					_, _ = io.Copy(io.Discard, conn)
					return
				}
				upstream, err := net.Dial("tcp", daemon)
				if err != nil {
					return
				}
				defer upstream.Close()
				go func() { _, _ = io.Copy(upstream, conn) }()
				_, _ = io.Copy(conn, upstream)
			}()
		}
	}()
	return listener.Addr().String()
}

func (w *wakeBox) silentLines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.silent...)
}

// script writes an executable wake command into the box's folder. Each run
// appends a line to runs, so a test counts them.
func (w *wakeBox) script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(w.dir, "wake")
	text := "#!/bin/sh\necho run >> " + filepath.Join(w.dir, "runs") + "\n" + body + "\n"
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func (w *wakeBox) runs() int {
	body, _ := os.ReadFile(filepath.Join(w.dir, "runs"))
	return strings.Count(string(body), "run\n")
}

// arm gives the box its wake command through the wake file's format, as
// serve does.
func (w *wakeBox) arm(t *testing.T, argv ...string) {
	t.Helper()
	path := filepath.Join(w.dir, "peers-wake.json")
	body := fmt.Sprintf(`{"version":1,"peers":[{"name":"box","command":[%s]}]}`, quoteJSONList(argv))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := ReadPeerWakeFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(file.Peers) != 1 || !w.pool.setWake(file.Peers[0].Command) {
		t.Fatalf("the wake file did not arm the box: %+v", file)
	}
	// Test-sized: a check of the stopped edge costs this, not 3 s.
	w.pool.wake.Load().probeTimeout = 300 * time.Millisecond
}

func quoteJSONList(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = strconv.Quote(item)
	}
	return strings.Join(quoted, ",")
}

// wakeTurn is one Claude Code model turn of its own session.
func wakeTurn(rig *holdRig, session string) heldTurn {
	req, _ := http.NewRequest(http.MethodPost, rig.daemon.URL+"/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+holdTestProxyToken)
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", session)
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return heldTurn{status: -1, body: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return heldTurn{resp.StatusCode, string(body)}
}

func wakeRig(t *testing.T, w *wakeBox, deadline time.Duration) (*holdRig, *HoldPolicy) {
	t.Helper()
	policy := holdTestPolicy(deadline)
	rig := newHoldRig(t, holdRigOptions{hold: policy, upstream: noLocalUpstream(t), exhausted: true, peers: []*RemotePool{w.pool}})
	return rig, policy
}

// Zero local accounts and one stopped peer, refusing connections or taking
// them and never answering: four turns at once are held, the wake command
// runs once, and every turn is served by the peer, which saw each once and
// never had a turn sent where it could sit unanswered.
func TestAStoppedPeerIsWokenOnceAndEveryHeldTurnIsServed(t *testing.T) {
	for _, stopped := range []string{refusing, blackholing} {
		t.Run(stopped, func(t *testing.T) {
			w := newWakeBox(t, stopped)
			env := filepath.Join(w.dir, "env")
			// A second before the box serves, so every turn finds it stopped.
			w.arm(t, w.script(t, "env > "+env+"\necho waking box\necho resumed >&2\nsleep 1\ntouch "+w.flag))
			rig, policy := wakeRig(t, w, 20*time.Second)

			const turns = 4
			started := time.Now()
			results := make(chan heldTurn, turns)
			took := make([]time.Duration, turns)
			for i := range turns {
				go func() {
					got := wakeTurn(rig, fmt.Sprintf("wake-session-%d", i))
					took[i] = time.Since(started)
					results <- got
				}()
			}
			waitFor(t, "every turn to be held", func() bool { return policy.Active() == turns })
			for range turns {
				select {
				case got := <-results:
					if got.status != http.StatusOK || !strings.Contains(got.body, "msg_box") {
						t.Fatalf("a held turn got %d %q, want the peer's 200; logs:\n%s", got.status, got.body, rig.logs.String())
					}
				case <-time.After(15 * time.Second):
					t.Fatalf("not every turn was served 15s after the wake; logs:\n%s", rig.logs.String())
				}
			}
			rig.settle(t, turns)
			for i, d := range took {
				t.Logf("%s: turn %d held and served in %s", stopped, i, d.Round(time.Millisecond))
			}

			logs := rig.logs.String()
			if got := w.runs(); got != 1 {
				t.Fatalf("the wake command ran %d times for %d turns, want once; logs:\n%s", got, turns, logs)
			}
			if rig.countLog("peer wake started") != 1 || rig.countLog("peer wake ended") != 1 ||
				!strings.Contains(logs, `msg="peer wake ended" remote=box exit=0 duration=`) {
				t.Fatalf("want one start and one end line naming the peer, exit 0 and the duration; logs:\n%s", logs)
			}
			for _, line := range []string{`stream=stdout line="waking box"`, `stream=stderr line=resumed`} {
				if !strings.Contains(logs, line) {
					t.Fatalf("the command's output %q is not in the log:\n%s", line, logs)
				}
			}
			seen := map[string]int{}
			for _, turn := range w.box.seen() {
				seen[turn.Session]++
			}
			for i := range turns {
				if session := fmt.Sprintf("wake-session-%d", i); seen[session] != 1 {
					t.Fatalf("the peer saw %s %d times, want once (all: %v)", session, seen[session], seen)
				}
			}
			for _, line := range w.silentLines() {
				if strings.HasPrefix(line, http.MethodPost) {
					t.Fatalf("a turn was sent to the stopped edge, where it could sit unanswered: %q", line)
				}
			}
			if strings.Contains(logs, wakeTestPeerToken) {
				t.Fatal("the log holds the peer's token")
			}
			if body, _ := os.ReadFile(env); strings.Contains(string(body), wakeTestPeerToken) {
				t.Fatal("subrouter put the peer's token in the wake command's environment")
			}

			// A peer that just answered is not checked again: a busy peer's
			// turns cost no extra round trip.
			checks := w.health.Load()
			if got := wakeTurn(rig, "wake-session-after"); got.status != http.StatusOK {
				t.Fatalf("a turn after the wake got %d %q", got.status, got.body)
			}
			rig.settle(t, 1)
			if w.health.Load() != checks {
				t.Fatalf("a turn right after the peer answered checked its health again (%d -> %d)", checks, w.health.Load())
			}
		})
	}
}

// A wake command that fails leaves the turn failing as it would with no wake
// command, logs why with its output cut down, and is not run again within the
// gap however many attempts find the peer stopped.
func TestAFailedWakeLeavesTheTurnAsItWasAndIsNotRerunWithinTheGap(t *testing.T) {
	control := func() heldTurn {
		w := newWakeBox(t, refusing)
		rig, _ := wakeRig(t, w, 1500*time.Millisecond)
		got := wakeTurn(rig, "wake-session")
		rig.settle(t, 1)
		return got
	}()

	w := newWakeBox(t, refusing)
	long := strings.Repeat("x", 1000)
	w.arm(t, w.script(t, "i=0; while [ $i -lt 30 ]; do echo line $i; i=$((i+1)); done\necho "+long+" >&2\nexit 3"))
	rig, _ := wakeRig(t, w, 1500*time.Millisecond)
	got := wakeTurn(rig, "wake-session")
	rig.settle(t, 1)
	// Seconds to a reset are counted from each turn's own clock.
	if got.status != control.status || digits.ReplaceAllString(got.body, "N") != digits.ReplaceAllString(control.body, "N") {
		t.Fatalf("with a failed wake the turn got %d %q; with no wake command it gets %d %q", got.status, got.body, control.status, control.body)
	}
	waitFor(t, "the run to end", func() bool { return rig.countLog("peer wake ended") == 1 })
	logs := rig.logs.String()
	if !strings.Contains(logs, `msg="peer wake ended" remote=box exit=3`) {
		t.Fatalf("the end line does not say exit 3; logs:\n%s", logs)
	}
	if got := rig.countLog(`msg="peer wake output"`); got != peerWakeOutputLines {
		t.Fatalf("%d output lines logged, want the first %d", got, peerWakeOutputLines)
	}
	if !strings.Contains(logs, `msg="peer wake output truncated" remote=box lines_left_out=11`) {
		t.Fatalf("no line counts the 11 lines left out; logs:\n%s", logs)
	}
	if strings.Contains(logs, strings.Repeat("x", peerWakeOutputLineBytes+1)) {
		t.Fatal("an output line longer than the cap reached the log")
	}
	if runs := w.runs(); runs != 1 {
		t.Fatalf("the wake command ran %d times within the gap, want once", runs)
	}
	// Another turn within the gap, once the breaker's cooldown is over, finds
	// the peer stopped and runs nothing.
	bringBack(&atomic.Bool{}, []*RemotePool{w.pool})
	wakeTurn(rig, "wake-session-2")
	rig.settle(t, 1)
	if runs := w.runs(); runs != 1 || rig.countLog("peer wake started") != 1 {
		t.Fatalf("a second turn within the gap ran the wake command again (%d runs)", runs)
	}
	// Past the gap, the next turn that finds it stopped runs it again.
	wake := w.pool.wake.Load()
	wake.mu.Lock()
	wake.endedAt = time.Now().Add(-peerWakeGap - time.Second)
	wake.mu.Unlock()
	bringBack(&atomic.Bool{}, []*RemotePool{w.pool})
	wakeTurn(rig, "wake-session-3")
	rig.settle(t, 1)
	waitFor(t, "a second run past the gap", func() bool { return w.runs() == 2 })
}

// A wake command that hangs is killed at its timeout with every process it
// started, and the turn fails as it would with no wake command.
func TestAHungWakeIsKilledAtItsTimeout(t *testing.T) {
	w := newWakeBox(t, refusing)
	pidFile := filepath.Join(w.dir, "child")
	w.arm(t, w.script(t, "sleep 30 &\necho $! > "+pidFile+"\nwait"))
	w.pool.wake.Load().timeout = 2 * time.Second
	rig, _ := wakeRig(t, w, 1500*time.Millisecond)
	if got := wakeTurn(rig, "wake-session"); got.status == http.StatusOK {
		t.Fatalf("a turn was served by a peer nothing woke: %q", got.body)
	}
	rig.settle(t, 1)
	waitFor(t, "the run to end", func() bool { return rig.countLog("peer wake ended") == 1 })
	if logs := rig.logs.String(); !strings.Contains(logs, `msg="peer wake ended" remote=box exit=timeout`) {
		t.Fatalf("the end line does not say timeout; logs:\n%s", logs)
	}
	body, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command's child to be killed", func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
	if runs := w.runs(); runs != 1 {
		t.Fatalf("the wake command ran %d times within the gap, want once", runs)
	}
}

// A peer with no wake command is never health-checked and nothing runs: the
// forward is the one it always was.
func TestAPeerWithoutAWakeCommandIsNotChecked(t *testing.T) {
	w := newWakeBox(t, refusing)
	if err := os.WriteFile(w.flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rig, _ := wakeRig(t, w, 5*time.Second)
	if got := wakeTurn(rig, "wake-session"); got.status != http.StatusOK {
		t.Fatalf("got %d %q", got.status, got.body)
	}
	rig.settle(t, 1)
	if w.health.Load() != 0 || rig.countLog("peer wake") != 0 {
		t.Fatalf("a peer with no wake command was checked %d times; logs:\n%s", w.health.Load(), rig.logs.String())
	}
}

func TestReadPeerWakeFileRefusesWhatServeMustNotRun(t *testing.T) {
	dir := t.TempDir()
	write := func(body string, mode os.FileMode) string {
		path := filepath.Join(dir, "peers-wake.json")
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if file, err := ReadPeerWakeFile(write(`{"version":1,"peers":[{"name":"box","command":["/bin/true","up"]}]}`, 0o600)); err != nil ||
		len(file.Peers) != 1 || file.Peers[0].Command[1] != "up" {
		t.Fatalf("a valid file: %+v, %v", file, err)
	}
	for _, tc := range []struct {
		name, body string
		mode       os.FileMode
		want       string
	}{
		{"readable by others", `{"version":1,"peers":[]}`, 0o644, "chmod 600"},
		{"another version", `{"version":2,"peers":[]}`, 0o600, "version 2"},
		{"an unknown field", `{"version":1,"peers":[{"name":"box","command":["/bin/true"],"shell":true}]}`, 0o600, "unknown field"},
		{"a relative command", `{"version":1,"peers":[{"name":"box","command":["true"]}]}`, 0o600, "absolute path"},
		{"an empty command", `{"version":1,"peers":[{"name":"box","command":[]}]}`, 0o600, "is empty"},
		{"a bad name", `{"version":1,"peers":[{"name":"-box","command":["/bin/true"]}]}`, 0o600, "field name"},
		{"a name twice", `{"version":1,"peers":[{"name":"box","command":["/bin/true"]},{"name":"BOX","command":["/bin/true"]}]}`, 0o600, "duplicates"},
		{"trailing data", `{"version":1,"peers":[]} {}`, 0o600, "trailing data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ReadPeerWakeFile(write(tc.body, tc.mode)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

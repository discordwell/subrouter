//go:build !windows

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/front"
)

// A Claude Code session has one address for its whole life, the path of the Claude socket. These tests run a real supervisor with
// real workers and touch that path as the world outside does: they delete it, hold its lock, put somebody else there. The keeper of
// the socket looks in real time, and the hours and minutes of its rules pass when the test says so (probeTestClock).

// claudeSocketYieldView and exitGuardView are parts of supervisor-status. The deploy scripts and the stand-in read its names.
type claudeSocketYieldView struct {
	Reason string    `json:"reason"`
	Until  time.Time `json:"until"`
}

type exitGuardView struct {
	WindowSeconds      float64 `json:"window_seconds"`
	StandingBy         string  `json:"standing_by"`
	ReturnAfterSeconds float64 `json:"return_after_seconds"`
}

func seconds(n float64) time.Duration { return time.Duration(n * float64(time.Second)) }

// startSocketSupervisor runs a supervisor with a Claude socket.
func startSocketSupervisor(t *testing.T) (*probedSupervisor, string) {
	t.Helper()
	socket := filepath.Join(claudeSocketTestDir(t), "claude.sock")
	t.Setenv(claudeSocketEnv, socket)
	p := startProbedSupervisor(t, nil)
	waitForWorkerThroughClaudeSocket(t, socket, p.control)
	return p, socket
}

// looksOften has a supervisor that starts after it look at its socket's path five times a second.
func looksOften(t *testing.T) {
	was := claudeSocketPathCheck
	claudeSocketPathCheck = 200 * time.Millisecond
	t.Cleanup(func() { claudeSocketPathCheck = was })
}

func answerThroughClaudeSocket(socket string) (body string, pid string, err error) {
	client := unixClient(socket)
	defer client.CloseIdleConnections()
	response, err := client.Get("http://api.anthropic.com/")
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	return string(raw), response.Header.Get("X-Fake-Worker-Pid"), err
}

func waitForWorkerThroughClaudeSocket(t *testing.T, socket string, control *http.Client) {
	t.Helper()
	var pid string
	eventually(t, "a worker answers at the Claude socket", func() bool {
		_, pid, _ = answerThroughClaudeSocket(socket)
		return pid != ""
	})
	if want := fmt.Sprint(getSupervisorStatus(t, control).Worker.PID); pid != want {
		t.Fatalf("the Claude socket was answered by pid %s, want the active worker %s", pid, want)
	}
}

func waitForClaudeSocketWord(t *testing.T, control *http.Client, want string) (status supervisorControlStatus) {
	t.Helper()
	eventually(t, "claude_socket is "+want, func() bool {
		status = getSupervisorStatus(t, control)
		return status.ClaudeSocket == want
	})
	return status
}

// foreignSocket is another process's listener. It leaves its file behind when it dies, as after a crash.
type foreignSocket struct{ server *http.Server }

func startForeignSocket(t *testing.T, path string) *foreignSocket {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	foreign := &foreignSocket{&http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "foreign")
	})}}
	go func() { _ = foreign.server.Serve(listener) }()
	t.Cleanup(foreign.die)
	return foreign
}

func (f *foreignSocket) die() { _ = f.server.Close() }

func requireForeignAnswer(t *testing.T, socket, when string) {
	t.Helper()
	if body, _, err := answerThroughClaudeSocket(socket); err != nil || body != "foreign" {
		t.Fatalf("%s the path answered %q, %v; want the other process's listener to still have it", when, body, err)
	}
}

func holdClaudeSocketLock(t *testing.T, socket, when string) (release func()) {
	t.Helper()
	lease, err := acquireLocalDataSocketLease(socket)
	if err != nil {
		t.Fatalf("the Claude socket's lock is held %s: %v", when, err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	return func() { _ = lease.Close() }
}

func requireClaudeSocketLockFree(t *testing.T, socket, when string) {
	t.Helper()
	holdClaudeSocketLock(t, socket, when)()
}

func requireClaudeSocketLockHeld(t *testing.T, socket, when string) {
	t.Helper()
	if lease, err := acquireLocalDataSocketLease(socket); err == nil {
		_ = lease.Close()
		t.Fatalf("the Claude socket's lock is free %s; want the supervisor to hold it", when)
	}
}

// lockStandIn is a process standing by for the socket: blocked on its lock, and holding it from the moment that the supervisor lets go.
type lockStandIn struct {
	taken   chan struct{}
	release func()
}

func standByForClaudeSocketLock(t *testing.T, socket string) *lockStandIn {
	t.Helper()
	fd, err := syscall.Open(socket+".lock", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	taken, released := make(chan struct{}), make(chan struct{})
	go func() {
		defer syscall.Close(fd)
		for syscall.Flock(fd, syscall.LOCK_EX) == syscall.EINTR {
		}
		select {
		case <-released:
		default:
			close(taken)
			<-released
		}
	}()
	standIn := &lockStandIn{taken, sync.OnceFunc(func() { close(released) })}
	t.Cleanup(standIn.release)
	return standIn
}

func (s *lockStandIn) waitForLock(t *testing.T, when string) {
	t.Helper()
	select {
	case <-s.taken:
	case <-time.After(20 * time.Second):
		t.Fatalf("the process standing by did not get the Claude socket's lock %s", when)
	}
}

// watchClaudeSocketLock is somebody who stands by for the lock and must never have it. released ends that, and says whether he did.
func watchClaudeSocketLock(t *testing.T, socket string) (released func() bool) {
	standIn := standByForClaudeSocketLock(t, socket)
	return func() bool {
		defer standIn.release()
		select {
		case <-standIn.taken:
			return true
		default:
			return false
		}
	}
}

// postClaudeSocketRoute is one of the operator's two calls. The answer carries the socket's fields of supervisor-status.
func postClaudeSocketRoute(t *testing.T, control *http.Client, route string) (code int, answer supervisorControlStatus) {
	t.Helper()
	response, err := control.Post("http://supervisor/_subrouter/claude-socket/"+route, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK {
		err = json.NewDecoder(response.Body).Decode(&answer)
	}
	if err != nil {
		t.Fatalf("POST %s: %v", route, err)
	}
	return response.StatusCode, answer
}

func mustPostClaudeSocketRoute(t *testing.T, control *http.Client, route string) supervisorControlStatus {
	t.Helper()
	code, answer := postClaudeSocketRoute(t, control, route)
	if code != http.StatusOK {
		t.Fatalf("POST %s = %d", route, code)
	}
	return answer
}

func requireYielded(t *testing.T, status supervisorControlStatus, reason string, until time.Time, when string) {
	t.Helper()
	if yield := status.ClaudeSocketYield; status.ClaudeSocket != "yielded" || yield == nil || yield.Reason != reason || !yield.Until.Equal(until) {
		t.Fatalf("%s claude_socket is %q with %+v, want it yielded for %q until %s", when, status.ClaudeSocket, yield, reason, until)
	}
}

func requireServing(t *testing.T, status supervisorControlStatus, when string) {
	t.Helper()
	if status.ClaudeSocket != claudeSocketServing || status.ClaudeSocketYield != nil {
		t.Fatalf("%s claude_socket is %q with %+v, want it served", when, status.ClaudeSocket, status.ClaudeSocketYield)
	}
}

// killActiveWorker returns once another worker serves. What the exit led to for the socket was decided before that one started.
func killActiveWorker(t *testing.T, control *http.Client) (status supervisorControlStatus) {
	t.Helper()
	return endActiveWorker(t, control, syscall.SIGKILL)
}

func endActiveWorker(t *testing.T, control *http.Client, by syscall.Signal) (status supervisorControlStatus) {
	t.Helper()
	before := getSupervisorStatus(t, control)
	if err := syscall.Kill(before.Worker.PID, by); err != nil {
		t.Fatal(err)
	}
	eventually(t, "another worker serves", func() bool {
		status = getSupervisorStatus(t, control)
		return status.Worker.ID != before.Worker.ID
	})
	return status
}

// Before 2026-11-21 a deleted path stayed deleted until the supervisor restarted, while it said "serving" (PATCHES section 77.1).
// Whatever happens to the path, it is served again, by nobody else meanwhile, and no answer under way is cut. What another process has
// there is never touched, and the path comes back when that is gone.
func TestTheClaudeSocketComesBackWhateverHappensToItsPath(t *testing.T) {
	looksOften(t)
	p, socket := startSocketSupervisor(t)
	_, end := openStream(t, streamingUnixClient(socket), "http://api.anthropic.com")
	lockWasFree := watchClaudeSocketLock(t, socket)
	// Each comes by a rename, so the path is never empty and the supervisor has no moment to be first.
	beside := socket + ".new"
	appears := func() {
		t.Helper()
		if err := os.Rename(beside, socket); err != nil {
			t.Fatal(err)
		}
	}
	foreign := func() *foreignSocket {
		theirs := startForeignSocket(t, beside)
		appears()
		return theirs
	}
	for what, happens := range map[string]func(){
		"it is deleted": func() { _ = os.Remove(socket) },
		"a crash leaves a dead socket there": func() {
			startForeignSocket(t, beside).die()
			appears()
		},
		"another process answers there": func() {
			theirs := foreign()
			waitForClaudeSocketWord(t, p.control, "displaced")
			time.Sleep(2 * claudeSocketPathCheck)
			requireForeignAnswer(t, socket, "two looks later")
			theirs.die()
		},
		"a file lies there": func() {
			putFile(t, beside, "keep")
			appears()
			waitForClaudeSocketWord(t, p.control, claudeSocketUnavailable)
			time.Sleep(2 * claudeSocketPathCheck)
			if text, err := os.ReadFile(socket); err != nil || string(text) != "keep" {
				t.Fatalf("a file at the path was touched: %q, %v", text, err)
			}
			_ = os.Remove(socket)
		},
	} {
		happens()
		waitForWorkerThroughClaudeSocket(t, socket, p.control)
		requireServing(t, waitForClaudeSocketWord(t, p.control, claudeSocketServing), "after "+what)
		if info, err := os.Lstat(socket); err != nil || info.Mode() != os.ModeSocket|0o600 {
			t.Fatalf("after %s the path is %v, %v; want a private socket", what, info, err)
		}
	}
	if lockWasFree() {
		t.Error("another process could have had the lock meanwhile")
	}
	end("while the path came and went")

	foreign()
	waitForClaudeSocketWord(t, p.control, "displaced")
	p.signals <- syscall.SIGTERM
	if err := p.waitExit(t, 20*time.Second, "after a stop while another process has its path"); err != nil {
		t.Fatal(err)
	}
	requireForeignAnswer(t, socket, "after the supervisor ended")
	requireClaudeSocketLockFree(t, socket, "after the supervisor ended")
}

// Before 2026-11-21 whoever had the lock or the path when the supervisor started kept it off its own socket for good. Now it serves by
// TCP, waits for the path, and has it once it is free, unless it was stopped meanwhile.
func TestASupervisorWaitsForAClaudeSocketThatSomebodyHas(t *testing.T) {
	for name, taken := range map[string]func(t *testing.T, socket string) (free func()){
		"its lock":         func(t *testing.T, socket string) func() { return holdClaudeSocketLock(t, socket, "by nobody") },
		"a listener there": func(t *testing.T, socket string) func() { return startForeignSocket(t, socket).die },
	} {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stopped %v", name, stopped), func(t *testing.T) {
				dir := claudeSocketTestDir(t)
				socket := filepath.Join(dir, "claude.sock")
				t.Setenv(claudeSocketEnv, socket)
				free := taken(t, socket)
				before, _ := os.Lstat(socket)
				ts := startTestSupervisor(t, testSupervisorConfig(t, dir))
				control := unixHTTPClient(ts.config.ControlSocket)
				if word := getSupervisorStatus(t, control).ClaudeSocket; word != "waiting" {
					t.Fatalf("claude_socket is %q while somebody has it", word)
				}
				if pid, err := answeringWorkerPID(ts.config.Addr); err != nil || pid == 0 {
					t.Fatalf("nobody serves by TCP meanwhile: %v", err)
				}
				if stopped {
					ts.signals <- syscall.SIGTERM
					if err := ts.waitExit(t, 20*time.Second, "after a stop while it waits"); err != nil {
						t.Fatal(err)
					}
				} else {
					time.Sleep(2 * claudeSocketLockPoll)
				}
				if now, _ := os.Lstat(socket); now != nil && before == nil || before != nil && !os.SameFile(before, now) {
					t.Fatal("the supervisor touched a path that somebody else has")
				}
				free()
				if !stopped {
					waitForWorkerThroughClaudeSocket(t, socket, control)
				}
			})
		}
	}
}

// A path that no process could serve safely is a fault of the settings. It takes nothing else with it.
func TestAClaudeSocketThatCannotBeServedLeavesTCPServing(t *testing.T) {
	dir := claudeSocketTestDir(t)
	open, link := filepath.Join(dir, "open"), filepath.Join(dir, "link")
	if err := errors.Join(os.Mkdir(open, 0o700), os.Chmod(open, 0o770), os.Symlink(claudeSocketTestDir(t), link)); err != nil {
		t.Fatal(err)
	}
	for name, folder := range map[string]string{"relative": "relative", "others can write there": open, "a link": link} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(claudeSocketEnv, filepath.Join(folder, "claude.sock"))
			ts := startTestSupervisor(t, testSupervisorConfig(t, claudeSocketTestDir(t)))
			if word := getSupervisorStatus(t, unixHTTPClient(ts.config.ControlSocket)).ClaudeSocket; word != claudeSocketUnavailable {
				t.Errorf("claude_socket is %q", word)
			}
			if pid, err := answeringWorkerPID(ts.config.Addr); err != nil || pid == 0 {
				t.Errorf("nobody serves by TCP: %v", err)
			}
		})
	}
}

// failsOnce is the real socket, whose first accept fails.
type failsOnce struct {
	leasedListener
	with syscall.Errno
	once *sync.Once
}

func (l failsOnce) Accept() (conn net.Conn, err error) {
	if l.once.Do(func() { err = &net.OpError{Op: "accept", Net: "unix", Err: os.NewSyscallError("accept", l.with)} }); err != nil {
		return nil, err
	}
	return l.leasedListener.Accept()
}

// Without a free descriptor for a moment a socket stopped for good, and its path stayed, where clients queued for nobody and no other
// process could serve them (PATCHES section 77.1). It goes on, and one that can't gives up its path and its lock.
func TestAClaudeSocketWhoseAcceptFails(t *testing.T) {
	for with, goesOn := range map[syscall.Errno]bool{syscall.EMFILE: true, syscall.EBADF: false} {
		socket := filepath.Join(claudeSocketTestDir(t), "claude.sock")
		sock := newClaudeSocket("", claudeSocketEnvFor(map[string]string{claudeSocketEnv: socket}))
		sock.open = func(path string) (leasedListener, error) {
			real, err := openLeasedClaudeSocket(path)
			return failsOnce{real, with, new(sync.Once)}, err
		}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "worker") })}
		sock.start(server.Serve, slog.New(slog.DiscardHandler))
		t.Cleanup(func() { _ = server.Close(); sock.close() })
		if goesOn {
			if body, _, err := answerThroughClaudeSocket(socket); err != nil || body != "worker" {
				t.Errorf("after %v the socket answers %q, %v", with, body, err)
			}
			continue
		}
		eventually(t, "the socket says that it stopped", func() bool { return sock.Status() == claudeSocketStopped })
		if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after %v a path is left where nobody accepts: %v", with, err)
		}
		requireClaudeSocketLockFree(t, socket, "by a socket that stopped")
	}
}

// A supervisor outlives its workers, so a worker still has to know a client of the Claude socket by the header that a supervisor from
// before 2026-12-27 writes for one: a 401 there has Claude Code send the person's own login.
func TestAWorkerKnowsTheClaudeSocketOfAnOlderSupervisor(t *testing.T) {
	dir := claudeSocketTestDir(t)
	sock := newClaudeSocket("", claudeSocketEnvFor(map[string]string{claudeSocketEnv: filepath.Join(dir, "claude.sock"), inheritedListenerFDEnv: "3"}))
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })}
	sock.startGuarded(server, nil)
	line, err := net.Listen("unix", filepath.Join(dir, "worker.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(front.NewProxyProtocolListener(line)) }()
	for header, want := range map[string]int{
		"PROXY TCP4 127.0.0.1 127.0.0.1 0 0\r\n":         http.StatusServiceUnavailable,
		"PROXY TCP4 127.0.0.1 127.0.0.1 54321 31415\r\n": http.StatusUnauthorized, // TCP
	} {
		conn, err := net.Dial("unix", line.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, header+"GET /v1/models HTTP/1.1\r\nHost: api.anthropic.com\r\n\r\n")
		if response, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil || response.StatusCode != want {
			t.Errorf("after %q the worker answers %v, %v; want %d", header, response, err, want)
		}
	}
}

// PATCHES section 77.3: an operator tries the stand-in without breaking the daemon. The supervisor lets go of the socket and its lock
// for a stated time, whether somebody takes it or not, serves by TCP, cuts nothing, and has the socket back afterwards, or at a word.
func TestAnOperatorHasTheClaudeSocketForAStatedTime(t *testing.T) {
	p, socket := startSocketSupervisor(t)
	for _, wrong := range []string{"yield", "yield?for=soon", "yield?for=0s", "yield?for=-1m", "yield?for=61m"} {
		if code, _ := postClaudeSocketRoute(t, p.control, wrong); code != http.StatusBadRequest {
			t.Errorf("POST %s = %d", wrong, code)
		}
	}
	requireServing(t, getSupervisorStatus(t, p.control), "after a yield without a time")
	_, end := openStream(t, streamingUnixClient(socket), "http://api.anthropic.com")

	until := p.clock.Now().Add(10 * time.Minute)
	requireYielded(t, mustPostClaudeSocketRoute(t, p.control, "yield?for=10m"), "operator", until, "in the answer")
	requireClaudeSocketLockFree(t, socket, "when the call has answered")
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the path is left behind: %v", err)
	}
	end("beside a yield")
	for range p.config.ClaudeSocketYieldExits { // which would have the supervisor let go by itself, for another time
		requireYielded(t, killActiveWorker(t, p.control), "operator", until, "after a worker's exit")
	}
	if pid, err := answeringWorkerPID(p.config.Addr); err != nil || pid == 0 {
		t.Errorf("nobody serves by TCP: %v", err)
	}
	p.clock.advance(10*time.Minute - time.Second)
	time.Sleep(3 * claudeSocketLockPoll)
	requireYielded(t, getSupervisorStatus(t, p.control), "operator", until, "a second before its end")
	p.clock.advance(time.Second)
	waitForWorkerThroughClaudeSocket(t, socket, p.control)

	mustPostClaudeSocketRoute(t, p.control, "yield?for=1h")
	requireServing(t, mustPostClaudeSocketRoute(t, p.control, "reclaim"), "in the answer to a reclaim")
	requireServing(t, mustPostClaudeSocketRoute(t, p.control, "reclaim"), "in the answer to one more, with nothing to end")
	requireClaudeSocketLockHeld(t, socket, "after a reclaim")
}

// PATCHES section 77.3: the operator has the last word, also where the supervisor has let go by itself.
func TestAnOperatorsWordGoesBeforeTheSupervisorsOwn(t *testing.T) {
	p, _ := startSocketSupervisor(t)
	fails := func() {
		t.Helper()
		var status supervisorControlStatus
		for range p.config.ClaudeSocketYieldExits {
			status = killActiveWorker(t, p.control)
		}
		if status.ClaudeSocketYield == nil || status.ClaudeSocketYield.Reason != "worker_exits" {
			t.Fatalf("the supervisor did not let go by itself: %q, %+v", status.ClaudeSocket, status.ClaudeSocketYield)
		}
	}
	fails()
	requireServing(t, mustPostClaudeSocketRoute(t, p.control, "reclaim"), "in the answer to a reclaim")
	fails()
	requireYielded(t, mustPostClaudeSocketRoute(t, p.control, "yield?for=30m"), "operator", p.clock.Now().Add(30*time.Minute), "in the answer to a yield")
}

// PATCHES section 77.3: a worker that comes up and fails again and again is replaced each time, so the supervisor never exits, its lock
// is never free, a process standing by never serves, and each time every answer is cut. So the supervisor makes way at the third
// failure in ten minutes, an exit or a silence, until a worker has stayed up and answered for a while, and for longer if that did not last.
func TestAWorkerThatKeepsFailingMakesWayForAStandIn(t *testing.T) {
	p, socket := startSocketSupervisor(t)
	standIn := standByForClaudeSocketLock(t, socket)
	rule := getSupervisorStatus(t, p.control).ClaudeSocketExitGuard
	steady := seconds(rule.ReturnAfterSeconds)

	killActiveWorker(t, p.control)
	p.clock.advance(seconds(rule.WindowSeconds) + time.Second) // which is too long ago to count
	for range p.config.ClaudeSocketYieldExits - 1 {
		requireServing(t, killActiveWorker(t, p.control), "after fewer exits than it takes")
	}
	silent, status := p.silenceActiveWorker(t), supervisorControlStatus{}
	for range p.config.WorkerProbeMisses {
		requireServing(t, getSupervisorStatus(t, p.control), "before the worker counts as silent")
		status = p.round(t, 0)
	}
	requireReplaced(t, status, silent, "after its misses")
	standIn.waitForLock(t, "after the last failure")
	requireYielded(t, status, "worker_exits", p.clock.Now().Add(steady), "after the last failure")
	if pid, err := answeringWorkerPID(p.config.Addr); err != nil || pid != status.Worker.PID {
		t.Fatalf("pid %d serves by TCP, %v; want the new worker", pid, err)
	}
	p.clock.advance(yieldStandbyGrace)
	waitForStandingBy(t, p.control, "seen")

	// A miss and an exit begin the steady time anew.
	p.silenceActiveWorker(t)
	requireYielded(t, p.round(t, 0), "worker_exits", p.clock.Now().Add(steady), "after a miss")
	p.clock.advance(steady / 2)
	until := p.clock.Now().Add(steady)
	requireYielded(t, killActiveWorker(t, p.control), "worker_exits", until, "after one more exit")
	p.clock.advance(steady - time.Second)
	time.Sleep(3 * claudeSocketLockPoll)
	requireYielded(t, getSupervisorStatus(t, p.control), "worker_exits", until, "a second too early")
	p.clock.advance(time.Second)
	waitForClaudeSocketWord(t, p.control, "waiting")
	standIn.release()
	waitForWorkerThroughClaudeSocket(t, socket, p.control)

	standIn = standByForClaudeSocketLock(t, socket)
	status = killActiveWorker(t, p.control)
	standIn.waitForLock(t, "after one more failure")
	if again := seconds(status.ClaudeSocketExitGuard.ReturnAfterSeconds); again <= steady {
		t.Errorf("a worker that failed right after the return has to stay up %s, and before that it was %s", again, steady)
	}
}

func waitForStandingBy(t *testing.T, control *http.Client, want string) {
	t.Helper()
	eventually(t, "standing_by is "+want, func() bool { return getSupervisorStatus(t, control).ClaudeSocketExitGuard.StandingBy == want })
}

// On a Mac without a stand-in, letting go of the socket leaves its sessions with nothing. The supervisor finds out within seconds and
// keeps the socket through further exits, until it has seen another process hold the lock.
func TestTheClaudeSocketStaysWhereNobodyStandsBy(t *testing.T) {
	looksOften(t)
	p, socket := startSocketSupervisor(t)
	fails := func() (status supervisorControlStatus) {
		for range p.config.ClaudeSocketYieldExits {
			status = killActiveWorker(t, p.control)
		}
		return status
	}
	if status := fails(); status.ClaudeSocket != "yielded" {
		t.Fatalf("claude_socket is %q after that many exits", status.ClaudeSocket)
	}
	p.clock.advance(yieldStandbyGrace)
	waitForStandingBy(t, p.control, "nobody")
	waitForWorkerThroughClaudeSocket(t, socket, p.control)
	requireServing(t, fails(), "after as many again")

	mustPostClaudeSocketRoute(t, p.control, "yield?for=1m")
	release := holdClaudeSocketLock(t, socket, "in an operator's yield")
	p.clock.advance(time.Minute)
	waitForStandingBy(t, p.control, "seen")
	release()
	waitForWorkerThroughClaudeSocket(t, socket, p.control)
	if status := fails(); status.ClaudeSocket != "yielded" {
		t.Fatalf("claude_socket is %q after the exits, with somebody standing by", status.ClaudeSocket)
	}
}

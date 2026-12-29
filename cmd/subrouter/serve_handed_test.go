//go:build !windows

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// socketHolder plays a supervisor that only holds sockets. The workers are the real serve.
type socketHolder struct {
	program, home, folder string
	provider              string
	private, public       string
	claude                string
	files                 []*os.File // private, public, claude
	patience              string     // --shutdown-timeout
	env                   []string
}

type handedWorker struct {
	cmd     *exec.Cmd
	address string // of its line
	line    *http.Client
	output  logFile
	exited  chan struct{}
}

// logFile is what a worker said. A file and no pipe, since one that outlives its shell would keep the test waiting for the end of it.
type logFile string

func (f logFile) String() string {
	said, _ := os.ReadFile(string(f))
	return string(said)
}

func holdSockets(t *testing.T, provider string) *socketHolder {
	t.Helper()
	h := &socketHolder{program: serveProgram(t), home: startFilesHome(t), folder: claudeSocketTestDir(t), provider: provider, patience: "20s",
		private: reserveSupervisorAddress(t), public: reserveSupervisorAddress(t)}
	h.claude = filepath.Join(h.folder, "claude.sock")
	putFile(t, config.PathIn(filepath.Join(h.home, "state")), fmt.Sprintf(`{"listen":%q,"public_listen":%q,"claude_socket":%q}`, h.private, h.public, h.claude))
	for _, one := range [][2]string{{"tcp", h.private}, {"tcp", h.public}, {"unix", h.claude}} {
		listener, err := net.Listen(one[0], one[1])
		if err != nil {
			t.Fatal(err)
		}
		if unix, ok := listener.(*net.UnixListener); ok {
			unix.SetUnlinkOnClose(false)
		}
		file, err := listener.(interface{ File() (*os.File, error) }).File()
		if err != nil {
			t.Fatal(err)
		}
		_ = listener.Close()
		// Fd makes the socket block, for every process that has it, unless the file was made of a socket that did.
		fd, err := syscall.Dup(int(file.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		_ = file.Close()
		held := os.NewFile(uintptr(fd), one[1])
		_ = syscall.SetNonblock(fd, true)
		t.Cleanup(func() { _ = held.Close() })
		h.files = append(h.files, held)
	}
	if os.Geteuid() == 0 {
		runCommand(t, "chown", "-R", "65534:65534", h.home, h.folder)
	}
	return h
}

// start starts a worker and returns once it answers. before is a line of shell in front of it.
func (h *socketHolder) start(t *testing.T, before string) *handedWorker {
	t.Helper()
	w := h.begin(t, before)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if response, err := w.line.Get("http://worker/_subrouter/ready"); err == nil {
			_ = response.Body.Close()
			return w
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker never answers its line:\n%s", w.output.String())
		}
	}
}

func (h *socketHolder) begin(t *testing.T, before string) *handedWorker {
	t.Helper()
	folder, err := os.MkdirTemp(h.folder, "w")
	if err != nil {
		t.Fatal(err)
	}
	address, line, err := openWorkerSocket(folder, "worker")
	if err != nil {
		t.Fatal(err)
	}
	defer line.Close()
	w := &handedWorker{address: address, line: unixHTTPClient(address), output: logFile(filepath.Join(folder, "log")), exited: make(chan struct{})}
	w.line.Timeout = 10 * time.Second
	w.cmd = exec.Command("/bin/sh", "-c", before+` exec "$0" "$@"`, h.program, "serve", "--addr", address,
		"--sessions", filepath.Join(h.home, "state", "sessions.json"), "--claude-upstream", h.provider, "--codex-upstream", h.provider+"/backend-api/codex",
		"--fetch-usage=false", "--sr-switch-interval", "1h", "--shutdown-timeout", h.patience)
	w.cmd.ExtraFiles = append([]*os.File{line}, h.files...)
	w.cmd.Env = append(append(os.Environ(), serveChildSandbox(h.home)...), serveWorkerEnv+"=1", "TMPDIR="+h.folder,
		"SUBROUTER_TEST_RETIRED_IDLE=1s", inheritedListenerFDEnv+"=3", handedSocketsEnv+"=private,public,claude",
		supervisorSocketEnv+"="+filepath.Join(h.folder, "sup.sock"), supervisorPIDEnv+"="+strconv.Itoa(os.Getpid()),
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=")
	w.cmd.Env = append(w.cmd.Env, h.env...)
	log, err := os.Create(string(w.output))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	w.cmd.Stdout, w.cmd.Stderr = log, log
	if os.Geteuid() == 0 {
		runCommand(t, "chown", "-R", "65534:65534", folder)
		w.cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	}
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = w.cmd.Wait()
		close(w.exited)
	}()
	t.Cleanup(func() {
		_ = w.cmd.Process.Kill()
		<-w.exited
		for _, pid := range h.workers() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return w
}

// workers are the processes that run this test's own copy of the program.
func (h *socketHolder) workers() (pids []int) {
	found, _ := exec.Command("pgrep", "-f", h.program+" serve").Output()
	for _, word := range strings.Fields(string(found)) {
		if pid, err := strconv.Atoi(word); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// serve tells the worker that it is the one.
func (w *handedWorker) serve(t *testing.T) *handedWorker {
	t.Helper()
	response, err := w.line.Post("http://worker"+servePath, "", nil)
	if err != nil || response.StatusCode != http.StatusNoContent {
		t.Fatalf("the worker does not begin to serve: %v %v\n%s", response, err, w.output.String())
	}
	_ = response.Body.Close()
	return w
}

func (w *handedWorker) gone(t *testing.T, limit time.Duration, when string) {
	t.Helper()
	select {
	case <-w.exited:
	case <-time.After(limit):
		_ = w.cmd.Process.Signal(syscall.SIGQUIT) // it says where it waits
		<-w.exited
		t.Fatalf("the worker is still there %s after %s:\n%s", limit, when, w.output.String())
	}
}

// who is the process that answers a new connection, by one of the ways in, or 0.
func (h *socketHolder) who(way string, limit time.Duration) int { return h.page(way, limit).PID }

// whoPublic tells two workers apart at the public address, where none says who it is: by its certificate.
func (h *socketHolder) whoPublic(t *testing.T) string {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", h.public, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("the public socket: %v", err)
	}
	defer conn.Close()
	return proxy.CertificateFingerprint(conn.ConnectionState().PeerCertificates[0].Raw)
}

func (h *socketHolder) page(way string, limit time.Duration) (page proxy.SettingsReport) {
	client := &http.Client{Timeout: limit, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			network, address := "tcp", h.private
			if way == handedClaude {
				network, address = "unix", h.claude
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}}}
	response, err := client.Get("http://" + h.private + proxy.SettingsPath)
	if err == nil {
		_ = json.NewDecoder(response.Body).Decode(&page)
		_ = response.Body.Close()
	}
	return page
}

// Two workers on the same sockets, as in every update. Measured on 2026-12-24: a worker that was told to leave and kept its
// listeners, as one behind today's supervisor does, took 30 to 44% of the new connections for as long as its last answer took.
func TestAWorkerThatLeavesAcceptsNobody(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: 2,200 connections to three daemons")
	}
	provider, end := slowProvider(t)
	h := holdSockets(t, provider)
	h.patience = "1s" // its last answer has an hour and not only this
	old := h.start(t, "")
	if pid := h.who(handedPrivate, 300*time.Millisecond); pid != 0 {
		t.Fatal("a worker that was not told to serve takes connections")
	}
	old.serve(t)
	for _, way := range []string{handedPrivate, handedClaude} {
		if pid := h.who(way, 10*time.Second); pid != old.cmd.Process.Pid {
			t.Fatalf("the %s socket is answered by %d, want %d\n%s", way, pid, old.cmd.Process.Pid, old.output.String())
		}
	}
	if page := h.page(handedPrivate, 10*time.Second); filepath.Base(page.Supervisor) != "sup.sock" || page.Untold != "" || len(page.Problems) > 0 || page.Settings.Listen != h.private {
		t.Errorf("the worker says %+v of itself", page)
	}
	oldPublic := h.whoPublic(t)
	client := &http.Client{Transport: &http.Transport{}}
	first, err := claudeTurnBy(client, h.private, "hi") // an agent keeps its connection
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, first.Body)
	_ = first.Body.Close()
	long, err := claudeTurnBy(client, h.private, "a long one")
	if err != nil || long.StatusCode != http.StatusOK {
		t.Fatalf("the long answer does not begin: %v %v", long, err)
	}

	for _, file := range []string{"public-tls-cert.pem", "public-tls-key.pem"} {
		if err := os.Remove(filepath.Join(h.home, "state", file)); err != nil {
			t.Fatal(err)
		}
	}
	next := h.start(t, "").serve(t)
	if err := old.cmd.Process.Signal(retireSignal); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(old.output.String(), "asking clients to reconnect"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the old worker does not leave")
		}
	}
	time.Sleep(100 * time.Millisecond)
	for i := range 1000 {
		for _, way := range []string{handedPrivate, handedClaude} {
			if pid := h.who(way, 10*time.Second); pid != next.cmd.Process.Pid {
				t.Fatalf("connection %d to the %s socket went to %d: want %d, and %d leaves", i, way, pid, next.cmd.Process.Pid, old.cmd.Process.Pid)
			}
		}
		if i < 200 && h.whoPublic(t) == oldPublic {
			t.Fatalf("connection %d to the public socket went to the worker that leaves", i)
		}
	}
	time.Sleep(3 * time.Second) // longer than it waits before it looks whether it is done
	select {
	case <-old.exited:
		t.Fatalf("the old worker left before its last answer was out:\n%s", old.output.String())
	default:
	}
	end()
	arrivesWhole(t, long, "in a worker that leaves")
	old.gone(t, 20*time.Second, "its last answer")
	if !old.cmd.ProcessState.Success() {
		t.Errorf("the old worker ended with %s:\n%s", old.cmd.ProcessState, old.output.String())
	}
}

// What a worker has is for its supervisor alone to read before it serves: nobody else is answered, not over control.sock either, and
// later the page is at no address where a client comes in.
func TestOnlyTheSupervisorAsksAWorkerThatDoesNotServe(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: real daemons that wait for each other")
	}
	h := holdSockets(t, friendlyProvider(t).URL)
	asked := func(client *http.Client, address string) (page proxy.SettingsReport) {
		t.Helper()
		response, err := client.Get("http://" + address + servePath)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		_ = json.NewDecoder(response.Body).Decode(&page)
		return page
	}
	w := h.start(t, "")
	if page := asked(w.line, "worker"); page.Accounts == nil || *page.Accounts != 5 || page.PID != w.cmd.Process.Pid {
		t.Fatalf("on its line the worker says %+v", page)
	}
	commands := filepath.Join(canonicalDir(filepath.Join(h.home, "state")), controlSockName)
	time.Sleep(controlSockEvery + time.Second)
	if unixAnswers(commands) {
		t.Error("a worker that was not chosen takes commands")
	}
	w.serve(t)
	for deadline := time.Now().Add(20 * time.Second); !unixAnswers(commands); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the worker that serves takes no commands:\n%s", w.output)
		}
	}
	for client, address := range map[*http.Client]string{http.DefaultClient: h.private, unixHTTPClient(h.claude): "api.anthropic.com"} {
		if page := asked(client, address); page.Accounts != nil {
			t.Errorf("a client at %s is told %+v", address, page)
		}
	}
}

// Somebody edits config.json between the supervisor's look at it and the worker's. What was handed over and is in the file no more is
// not served, or served with its guard: a 401 at the Claude socket makes Claude Code send the person's own login.
func TestAWorkerIsHandedMoreThanItsFileNames(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked"}}`)
	}))
	t.Cleanup(refusing.Close)
	h := holdSockets(t, refusing.URL)
	putFile(t, config.PathIn(filepath.Join(h.home, "state")), fmt.Sprintf(`{"listen":%q}`, h.private))
	w := h.start(t, "").serve(t)
	if pid := h.who(handedPrivate, 10*time.Second); pid != w.cmd.Process.Pid {
		t.Fatalf("the private socket is answered by %d:\n%s", pid, w.output.String())
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", h.claude)
	}}}
	response, err := claudeTurnBy(client, "api.anthropic.com", "hi")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		t.Error("a client of the Claude socket is told 401")
	}
}

// Claude Code comes in at the Claude socket with Anthropic's Host, or by address with this machine's. A real worker, with the sockets
// that a supervisor hands it, takes neither for a web page.
func TestAWorkerServesClaudeCodeWhereverItComesIn(t *testing.T) {
	h := holdSockets(t, friendlyProvider(t).URL)
	w := h.start(t, "").serve(t)
	for client, address := range map[*http.Client]string{unixHTTPClient(h.claude): "api.anthropic.com", http.DefaultClient: h.private} {
		answer, err := claudeTurnBy(client, address, "hi")
		if err != nil {
			t.Fatal(err)
		}
		_ = answer.Body.Close()
		if answer.StatusCode != http.StatusOK {
			t.Errorf("a turn to %s gets %d:\n%s", address, answer.StatusCode, w.output)
		}
	}
}

// A real bug, found on 2026-12-27: a worker opened its doors and asked for its signals afterwards. Of 540 on a busy machine 14 never
// heard that they had to leave, and on sockets that they were handed they would have accepted beside the next one for good. Two that
// were told to stop died on the spot. Here it is slow to ask, and is told as soon as any door is answered.
func TestToldAtOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: it waits for slow workers in real time")
	}
	h := holdSockets(t, friendlyProvider(t).URL)
	h.env = []string{"SUBROUTER_TEST_SLOW_SIGNALS=2s"}
	for _, told := range []os.Signal{retireSignal, syscall.SIGTERM} {
		w := h.begin(t, "")
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
			line, err := net.Dial("unix", w.address)
			if err == nil { // the socket is there from the start, and somebody has to answer
				_ = line.SetDeadline(time.Now().Add(5 * time.Millisecond))
				_, _ = io.WriteString(line, "GET /_subrouter/ready HTTP/1.1\r\nHost: worker\r\nConnection: close\r\n\r\n")
				_, err = line.Read(make([]byte, 1))
				_ = line.Close()
			}
			if err == nil || unixAnswers(filepath.Join(canonicalDir(filepath.Join(h.home, "state")), controlSockName)) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no door opens:\n%s", w.output)
			}
		}
		if err := w.cmd.Process.Signal(told); err != nil {
			t.Fatal(err)
		}
		w.gone(t, 20*time.Second, "it was told "+told.String())
		if !w.cmd.ProcessState.Success() {
			t.Fatalf("a worker that was told %s in its first moment ended with %s:\n%s", told, w.cmd.ProcessState, w.output)
		}
	}
}

// PATCHES section 38: a stop lets the answers under way end.
func TestAStopOfAHandedWorkerLetsAnswersEnd(t *testing.T) {
	provider, end := slowProvider(t)
	h := holdSockets(t, provider)
	w := h.start(t, "").serve(t)
	long, err := claudeTurnAt(h.private, "a long one")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	end()
	arrivesWhole(t, long, "at a stop")
	w.gone(t, 20*time.Second, "a stop")
	if !w.cmd.ProcessState.Success() {
		t.Errorf("the worker ended with %s:\n%s", w.cmd.ProcessState, w.output.String())
	}
}

// A supervisor that was killed left its worker with the sockets, and the next supervisor never got the address (run on 2026-12-24:
// 86 starts in 60 seconds). So a worker leaves with its parent: at once when it never served, and after its last answer else.
func TestAWorkerLeavesWithItsSupervisor(t *testing.T) {
	provider, end := slowProvider(t)
	h := holdSockets(t, provider)
	// The shell in between is the supervisor.
	const child = supervisorPIDEnv + `=$$ "$0" "$@" & wait; exit;`
	free := func(when string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if h.who(handedPrivate, 300*time.Millisecond) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s the worker still takes connections", when)
			}
		}
	}
	served := h.start(t, child).serve(t)
	pid := h.who(handedPrivate, 10*time.Second)
	long, err := claudeTurnAt(h.private, "a long one")
	if err != nil || pid == 0 || pid == served.cmd.Process.Pid {
		t.Fatalf("pid %d of %d, %v", pid, served.cmd.Process.Pid, err)
	}
	if err := served.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	free("with its supervisor gone")
	end()
	arrivesWhole(t, long, "when the supervisor was killed")

	h.env = []string{"SUBROUTER_TEST_RETIRED_IDLE=1m"} // it has nobody to wait for
	tried := h.start(t, child)
	if err := tried.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		left := h.workers()
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a worker that never served is still there: %d", left)
		}
	}
}

// PATCHES section 77.1: too many open files never end an accept loop.
func TestAWorkerAcceptsAgainWhenItHasDescriptors(t *testing.T) {
	h := holdSockets(t, friendlyProvider(t).URL)
	w := h.start(t, "ulimit -n 100;").serve(t)
	var open []net.Conn
	for range 150 {
		conn, err := net.DialTimeout("tcp", h.private, time.Second)
		if err != nil {
			break
		}
		open = append(open, conn)
	}
	if pid := h.who(handedPrivate, time.Second); pid != 0 {
		t.Fatalf("the worker has descriptors left, and the test proves nothing")
	}
	for _, conn := range open {
		_ = conn.Close()
	}
	if pid := h.who(handedPrivate, 20*time.Second); pid != w.cmd.Process.Pid {
		t.Fatalf("the worker accepts no more:\n%s", w.output.String())
	}
}

// Whether a build could be this machine's supervisor, before it is one.
func TestSuperviseCheck(t *testing.T) {
	home := sandboxHostConfig(t)
	check := func(more ...string) error {
		return supervise(append([]string{"--check", "--control-socket", "/x/s.sock", "--worker-bin", "/x/subrouter"}, more...))
	}
	if err := check("--worker-stop-grace", "2m", "--", "--fetch-usage=false"); err != nil {
		t.Fatal(err)
	}
	for _, wrong := range [][]string{{"--no-such-flag"}, {"--control-socket", "s.sock"}, {"--ready-timeout", "0s"}, {"--", "--unix-socket", "/x/claude.sock"}} {
		if err := check(wrong...); err == nil {
			t.Errorf("%q passes, and a supervisor with it does not start", wrong)
		}
	}
	putFile(t, config.PathIn(filepath.Join(home, "state")), `{"listen":`)
	if err := check(); err == nil {
		t.Error("a config.json that cannot be read passes")
	}
}

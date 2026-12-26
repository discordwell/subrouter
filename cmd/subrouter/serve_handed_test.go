//go:build !windows

package main

import (
	"bytes"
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
}

type handedWorker struct {
	cmd    *exec.Cmd
	line   *http.Client
	output *lockedBuffer
	exited chan struct{}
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

// start starts a worker and returns once it is ready. before is a line of shell in front of it.
func (h *socketHolder) start(t *testing.T, before string) *handedWorker {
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
	w := &handedWorker{line: unixHTTPClient(address), output: &lockedBuffer{}, exited: make(chan struct{})}
	w.line.Timeout = 10 * time.Second
	w.cmd = exec.Command("/bin/sh", "-c", before+` exec "$0" "$@"`, h.program, "serve", "--addr", address,
		"--sessions", filepath.Join(h.home, "state", "sessions.json"), "--claude-upstream", h.provider, "--codex-upstream", h.provider+"/backend-api/codex",
		"--fetch-usage=false", "--sr-switch-interval", "1h", "--shutdown-timeout", h.patience)
	w.cmd.ExtraFiles = append([]*os.File{line}, h.files...)
	w.cmd.Env = append(append(os.Environ(), serveChildSandbox(h.home)...), serveWorkerEnv+"=1", "TMPDIR="+h.folder,
		"SUBROUTER_TEST_RETIRED_IDLE=1s", inheritedListenerFDEnv+"=3", handedSocketsEnv+"=private,public,claude",
		supervisorSocketEnv+"="+filepath.Join(h.folder, "sup.sock"), supervisorPIDEnv+"="+strconv.Itoa(os.Getpid()),
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=")
	w.cmd.Stdout, w.cmd.Stderr = w.output, w.output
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
	})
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
		t.Fatalf("the worker is still there %s after %s:\n%s", limit, when, w.output.String())
	}
}

// who is the process that answers a new connection, by one of the ways in, or 0.
func (h *socketHolder) who(way string, limit time.Duration) int { return h.page(way, limit).PID }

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

// slowProvider answers a turn that asks for a long one until the test ends it, one with a bad login 401, and any other at once.
func slowProvider(t *testing.T) (url string, end func()) {
	t.Helper()
	ended := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte("a long one")) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-ended:
				_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				return
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, func() { close(ended) }
}

func claudeTurnAt(address, text string) (*http.Response, error) {
	request, err := http.NewRequest(http.MethodPost, "http://"+address+claudeTurns, strings.NewReader(`{"model":"claude-opus-4-6","max_tokens":1,"messages":[{"role":"user","content":"`+text+`"}]}`))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer x")
	return http.DefaultClient.Do(request)
}

func arrivesWhole(t *testing.T, long *http.Response, when string) {
	t.Helper()
	defer long.Body.Close()
	if whole, err := io.ReadAll(long.Body); err != nil || !strings.Contains(string(whole), "message_stop") {
		t.Errorf("the long answer broke %s: %v %.200q", when, err, whole)
	}
}

// Two workers on the same sockets, as in every update. Measured on 2026-12-24: a worker that was told to leave and kept its
// listeners, as one behind today's supervisor does, took 30 to 44% of the new connections for as long as its last answer took.
func TestAWorkerThatLeavesAcceptsNobody(t *testing.T) {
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
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if response, err := client.Get("https://" + h.public + "/_subrouter/health"); err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("the public socket: %v %v\n%s", response, err, old.output.String())
	}
	long, err := claudeTurnAt(h.private, "a long one")
	if err != nil || long.StatusCode != http.StatusOK {
		t.Fatalf("the long answer does not begin: %v %v", long, err)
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

	tried := h.start(t, child)
	if err := tried.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		left, _ := exec.Command("pgrep", "-f", h.program+" serve").Output()
		if len(bytes.Fields(left)) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still there: %s", left)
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
	if err := check("--no-such-flag"); err == nil {
		t.Error("a flag that this build does not know passes")
	}
	putFile(t, config.PathIn(filepath.Join(home, "state")), `{"listen":`)
	if err := check(); err == nil {
		t.Error("a config.json that cannot be read passes")
	}
}

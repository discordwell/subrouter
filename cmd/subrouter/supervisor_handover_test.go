//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

// supervisedServe is `subrouter supervise` with the real serve as its worker,
// each a child of the test binary, on both listeners a box has.
type supervisedServe struct {
	args        []string
	env         []string
	control     *http.Client
	private     string
	public      string
	token       string // of another machine
	drainSocket string
	output      *lockedBuffer
	process     *exec.Cmd
	exited      chan struct{}
}

func startSupervisedServe(t *testing.T, upstream string) *supervisedServe {
	t.Helper()
	sandboxHostConfig(t)
	dir := claudeSocketTestDir(t)
	if err := accounts.DefaultCodexStore().SaveStored(accounts.StoredCodexAccount{
		Email:                 "worker@example.com",
		OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin,
		AddedAt:               time.Now().UTC().Format(time.RFC3339),
		Auth:                  codexAuthValidFor("worker@example.com", "acct_worker", 30*24*time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	s := &supervisedServe{
		private:     reserveSupervisorAddress(t),
		public:      reserveSupervisorAddress(t),
		drainSocket: filepath.Join(dir, "drain.sock"),
		output:      &lockedBuffer{},
		exited:      make(chan struct{}),
	}
	state := storepath.StateDir()
	if err := config.Change(state, "", func(settings *config.Settings) error {
		settings.Listen, settings.PublicListen = s.private, s.public
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var err error
	if s.token, _, err = (accesstoken.Store{Path: accesstoken.PathIn(state)}).Mint("laptop", accesstoken.RolePeer, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(dir, "control.sock")
	s.control = unixHTTPClient(control)
	s.control.Timeout = 2 * time.Minute
	s.args = []string{
		"supervise", "--addr", s.private, "--control-socket", control, "--worker-bin", os.Args[0],
		"--ready-timeout", "20s", "--drain-timeout", "1m", "--worker-stop-grace", "10s", "--",
		"--public-addr", s.public, "--codex-upstream", upstream + "/backend-api/codex",
		"--sr-switch-interval", "1h", "--fetch-usage=false",
	}
	s.env = append(os.Environ(),
		serveWorkerEnv+"=1", "SUBROUTER_DRAIN_SOCKET="+s.drainSocket, "SUBROUTER_STUCK_AFTER=2s",
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=")
	s.process = exec.Command(os.Args[0], s.args...)
	s.process.Env, s.process.Stdout, s.process.Stderr = s.env, s.output, s.output
	if err := s.process.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.process.Wait(); close(s.exited) }()
	t.Cleanup(func() {
		_ = s.process.Process.Signal(syscall.SIGTERM)
		select {
		case <-s.exited:
		case <-time.After(30 * time.Second):
			_ = s.process.Process.Kill()
		}
		if t.Failed() {
			t.Logf("the supervisor and its workers said:\n%s", s.output.String())
		}
	})
	deadline := time.Now().Add(time.Minute)
	for {
		if response, err := s.control.Get("http://supervisor/_subrouter/supervisor-status"); err == nil {
			_ = response.Body.Close()
			return s
		}
		if time.Now().After(deadline) {
			t.Fatal("the supervisor never served")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *supervisedServe) activePID(t *testing.T) int {
	t.Helper()
	response, err := s.control.Get("http://supervisor/_subrouter/supervisor-status")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var status struct {
		ActiveWorker struct {
			PID int `json:"pid"`
		} `json:"active_worker"`
	}
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	return status.ActiveWorker.PID
}

// post sends one Codex turn on its own connection. turn names what the
// upstream does with it.
func (s *supervisedServe) post(base, turn string) (*http.Response, error) {
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // the box's pin is not this test's subject
	}}
	req, err := http.NewRequest(http.MethodPost, base+"/v1/responses", strings.NewReader(`{"model":"gpt-test","stream":true,"input":"`+turn+`"}`))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("X-Subrouter-Agent", "codex")
	req.Header.Set("X-Subrouter-Session", "session-"+url.PathEscape(turn))
	return client.Do(req)
}

// The drain of 2026-12-22: a box waited 6 minutes for two requests that moved
// nothing, and served nobody. A handover serves throughout, on both listeners.
// It cuts and names a stuck request, and leaves one that still streams alone.
func TestAHandoverServesThroughoutAndCutsOnlyWhatIsStuck(t *testing.T) {
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		event := func(data string) {
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: "+data+"\n\n")
			_ = http.NewResponseController(w).Flush()
		}
		switch {
		case bytes.Contains(body, []byte("stuck")):
			<-r.Context().Done()
			return
		case bytes.Contains(body, []byte("streaming")):
			for {
				event(`{"type":"response.output_text.delta","delta":"x"}`)
				select {
				case <-finish:
					event(`{"type":"response.output_text.delta","delta":"last"}`)
				case <-r.Context().Done():
					return
				case <-time.After(200 * time.Millisecond):
					continue
				}
				break
			}
		}
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n")
	}))
	t.Cleanup(upstream.Close)
	s := startSupervisedServe(t, upstream.URL)
	doors := map[string]string{"private": "http://" + s.private, "public": "https://" + s.public}
	oldPID := s.activePID(t)

	streams := map[string]*http.Response{}
	type answer struct {
		response *http.Response
		err      error
	}
	stuck := map[string]chan answer{}
	for name, base := range doors {
		response, err := s.post(base, "streaming "+name)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("%s stream = %v, %v", name, response, err)
		}
		defer response.Body.Close()
		streams[name] = response
		stuck[name] = make(chan answer, 1)
		go func() {
			response, err := s.post(base, "stuck "+name)
			stuck[name] <- answer{response, err}
		}()
	}
	time.Sleep(300 * time.Millisecond) // let the stuck turns reach the upstream

	reload := exec.Command(os.Args[0], append([]string{"supervise", "--reload"}, s.args[1:]...)...)
	reload.Env = s.env
	if output, err := reload.CombinedOutput(); err != nil {
		t.Fatalf("reload: %v\n%s", err, output)
	}
	newPID := s.activePID(t)
	if newPID == oldPID {
		t.Fatal("the reload changed no worker")
	}
	for name, base := range doors {
		response, err := s.post(base, "quick "+name)
		if err != nil {
			t.Fatalf("a new %s request during the drain: %v", name, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("a new %s request during the drain = %d", name, response.StatusCode)
		}
		select {
		case cut := <-stuck[name]:
			if cut.err != nil {
				t.Fatalf("the stuck %s request ended in %v, want a 502", name, cut.err)
			}
			_ = cut.response.Body.Close()
			if cut.response.StatusCode != http.StatusBadGateway || cut.response.Header.Get("X-Subrouter-Reason") != "stuck_in_drain" {
				t.Fatalf("the stuck %s request got %d %v", name, cut.response.StatusCode, cut.response.Header)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("the stuck %s request still holds the old worker", name)
		}
	}
	if err := syscall.Kill(oldPID, 0); err != nil {
		t.Fatalf("the old worker left before its streams ended: %v", err)
	}
	close(finish)
	for name, response := range streams {
		rest, err := io.ReadAll(response.Body)
		if err != nil || !strings.Contains(string(rest), "last") || !strings.Contains(string(rest), "response.completed") {
			t.Fatalf("the %s stream ended with %v and lost its end: %.300q", name, err, rest)
		}
	}
	for deadline := time.Now().Add(30 * time.Second); syscall.Kill(oldPID, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the old worker outlived its last request")
		}
	}
	if count := strings.Count(s.output.String(), "stuck request cut"); count != len(doors) {
		t.Fatalf("%d stuck requests logged, want %d", count, len(doors))
	}
	if !strings.Contains(s.output.String(), `phase="waiting for the provider's answer"`) {
		t.Fatal("the log does not say what the stuck requests waited for")
	}
}

// A drain and its undo reach the worker that serves, whichever that is.
func TestTheDrainSocketReachesTheActiveWorker(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(upstream.Close)
	s := startSupervisedServe(t, upstream.URL)
	ask := func(method, verb string) map[string]any {
		t.Helper()
		code, body, err := drainSocketRequest(s.drainSocket, method, "/_subrouter/"+verb)
		if err != nil || code != http.StatusOK {
			t.Fatalf("%s = %d %s, %v", verb, code, body, err)
		}
		var status map[string]any
		if err := json.Unmarshal([]byte(body), &status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	if status := ask(http.MethodPost, "drain"); status["draining"] != true {
		t.Fatalf("after a drain: %v", status)
	}
	upgradeSupervisor(t, s.control)
	if status := ask(http.MethodGet, "drain-status"); status["draining"] != false {
		t.Fatalf("the new worker starts drained: %v", status)
	}
	if code, _, err := drainSocketRequest(s.drainSocket, http.MethodGet, "/_subrouter/accounts"); err != nil || code != http.StatusNotFound {
		t.Fatalf("accounts over the drain socket = %d, %v; want 404", code, err)
	}
}

// systemd holds a box's private address and passes it to the supervisor.
func TestTheSupervisorServesTheSocketSystemdPasses(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	file, err := listener.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	dir := claudeSocketTestDir(t)
	// Through a shell, because LISTEN_PID is the pid of the process itself.
	command := exec.Command("/bin/sh", "-c", `LISTEN_PID=$$ LISTEN_FDS=1 exec "$0" "$@"`, os.Args[0],
		"supervise", "--addr", listener.Addr().String(), "--control-socket", filepath.Join(dir, "control.sock"), "--worker-bin", os.Args[0])
	command.ExtraFiles = []*os.File{file}
	output := &lockedBuffer{}
	command.Env = append(os.Environ(), "SUBROUTER_TEST_SUPERVISE=1", "SUBROUTER_DRAIN_SOCKET=off")
	command.Stdout, command.Stderr = output, output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Signal(syscall.SIGTERM)
		_ = command.Wait()
	})
	// The port is bound throughout, so this waits in its queue.
	client := &http.Client{Timeout: time.Minute}
	response, err := client.Get("http://" + listener.Addr().String() + "/")
	if err != nil {
		t.Fatalf("%v\n%s", err, output.String())
	}
	body, _ := bufio.NewReader(response.Body).ReadString(0)
	_ = response.Body.Close()
	if body != "fake-worker" {
		t.Fatalf("answered %q\n%s", body, output.String())
	}
}

func TestPublicAddrOf(t *testing.T) {
	for args, want := range map[string]string{
		"--public-addr 0.0.0.0:1":                      "0.0.0.0:1",
		"--public-addr=[::]:2 --x":                     "[::]:2",
		"-public-addr :3":                              ":3",
		"--public-addr :4 --public-addr :5":            ":5",
		"--public-admin --sessions /x/public-addr --y": "",
		"public-addr :6":                               "",
		"--public-addr":                                "",
	} {
		if got := publicAddrOf(strings.Fields(args)); got != want {
			t.Errorf("publicAddrOf(%q) = %q, want %q", args, got, want)
		}
	}
}

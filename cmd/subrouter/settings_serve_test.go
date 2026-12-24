//go:build !windows

package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// supervisedChild is `subrouter supervise` over home, with the real serve as its worker. Both are this build's, and supervise opens
// its address as every one before it has: after its first worker is ready, and without a word to it. The supervisor that the Mac
// runs was tried by hand (step 12); it is no part of this test.
type supervisedChild struct {
	*serveChild
	control *http.Client
}

func superviseIn(t *testing.T, program, home, provider, address string, env []string, args ...string) (s supervisedChild, stopped bool) {
	t.Helper()
	dir := claudeSocketTestDir(t) // short enough for the workers' sockets
	s.control = unixHTTPClient(filepath.Join(dir, "sup.sock"))
	s.control.Timeout = time.Minute
	argv := append([]string{"supervise", "--addr", address, "--control-socket", filepath.Join(dir, "sup.sock"), "--worker-bin", program,
		"--ready-timeout", "30s", "--worker-stop-grace", "1s", "--drain-timeout", "5s", "--",
		"--sessions", filepath.Join(home, "state", "sessions.json"), "--claude-upstream", provider, "--codex-upstream", provider + "/backend-api/codex",
		"--fetch-usage=false", "--sr-switch-interval", "1h"}, args...)
	s.serveChild = &serveChild{base: "http://" + address, output: &lockedBuffer{}, exited: make(chan struct{}), cmd: exec.Command(program, argv...)}
	s.cmd.Env = append(append(os.Environ(), serveChildSandbox(home)...), append([]string{serveWorkerEnv + "=1", "TMPDIR=" + dir,
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY="}, env...)...)
	s.cmd.Stdout, s.cmd.Stderr = s.output, s.output
	if os.Geteuid() == 0 {
		runCommand(t, "chown", "-R", "65534:65534", home, dir)
		s.cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	}
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = s.cmd.Wait()
		close(s.exited)
	}()
	t.Cleanup(func() {
		_ = s.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-s.exited:
		case <-time.After(30 * time.Second):
			_ = s.cmd.Process.Kill()
		}
	})
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		select {
		case <-s.exited:
			return s, true
		default:
		}
		if response, err := s.control.Get("http://supervisor/_subrouter/supervisor-status"); err == nil {
			_ = response.Body.Close()
			return s, false
		}
	}
	t.Fatalf("the supervisor neither serves nor leaves:\n%s", s.output.String())
	return s, true
}

// workerSocket is a socket on which the active worker takes what its supervisor hands over: worker, public or drain.
func (s supervisedChild) workerSocket(t *testing.T, name string) string {
	t.Helper()
	response, err := s.control.Get("http://supervisor/_subrouter/supervisor-status")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var status struct {
		Active struct {
			Address string `json:"address"`
		} `json:"active"`
	}
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(filepath.Dir(status.Active.Address), name+".sock")
}

// With the address in the file that the supervisor opens, or none and the default, the daemon comes up, again after a restart of
// the supervisor too, and names no disagreement. Until 2026-12-23 the worker took the address first and the supervisor ended with
// "address already in use", each time.
func TestAConfigJSONLeavesTheSupervisorItsAddress(t *testing.T) {
	provider, program, home := friendlyProvider(t), serveProgram(t), startFilesHome(t)
	for _, name := range []string{"cloud.json", "state/peers.json"} { // they would say something else than the file
		if err := os.Remove(filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	address := reserveSupervisorAddress(t)
	report := func(s supervisedChild) (report proxy.SettingsReport, health string) {
		t.Helper()
		for path, into := range map[string]any{proxy.SettingsPath: &report, "/_subrouter/health": &struct{ Settings *string }{&health}} {
			response, err := http.Get(s.base + path)
			if err != nil {
				t.Fatal(err)
			}
			err = json.NewDecoder(response.Body).Decode(into)
			_ = response.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		return report, health
	}
	child, stopped := superviseIn(t, program, home, provider.URL, address, nil)
	if stopped {
		t.Fatalf("without a config.json it does not come up:\n%s", child.output.String())
	}
	if got, _ := report(child); got.Settings.Listen != address || got.Before["listen"] != "--addr" {
		t.Errorf("without the file the daemon says that it listens on %q (from %q), want the supervisor's %s", got.Settings.Listen, got.Before["listen"], address)
	}
	child.stop(t, syscall.SIGTERM, time.Minute)

	putFile(t, config.PathIn(filepath.Join(home, "state")), fmt.Sprintf(`{"listen":%q,"claim_resets":true}`, address))
	for _, start := range []string{"the first start", "a restart"} {
		child, stopped = superviseIn(t, program, home, provider.URL, address, nil)
		if stopped {
			t.Fatalf("%s with a config.json:\n%s", start, child.output.String())
		}
		upgradeSupervisor(t, child.control)
		if got, health := report(child); !got.File || len(got.Disagree) > 0 || health != "" || got.Settings.Listen != address || filepath.Base(got.Supervisor) != "sup.sock" {
			t.Errorf("%s: the daemon says %+v, and health %q; want no disagreement", start, got, health)
		}
		if said := child.output.String(); strings.Contains(said, "is not opened") || strings.Contains(said, "says something else") {
			t.Errorf("%s: a false alarm in the log:\n%s", start, said)
		}
		child.stop(t, syscall.SIGTERM, time.Minute)
	}
}

// Where the file names another address than the supervisor, it is opened after the supervisor has its own, since the two can be in
// each other's way, and not at all when nobody can tell which one that is.
func TestANewAddressWaitsForTheSupervisors(t *testing.T) {
	before, listen := reserveSupervisorAddress(t), reserveSupervisorAddress(t)
	start := func(before string) *worker {
		w := &worker{serveSettings: serveSettings{fromFile: true, supervised: true, settings: config.Settings{Listen: listen}}}
		w.openedBefore.listen = before
		w.server.Lifecycle = proxy.NewLifecycle()
		server := &http.Server{Handler: http.NotFoundHandler()}
		t.Cleanup(func() { _ = server.Close() })
		w.startNewAddress(server, func(net.Addr) error { return nil })
		return w
	}
	log := captureDefaultLog(t)
	start("")
	if !strings.Contains(log.String(), "is not opened") {
		t.Errorf("an address that may be the supervisor's own is left without a word: %s", log.String())
	}
	w := start(before)
	time.Sleep(300 * time.Millisecond)
	if tcpAnswers(listen) {
		t.Fatal("the worker opened its address before the supervisor had opened its own")
	}
	supervisor, err := net.Listen("tcp", before)
	if err != nil {
		t.Fatal(err)
	}
	defer supervisor.Close()
	until := func(want bool, what string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); tcpAnswers(listen) != want; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	until(true, "the worker never opened its address")
	w.server.Lifecycle.Retire()
	until(false, "a retired worker still takes connections at the address that it opened itself, where the next one listens")
}

func TestSupervisorOf(t *testing.T) {
	for line, want := range map[string]string{
		"/x/bin/subrouter-supervisor supervise --addr 127.0.0.1:4444 --control-socket /x/s.sock --worker-bin /x/bin/subrouter --worker-stop-grace 2m --worker-config /x/worker-config.json -- --cloud-config /x/cloud.json --addr 127.0.0.1:1": "127.0.0.1:4444",
		"subrouter supervise --local-data-socket /x/data.sock --control-socket /x/s.sock --worker-bin /x/bin/subrouter":                                                                                                                        "127.0.0.1:31415",
		"subrouter supervise --addr=100.64.0.7:31415 --worker-bin /x -- --public-addr 0.0.0.0:31416":                                                                                                                                           "100.64.0.7:31415",
		"subrouter supervise --addr 127.0.0.1:4444 --expect-proxy-protocol --worker-bin /x":                                                                                                                                                    "",
		"/sbin/launchd": "",
		"":              "",
	} {
		got, err := supervisorOf(func() ([]string, error) { return strings.Fields(line), nil })
		if got.Addr != want || (err == nil) != (want != "") || strings.Contains(line, "/x/s.sock") && got.ControlSocket != "/x/s.sock" {
			t.Errorf("%q: %q, commands at %q, %v; want %q", line, got.Addr, got.ControlSocket, err, want)
		}
	}
	if _, err := supervisorOf(func() ([]string, error) { return nil, os.ErrPermission }); !errors.Is(err, os.ErrPermission) {
		t.Errorf("a command line that cannot be read: %v", err)
	}
	// The kernel's own answer, on this system.
	if line, err := parentArgs(); err != nil || len(line) == 0 || line[0] == "" || strings.Contains(strings.Join(line, " "), "PATH=") {
		t.Errorf("the command line of this process's parent is %q, %v", line, err)
	}
}

// The whole serve on config.json, under a supervisor that knows nothing of it and opens the two addresses of the service file:
// those of config.json are served beside them, its token is asked of this machine and taken from nobody else, turns count while it
// runs, and a torn file costs nothing.
func TestServeOnConfigJSONUnderASupervisorFromBeforeIt(t *testing.T) {
	provider, program, home := friendlyProvider(t), serveProgram(t), startFilesHome(t)
	state := filepath.Join(home, "state")
	at := map[string]string{}
	for _, name := range []string{"old private", "old public", "new private", "new public"} {
		at[name] = reserveSupervisorAddress(t)
	}
	settings := func(turns int) string {
		return fmt.Sprintf(`{"listen":%q,"public_listen":%q,"token":"s3cret-own","turns":%d}`, at["new private"], at["new public"], turns)
	}
	putFile(t, config.PathIn(state), settings(12))
	start := func() supervisedChild {
		child, stopped := superviseIn(t, program, home, provider.URL, at["old private"], []string{"SUBROUTER_PROXY_TOKEN=shared", "SUBROUTER_ADMIN_TOKEN=shared-admin"},
			"--public-addr", at["old public"])
		if stopped {
			t.Fatalf("serve does not start on config.json:\n%s", child.output.String())
		}
		for deadline := time.Now().Add(20 * time.Second); !tcpAnswers(at["new private"]); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the address of config.json is not served:\n%s", child.output.String())
			}
		}
		return child
	}
	var child supervisedChild
	// ask is one request at an address. At an old one it comes from a place that is named to the worker as its supervisor does.
	ask := func(address, from, token, method, path string) (int, string) {
		client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
			DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				if !strings.HasPrefix(address, "old") {
					return (&net.Dialer{}).DialContext(ctx, "tcp", at[address])
				}
				conn, err := (&net.Dialer{}).DialContext(ctx, "unix", child.workerSocket(t, map[string]string{"old private": "worker", "old public": "public"}[address]))
				if err == nil {
					_, err = fmt.Fprintf(conn, "PROXY TCP4 %s 100.64.0.1 43210 31415\r\n", from)
				}
				return conn, err
			}}}
		scheme := "http://"
		if strings.HasSuffix(address, "public") {
			scheme = "https://"
		}
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"model":"claude-opus-4-6","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
		}
		req, err := http.NewRequest(method, scheme+at[address]+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		answer, _ := io.ReadAll(bufio.NewReader(resp.Body))
		return resp.StatusCode, string(answer)
	}
	report := func() (report proxy.SettingsReport) {
		code, body := ask("old private", "127.0.0.1", "", http.MethodGet, proxy.SettingsPath)
		if code != http.StatusOK || strings.Contains(body, "s3cret") || json.Unmarshal([]byte(body), &report) != nil {
			t.Fatalf("the page of the settings: %d %s", code, body)
		}
		return report
	}

	child = start()
	for _, c := range []struct {
		address, from, token string
		want                 int
	}{
		{"old private", "127.0.0.1", "s3cret-own", 200},
		{"new private", "127.0.0.1", "s3cret-own", 200},
		{"old private", "127.0.0.1", "", 401},
		{"new private", "127.0.0.1", "", 401},
		{"old private", "100.64.0.9", "s3cret-own", 401}, // from another machine it is no credential
		{"old public", "198.51.100.7", "s3cret-own", 401},
		{"new public", "127.0.0.1", "s3cret-own", 401},
		{"old private", "127.0.0.1", "shared", 401}, // the shared tokens of the environment open nothing beside the file
		{"old private", "100.64.0.9", "shared-admin", 401},
		{"old public", "198.51.100.7", "shared", 401},
	} {
		if code, body := ask(c.address, c.from, c.token, http.MethodPost, claudeTurns); code != c.want {
			t.Errorf("a turn at the %s address from %s with %q: %d %s, want %d\n%s", c.address, c.from, c.token, code, body, c.want, child.output.String())
		}
	}
	for _, address := range []string{"old public", "new public"} {
		if code, body := ask(address, "198.51.100.7", "", http.MethodGet, "/_subrouter/health"); code != http.StatusOK {
			t.Errorf("the %s address: %d %s", address, code, body)
		}
	}
	if code, body := ask("old private", "100.64.0.9", "", http.MethodGet, proxy.SettingsPath); code == http.StatusOK && strings.Contains(body, "s3cret") {
		t.Errorf("the page of the settings holds a token: %s", body)
	}
	if got := report(); !got.File || got.Settings.Turns != 12 || got.Settings.Token == "" || len(got.Problems)+len(got.Waiting) > 0 || got.Broken != "" {
		t.Fatalf("the daemon says %+v", got)
	}

	putFile(t, config.PathIn(state), settings(17))
	if got := report(); got.Settings.Turns != 17 || len(got.Waiting) > 0 {
		t.Errorf("turns were changed, and the daemon says %+v", got)
	}
	limited := time.Now().Add(20 * time.Second)
	for !strings.Contains(child.output.String(), `limit\":17`) && time.Now().Before(limited) {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(child.output.String(), `limit\":17`) {
		t.Errorf("the running daemon does not take 17 turns:\n%s", child.output.String())
	}

	// Another token: sr gives it to new agents at once, and those that run have the old one until the next worker.
	turn := func(token string) int {
		code, _ := ask("new private", "127.0.0.1", token, http.MethodPost, claudeTurns)
		return code
	}
	putFile(t, config.PathIn(state), strings.Replace(settings(17), "s3cret-own", "s3cret-next", 1))
	if fresh, running, none := turn("s3cret-next"), turn("s3cret-own"), turn(""); fresh != 200 || running != 200 || none != 401 {
		t.Errorf("after a change of the token a new agent gets %d, one that runs %d, and one without a token %d", fresh, running, none)
	}
	// An agent that keeps its connection keeps the old worker, which must not take what comes to the new addresses.
	kept, err := net.Dial("tcp", at["old private"])
	if err != nil {
		t.Fatal(err)
	}
	defer kept.Close()
	upgradeSupervisor(t, child.control)
	startedAt := func(address string) string {
		code, body := ask(address, "127.0.0.1", "", http.MethodGet, "/_subrouter/drain-status")
		var status struct {
			StartedAt string `json:"started_at"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &status) != nil || status.StartedAt == "" {
			t.Fatalf("drain-status at the %s address: %d %s", address, code, body)
		}
		return status.StartedAt
	}
	time.Sleep(time.Second) // the old worker has been told by then
	for range 20 {
		if got, want := startedAt("new private"), startedAt("old private"); got != want {
			t.Fatalf("after an update the address of config.json is answered by the worker of %s, and the supervisor's by that of %s", got, want)
		}
	}
	if fresh, running := turn("s3cret-next"), turn("s3cret-own"); fresh != 200 || running != 401 {
		t.Errorf("the next worker answers the new token %d and the one before it %d", fresh, running)
	}
	putFile(t, config.PathIn(state), settings(17))
	child.stop(t, syscall.SIGTERM, time.Minute)
	child = start()

	putFile(t, config.PathIn(state), `{"listen":`)
	child.stop(t, syscall.SIGTERM, time.Minute)
	child = start()
	if code, _ := ask("new private", "127.0.0.1", "s3cret-own", http.MethodPost, claudeTurns); code != http.StatusOK {
		t.Errorf("on a torn file the last good copy does not count: a turn is answered %d", code)
	}
	if code, _ := ask("new private", "127.0.0.1", "", http.MethodPost, claudeTurns); code != http.StatusUnauthorized {
		t.Errorf("a torn file opened the pool to this machine: %d", code)
	}
	if got := report(); got.Broken == "" {
		t.Errorf("the daemon does not say that the file is torn: %+v", got)
	}
	if said := child.output.String(); strings.Contains(said, "s3cret") {
		t.Errorf("the log holds a token:\n%s", said)
	}
}

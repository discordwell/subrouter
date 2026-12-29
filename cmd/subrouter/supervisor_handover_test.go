//go:build !windows

package main

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
)

// The drain of 2026-12-22: a box waited 6 minutes for two requests that moved nothing, and served nobody. A new worker serves
// throughout, at both addresses of a box. The old one cuts and names a stuck request, and leaves one that still streams alone.
func TestAHandoverServesThroughoutAndCutsOnlyWhatIsStuck(t *testing.T) {
	slow, end := slowProvider(t)
	rest, err := url.Parse(slow)
	if err != nil {
		t.Fatal(err)
	}
	others := httputil.NewSingleHostReverseProxy(rest)
	others.FlushInterval = -1
	reached := make(chan bool, 9)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Body = io.NopCloser(bytes.NewReader(body)); bytes.Contains(body, []byte("a stuck one")) {
			reached <- true
			<-r.Context().Done()
			return
		}
		others.ServeHTTP(w, r)
	}))
	t.Cleanup(provider.Close)

	home, private, public := startFilesHome(t), reserveSupervisorAddress(t), reserveSupervisorAddress(t)
	state := filepath.Join(home, "state")
	putFile(t, config.PathIn(state), fmt.Sprintf(`{"listen":%q,"public_listen":%q}`, private, public))
	token, _, err := (accesstoken.Store{Path: accesstoken.PathIn(state)}).Mint("laptop", accesstoken.RolePeer, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	s, stopped := superviseIn(t, serveProgram(t), home, provider.URL, private, []string{"SUBROUTER_STUCK_AFTER=2s", "SUBROUTER_TEST_RETIRED_IDLE=1s"})
	if stopped {
		t.Fatalf("the supervisor does not start:\n%s", s.output)
	}
	turn := func(door, what string) *http.Response {
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		request, _ := http.NewRequest(http.MethodPost, door+claudeTurns, strings.NewReader(`{"model":"claude-opus-4-6","max_tokens":1,"stream":true,"messages":[{"role":"user","content":"`+what+`"}]}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(request)
		if err != nil {
			t.Errorf("%s at %s: %v", what, door, err)
			return &http.Response{Body: http.NoBody}
		}
		return response
	}
	doors := []string{"http://" + private, "https://" + public}
	old, long, stuck := getSupervisorStatus(t, s.control).Worker.PID, []*http.Response{}, make(chan *http.Response, len(doors))
	for _, door := range doors {
		long = append(long, turn(door, "a long one"))
		go func() { stuck <- turn(door, "a stuck one") }()
		<-reached
	}
	reload := exec.Command(s.cmd.Path, append([]string{"supervise", "--reload"}, s.cmd.Args[2:]...)...)
	reload.Env = s.cmd.Env
	if said, err := reload.CombinedOutput(); err != nil {
		t.Fatalf("a reload: %v\n%s", err, said)
	}
	if now := getSupervisorStatus(t, s.control).Worker; now.PID == old || now.Program != identityOfFile(s.cmd.Path) {
		t.Fatalf("the reload changed no worker, or a deploy script cannot tell which program serves: %+v", now)
	}
	for _, door := range doors {
		if quick := turn(door, "hi"); quick.StatusCode != http.StatusOK {
			t.Errorf("a new turn at %s during the handover gets %d", door, quick.StatusCode)
		}
	}
	for range doors {
		select {
		case cut := <-stuck:
			if cut.StatusCode != http.StatusBadGateway || cut.Header.Get("X-Subrouter-Reason") != "stuck_in_drain" {
				t.Errorf("a stuck request gets %d %v", cut.StatusCode, cut.Header)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("a stuck request still holds the old worker")
		}
	}
	if processIsGone(old) {
		t.Fatal("the old worker left before its streams ended")
	}
	end()
	for _, answer := range long {
		arrivesWhole(t, answer, "beside a handover")
	}
	eventually(t, "the old worker is gone after its last answer", func() bool { return processIsGone(old) })
	if !strings.Contains(s.output.String(), `phase="waiting for the provider's answer"`) {
		t.Errorf("the log does not say what the stuck requests waited for:\n%s", s.output)
	}
}

// systemd holds a box's private address and passes it to the supervisor. No flag names that address, only config.json, and a supervisor
// that looked for its worker where --addr says would find nobody there and replace a good one again and again.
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
	dir, output := claudeSocketTestDir(t), &lockedBuffer{}
	putFile(t, config.PathIn(dir), fmt.Sprintf(`{"listen":%q}`, listener.Addr()))
	// Through a shell, because LISTEN_PID is the pid of the process itself.
	command := exec.Command("/bin/sh", "-c", `LISTEN_PID=$$ LISTEN_FDS=1 exec "$0" "$@"`, os.Args[0],
		"supervise", "--control-socket", filepath.Join(dir, "control.sock"), "--worker-bin", os.Args[0], "--worker-probe-interval", "50ms", "--worker-probe-misses", "1")
	command.ExtraFiles = []*os.File{file}
	command.Env = append(os.Environ(), "SUBROUTER_TEST_SUPERVISE=1", "SUBROUTER_STATE_DIR="+dir)
	command.Stdout, command.Stderr = output, output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Signal(syscall.SIGTERM)
		_ = command.Wait()
	})
	first := 0
	eventually(t, "a worker answers at systemd's socket", func() (so bool) {
		first, err = answeringWorkerPID(listener.Addr().String())
		return err == nil && first > 0
	})
	time.Sleep(500 * time.Millisecond)
	if pid, err := answeringWorkerPID(listener.Addr().String()); err != nil || pid != first {
		t.Errorf("a worker that answers was replaced: %d, %v; want %d\n%s", pid, err, first, output)
	}
}

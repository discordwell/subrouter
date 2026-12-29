package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	settings "github.com/discordwell/subrouter/internal/config"
)

type testSupervisor struct {
	*supervisor
	signals chan os.Signal
	exited  chan struct{}
	err     error
}

func startTestSupervisor(t *testing.T, config supervisorConfig) *testSupervisor {
	t.Helper()
	return startTestSupervisorWith(t, config, nil)
}

// startTestSupervisorWith lets a test change the supervisor before it runs,
// for what the config does not carry, such as its clock.
func startTestSupervisorWith(t *testing.T, config supervisorConfig, prepare func(*supervisor)) *testSupervisor {
	t.Helper()
	t.Setenv("SUBROUTER_TEST_FAKE_WORKER", "1")
	s, err := newSupervisor(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prepare != nil {
		prepare(s)
	}
	ts := &testSupervisor{supervisor: s, signals: make(chan os.Signal, 1), exited: make(chan struct{})}
	// A supervisor that cannot start, because its port is taken for one, says
	// why at once. Without this the wait below only reports that it timed out.
	ended := make(chan error, 1)
	go func() {
		ts.err = s.run(ts.signals)
		ended <- ts.err
		close(ts.exited)
	}()
	t.Cleanup(func() {
		select {
		case s.fatal <- errors.New("test over"):
		default:
		}
		select {
		case <-ts.exited:
		case <-time.After(30 * time.Second):
			t.Error("supervisor did not exit at cleanup")
		}
		s.terminateAllWorkers()
	})
	waitForSupervisorStatus(t, unixHTTPClient(config.ControlSocket), ended)
	return ts
}

// waitForWorkers waits until so many are there. One that was replaced lets go of the sockets a moment after the next one serves.
func waitForWorkers(t *testing.T, config supervisorConfig, count int) {
	t.Helper()
	control := unixHTTPClient(config.ControlSocket)
	for deadline := time.Now().Add(30 * time.Second); getSupervisorStatus(t, control).Workers != count; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("there are not %d workers", count)
		}
	}
}

func (ts *testSupervisor) waitExit(t *testing.T, limit time.Duration, why string) error {
	t.Helper()
	select {
	case <-ts.exited:
		return ts.err
	case <-time.After(limit):
		t.Fatalf("supervisor still running %s after %s", why, limit)
		return nil
	}
}

// testSupervisorConfig is a supervisor's, on a machine whose config.json names the address.
func testSupervisorConfig(t *testing.T, dir string) supervisorConfig {
	t.Helper()
	address, state := reserveSupervisorAddress(t), filepath.Join(dir, "state")
	t.Setenv("SUBROUTER_STATE_DIR", state)
	putFile(t, settings.PathIn(state), fmt.Sprintf(`{"listen":%q}`, address))
	return supervisorConfig{
		Addr:            address,
		ControlSocket:   filepath.Join(dir, "control.sock"),
		WorkerBin:       os.Args[0],
		ReadyTimeout:    10 * time.Second,
		DrainTimeout:    time.Minute,
		WorkerStopGrace: time.Second,
	}
}

func streamingUnixClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
}

func workerPID(t *testing.T, response *http.Response) int {
	t.Helper()
	pid, err := strconv.Atoi(response.Header.Get("X-Fake-Worker-Pid"))
	if err != nil {
		t.Fatalf("response carries no worker pid: %v", err)
	}
	return pid
}

func upgradeSupervisor(t *testing.T, control *http.Client) string {
	t.Helper()
	patient := *control // the supervisor waits for a silent worker before it goes without its word
	patient.Timeout = time.Minute
	response, err := patient.Post("http://supervisor/_subrouter/upgrade", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("upgrade status = %d: %s", response.StatusCode, body)
	}
	var upgraded struct {
		Worker activeWorkerProcessStatus `json:"active_worker"`
	}
	if err := json.NewDecoder(response.Body).Decode(&upgraded); err != nil {
		t.Fatal(err)
	}
	return upgraded.Worker.ID
}

// openStream begins an answer that a fake worker goes on with until end is called, and then it has to arrive whole.
func openStream(t *testing.T, client *http.Client, base string) (pid int, end func(when string)) {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "gate")
	response, err := client.Get(base + "/stream?gate=" + url.QueryEscape(gate))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	body := bufio.NewReader(response.Body)
	if line, err := body.ReadString('\n'); err != nil || line != "first\n" {
		t.Fatalf("the answer begins with %q, %v", line, err)
	}
	return workerPID(t, response), func(when string) {
		t.Helper()
		putFile(t, gate, "")
		if rest, err := io.ReadAll(body); err != nil || string(rest) != "second\n" {
			t.Fatalf("an answer under way %s ended with %q, %v", when, rest, err)
		}
	}
}

// eventually waits until something is so. The limit is far longer than it needs, since a loaded machine is slow.
func eventually(t *testing.T, what string, so func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !so(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("it never came to this: %s", what)
		}
	}
}

type lockedLog struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lockedLog) Write(line []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(line)
}

func (l *lockedLog) has(part string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Contains(l.text.Bytes(), []byte(part))
}

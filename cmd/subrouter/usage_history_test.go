package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// serve attaches the history to its accounts. serve runs in a child of the
// test binary, as §90's test runs it, on a loopback port and reaching nothing
// else; its burn route answers with the pool figure.
func TestServeAttachesTheUsageHistory(t *testing.T) {
	settingsHome(t)
	child := startServeChild(t, nil, "--fetch-usage=false", "--sr-switch-interval=0")
	resp, err := http.Get(child.base + proxy.UsageBurnPath)
	if err != nil {
		t.Fatalf("GET %s: %v\nserve's output:\n%s", proxy.UsageBurnPath, err, child.output.String())
	}
	defer resp.Body.Close()
	var report proxy.UsageBurnReport
	if err := json.NewDecoder(resp.Body).Decode(&report); err != nil || resp.StatusCode != http.StatusOK || len(report.Meters) != 3 {
		t.Fatalf("%s = %d %+v (err %v), want the three meters\nserve's output:\n%s", proxy.UsageBurnPath, resp.StatusCode, report, err, child.output.String())
	}
}

// serveChild is serve running in a child of the test binary.
type serveChild struct {
	base   string
	output *lockedBuffer
	cmd    *exec.Cmd
	exited chan struct{}
}

// startServeChild runs serve with args on a free loopback port in a child of
// the test binary, as runServeChild does, with env over this process's
// environment, and returns once it answers. Every address but loopback goes
// to a closed port.
func startServeChild(t *testing.T, env []string, args ...string) *serveChild {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	addr := reserveSupervisorAddress(t)
	stateDir := ""
	for _, entry := range append(os.Environ(), env...) {
		if folder, is := strings.CutPrefix(entry, "SUBROUTER_STATE_DIR="); is {
			stateDir = folder
		}
	}
	if err := config.Change(stateDir, "", func(settings *config.Settings) error { settings.Listen = addr; return nil }); err != nil {
		t.Fatal(err)
	}
	argv, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	child := &serveChild{base: "http://" + addr, output: &lockedBuffer{}, exited: make(chan struct{})}
	child.cmd = exec.Command(binary, "-test.run=^$")
	child.cmd.Env = append(append(os.Environ(), env...),
		"SUBROUTER_TEST_SERVE_CHILD="+string(argv),
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=",
	)
	child.cmd.Stdout, child.cmd.Stderr = child.output, child.output
	if err := child.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = child.cmd.Wait()
		close(child.exited)
	}()
	t.Cleanup(func() {
		_ = child.cmd.Process.Kill()
		<-child.exited
	})
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(90 * time.Second)
	for {
		select {
		case <-child.exited:
			t.Fatalf("serve exited before it answered; its output:\n%s", child.output.String())
		default:
		}
		if resp, err := client.Get(child.base + "/_subrouter/health"); err == nil {
			resp.Body.Close()
			return child
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve did not answer on %s within 90s; its output:\n%s", addr, child.output.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// stop sends sig and waits up to within for serve to exit.
func (c *serveChild) stop(t *testing.T, sig os.Signal, within time.Duration) {
	t.Helper()
	if err := c.cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.exited:
	case <-time.After(within):
		t.Fatalf("serve did not exit within %v of %v; its output:\n%s", within, sig, c.output.String())
	}
}

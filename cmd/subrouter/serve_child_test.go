package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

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

// serveChildChatGPTEnv names, for a serve child, the address of a fake
// chatgpt.com in its parent (fakeChatGPTTransport).
const serveChildChatGPTEnv = "SUBROUTER_TEST_SERVE_CHILD_CHATGPT"

// fakeChatGPTTransport is the serve child's http.DefaultTransport when its
// parent runs a fake chatgpt.com at addr: serve's outbound transport is a
// clone of it, so serve's requests to chatgpt.com reach the fake, in plain
// HTTP. Every other address still goes to the closed proxy port.
func fakeChatGPTTransport(addr string) *http.Transport {
	return &http.Transport{
		Proxy: func(r *http.Request) (*url.URL, error) {
			if r.URL.Host == "chatgpt.com" {
				return nil, nil
			}
			return http.ProxyFromEnvironment(r)
		},
		DialTLSContext: func(ctx context.Context, _, target string) (net.Conn, error) {
			if target != "chatgpt.com:443" {
				return nil, fmt.Errorf("the serve child reaches only its fake chatgpt.com, not %s", target)
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", addr)
		},
	}
}

// serveChildSandbox is sandboxHostConfig and clearControlSecretEnv for a
// serve child alone: the same settings under home, in the child's
// environment instead of this process's, so the test may run in parallel.
func serveChildSandbox(home string) []string {
	env := []string{
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=",
		"CODEX_HOME=" + filepath.Join(home, ".codex"),
		"SUBROUTER_STATE_DIR=" + filepath.Join(home, "state"),
		"SUBROUTER_CLOUD_CONFIG=" + filepath.Join(home, "cloud.json"),
	}
	for _, name := range controlSecretEnvNames {
		env = append(env, name+"=")
	}
	return env
}

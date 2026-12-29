//go:build linux

package main

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// newcomer is somebody's Linux machine: a home folder, the program beside it, and a systemd of their own that nobody else uses.
type newcomer struct {
	home, program, listen string
	env                   []string
}

// newNewcomer skips the test where this user may start no systemd.
func newNewcomer(t *testing.T) newcomer {
	t.Helper()
	folder, err := os.MkdirTemp("", "sd") // the path of a socket has to be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(folder) })
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	free.Close()
	n := newcomer{home: filepath.Join(folder, "home"), listen: free.Addr().String()}
	run := filepath.Join(folder, "run")
	for _, dir := range []string{n.home, run} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	putFile(t, config.PathIn(filepath.Join(n.home, ".subrouter")), `{"listen":"`+n.listen+`"}`)
	// The one thing that differs from a person's machine: this home is in /tmp, of which the service would have a folder of its own.
	putFile(t, userSystemdUnitPath(n.home)+".d/test.conf", "[Service]\nPrivateTmp=false\nReadWritePaths=/tmp\n")
	n.program = buildOf(t, filepath.Join(folder, "subrouter"), "v9.9.1", "", "")
	// loginctl would change the account of whoever runs this.
	putFile(t, filepath.Join(folder, "bin", "loginctl"), "#!/bin/sh\necho \"$*\" >> '"+filepath.Join(folder, "asked-loginctl")+"'\n")
	if err := os.Chmod(filepath.Join(folder, "bin", "loginctl"), 0o755); err != nil {
		t.Fatal(err)
	}
	n.env = []string{"HOME=" + n.home, "XDG_RUNTIME_DIR=" + run, "PATH=" + filepath.Join(folder, "bin") + ":" + os.Getenv("PATH"),
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1"} // no provider is asked
	unit := "subrouter-test-" + filepath.Base(folder)
	begin := append([]string{"--user", "--quiet", "--collect", "--unit", unit, "-p", "Delegate=yes", "-p", "Type=notify", "-p", "NotifyAccess=all",
		"/usr/bin/env", "-i"}, append(n.env, "/bin/sh", "-c", `exec env NOTIFY_SOCKET="$0" /lib/systemd/systemd --user --unit=basic.target`, "${NOTIFY_SOCKET}")...)
	if said, err := exec.Command("systemd-run", begin...).CombinedOutput(); err != nil {
		t.Skipf("this user may start no systemd: %v %s", err, said)
	}
	t.Cleanup(func() { _ = exec.Command("systemctl", "--user", "stop", unit).Run() })
	return n
}

func (n newcomer) run(program string, words ...string) (string, error) {
	command := exec.Command(program, words...)
	command.Env, command.Dir = n.env, n.home
	said, err := command.CombinedOutput()
	return string(said), err
}

// 2026-12-29, found in the review: a new Linux machine had a service that systemd could not start, since its file named one that
// setup no longer wrote, and running setup again changed nothing.
func TestSystemdStartsWhatSetupInstalls(t *testing.T) {
	for name, before := range map[string]string{
		"a new machine":                    "",
		"a service file that cannot start": "[Service]\nExecStart=/bin/true\nBindReadOnlyPaths=/nowhere/cloud.json\nRestart=on-failure\n[Install]\nWantedBy=default.target\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newNewcomer(t)
			if before != "" {
				putFile(t, userSystemdUnitPath(n.home), before)
			}
			began := time.Now()
			said, err := n.run(n.program, "setup", "--yes", "--no-config")
			if err != nil || !serverHealthy(t.Context(), http.DefaultClient, "http://"+n.listen) {
				state, _ := n.run("systemctl", "--user", "show", defaultSystemdServiceName, "-p", "ActiveState,Result,ExecMainStatus,NRestarts")
				t.Errorf("after %s: %v\n%s\n%s", time.Since(began).Round(time.Second), err, said, state)
			}
			if asked, _ := os.ReadFile(filepath.Join(filepath.Dir(n.home), "asked-loginctl")); string(asked) != "enable-linger\n" {
				t.Errorf("the daemon ends with the last login of its person: loginctl was asked %q", asked)
			}
		})
	}
}

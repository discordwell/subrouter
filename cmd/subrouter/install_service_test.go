//go:build !windows

package main

import (
	"encoding/xml"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// What an install writes is what a new machine runs. Each of the three services starts a daemon that answers within the time that sr
// setup gives it, although no Codex login works there and it is never ready, and that takes a new build without a word to the service
// manager. That of a server is reloaded too.
func TestTheServiceThatAnInstallWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: three real installs and their updates")
	}
	line := func(unit, key string) string {
		return regexp.MustCompile("(?m)^" + key + "=(.*)$").FindStringSubmatch(unit)[1]
	}
	for name, render := range map[string]func(t *testing.T, folder, program string) (start, reload string){
		"launchd": func(t *testing.T, folder, program string) (string, string) {
			written, err := launchAgentPlist(daemonConfig{Label: "test.subrouter", InstallPath: program, SRSwitchInterval: "10m"}, folder)
			var plist struct {
				Words []string `xml:"dict>array>string"`
			}
			if err != nil || xml.Unmarshal([]byte(written), &plist) != nil {
				t.Fatal(err, written)
			}
			return "'" + strings.Join(plist.Words, "' '") + "'", ""
		},
		"systemd, a person's": func(t *testing.T, folder, program string) (string, string) {
			unit, err := renderUserSystemdUnit(folder, program)
			if err != nil {
				t.Fatal(err)
			}
			return line(unit, "ExecStart"), ""
		},
		"systemd, a server's": func(t *testing.T, folder, program string) (string, string) {
			unit, err := systemdUnit(systemdConfig{ServiceName: "x", User: "x", Group: "x", Home: folder, InstallPath: program})
			if err != nil {
				t.Fatal(err)
			}
			start, reload := line(unit, "ExecStart"), line(unit, "ExecReload")
			_, its, _ := strings.Cut(start, " -- ")
			if _, again, _ := strings.Cut(reload, " -- "); again != its { // each worker after a reload has these
				t.Errorf("the service starts serve with %q and reloads it with %q", its, again)
			}
			return start, reload
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, folder := startFilesHome(t), claudeSocketTestDir(t)
			program := buildOf(t, filepath.Join(folder, "subrouter"), "v9.9.1", "", "")
			start, reload := render(t, folder, program)
			run := func(line string) *exec.Cmd {
				command := exec.Command("/bin/sh", "-c", "exec "+line)
				command.Env = append(append(os.Environ(), serveChildSandbox(home)...), "TMPDIR="+folder, "SUBROUTER_TEST_RETIRED_IDLE=1s", "SUBROUTER_LOCAL_BASE_URL=",
					"SUBROUTER_SESSIONS="+filepath.Join(home, "state", "sessions.json"), "SUBROUTER_SR_SWITCH_INTERVAL=10m", "SUBROUTER_TRANSCRIPT_ARGS=", "SUBROUTER_EXTRA_ARGS=",
					"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=")
				if os.Geteuid() == 0 {
					runCommand(t, "chown", "-R", "65534:65534", home, folder)
					command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
				}
				return command
			}
			output, daemon := &lockedBuffer{}, run(start)
			daemon.Stdout, daemon.Stderr = output, output
			began := time.Now()
			if err := daemon.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = daemon.Process.Signal(syscall.SIGTERM)
				_ = daemon.Wait()
			})
			settings, _, _, _ := config.Load(filepath.Join(home, "state"))
			local := "http://" + settings.Listen
			for !serverHealthy(t.Context(), http.DefaultClient, local) {
				if time.Since(began) > setupWaitTimeout {
					t.Fatalf("no answer at %s within %s:\n%s", local, setupWaitTimeout, output)
				}
				time.Sleep(20 * time.Millisecond)
			}
			change := run("'" + buildOf(t, filepath.Join(folder, "next"), "v9.9.2", "", "") + "' update '" + filepath.Join(folder, "next") + "'")
			if said, err := change.CombinedOutput(); err != nil || !strings.HasPrefix(string(said), "v9.9.2 serves now") {
				t.Fatalf("sr update: %v %s\n%s", err, said, output)
			}
			if reload != "" {
				if said, err := run(reload).CombinedOutput(); err != nil {
					t.Fatalf("a reload: %v %s", err, said)
				}
			}
		})
	}
}

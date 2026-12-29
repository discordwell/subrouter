//go:build !windows

package main

import (
	"cmp"
	"net"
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
	useTempSystemdEtc(t)
	line := func(unit, key string) string {
		return regexp.MustCompile("(?m)^" + key + "=(.*)$").FindStringSubmatch(unit)[1]
	}
	for name, render := range map[string]func(t *testing.T, folder, program string) (start, reload string){
		"launchd": func(t *testing.T, folder, program string) (string, string) {
			mac := &launchd{label: "test.subrouter", home: folder}
			putFile(t, mac.plist(), bodyOf(t, mac))
			words, _, err := readPlist(mac.plist())
			if err != nil {
				t.Fatal(err)
			}
			return strings.ReplaceAll("'"+strings.Join(words, "' '")+"'", mac.program(), program), ""
		},
		"systemd, a person's": func(t *testing.T, folder, program string) (string, string) {
			person := &systemd{home: folder, state: folder}
			return strings.ReplaceAll(line(bodyOf(t, person), "ExecStart"), person.program(), program), ""
		},
		"systemd, a server's": func(t *testing.T, folder, program string) (string, string) {
			server, _, err := parseInstallSystemd([]string{"--home", folder, "--user", "x"})
			if err != nil {
				t.Fatal(err)
			}
			unit := strings.ReplaceAll(bodyOf(t, server), server.program(), program)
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

// 2026-12-29, found in the review: the services that the last release and upstream's program wrote kept a newer build from its start.
// Each of them is started here as its file says it. The daemon answers, and goes on with the token that the clients have, here and at
// the address that a server's service opened for everybody.
func TestAServiceFromBeforeStarts(t *testing.T) {
	outside := ""
	addresses, _ := net.InterfaceAddrs()
	for _, address := range addresses {
		if ip, ok := address.(*net.IPNet); ok && ip.IP.To4() != nil && !ip.IP.IsLoopback() {
			outside = ip.IP.String()
		}
	}
	for name, c := range map[string]struct {
		opens string // the host that a socket of the service's opens
		words string
		env   string
	}{
		"a person's": {words: "--addr 127.0.0.1:PORT --cloud-config HOME/cloud.json --sr-switch-interval 0 --antigravity-upstream http://127.0.0.1:1 --antigravity-local-credential"},
		"a server's": {opens: "0.0.0.0", words: "--addr 0.0.0.0:PORT --sessions HOME/state/sessions.json --sr-switch-interval 10m --reset-credit-autospend=off", env: "SUBROUTER_ADMIN_TOKEN=shared"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			folder := t.TempDir()
			opened, err := net.Listen("tcp4", cmp.Or(c.opens, "127.0.0.1")+":0")
			if err != nil {
				t.Fatal(err)
			}
			_, port, _ := net.SplitHostPort(opened.Addr().String())
			putFile(t, filepath.Join(folder, "cloud.json"), `{"version":1,"baseUrl":"https://cmux.com","localProxyToken":"own-token","credentialSource":"local"}`)
			program := buildOf(t, filepath.Join(folder, "subrouter"), "v9.9.1", "", "")
			line := "exec " + program + " serve " + strings.NewReplacer("PORT", port, "HOME", folder).Replace(c.words)
			if c.opens != "" {
				line = "LISTEN_FDS=1 LISTEN_PID=$$ " + line
			}
			output, daemon := &lockedBuffer{}, exec.Command("/bin/sh", "-c", line)
			daemon.Env = append(append([]string{"PATH=/usr/bin:/bin", "HTTPS_PROXY=http://127.0.0.1:1"}, serveChildSandbox(folder)...), c.env)
			daemon.Stdout, daemon.Stderr = output, output
			if c.opens != "" {
				socket, err := opened.(*net.TCPListener).File()
				if err != nil {
					t.Fatal(err)
				}
				daemon.ExtraFiles = []*os.File{socket}
			}
			opened.Close()
			if err := daemon.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = daemon.Process.Signal(syscall.SIGTERM)
				_ = daemon.Wait()
			})
			for began := time.Now(); !serverHealthy(t.Context(), http.DefaultClient, "http://127.0.0.1:"+port); time.Sleep(20 * time.Millisecond) {
				if time.Since(began) > setupWaitTimeout {
					t.Fatalf("it does not answer:\n%s", output)
				}
			}
			turn := func(host, token string) int {
				request, _ := http.NewRequest(http.MethodPost, "http://"+host+":"+port+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5-6","messages":[]}`))
				request.Header.Set("Authorization", "Bearer "+token)
				// The default transport reaches no address but the loopback one in a test (testenv.StayHere), and outside is this machine's own.
				answer, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
				if err != nil {
					t.Fatal(err)
				}
				answer.Body.Close()
				return answer.StatusCode
			}
			if with, without := turn("127.0.0.1", "own-token"), turn("127.0.0.1", "another"); with == http.StatusUnauthorized || without != http.StatusUnauthorized {
				t.Errorf("a turn with the clients' token is answered %d, and one without it %d\n%s", with, without, output)
			}
			if c.opens != "" && outside != "" {
				if with, without := turn(outside, "own-token"), turn(outside, "another"); with == http.StatusUnauthorized || without != http.StatusUnauthorized {
					t.Errorf("another machine is answered %d with the clients' token, and %d without it\n%s", with, without, output)
				}
			}
			if said := output.String(); strings.Contains(said, "own-token") || strings.Contains(said, "shared\"") || !strings.Contains(said, "begun with the settings from before") {
				t.Errorf("it says a token, or not what became of the settings:\n%s", said)
			}
		})
	}
}

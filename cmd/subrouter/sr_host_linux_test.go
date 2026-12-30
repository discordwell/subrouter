package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/config"
)

// sr host attach between two machines, each with a systemd of its own, where the host reaches nothing by itself: the daemon here opens an
// address with TLS for a tunnel, the relay there outlives the line, and an agent there has its answer. Then all of it goes away again.
func TestAHostUsesThePoolThroughATunnel(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: two real systemds, a daemon and a relay")
	}
	t.Parallel()
	here, there := newNewcomer(t), newNewcomer(t)
	bin := filepath.Join(filepath.Dir(here.home), "bin")
	buildOf(t, filepath.Join(bin, "ssh"), "v9.9.1", "ssh", "")
	putFile(t, filepath.Join(bin, "dev.env"), strings.Join(there.env, "\n"))
	lingers := filepath.Join(filepath.Dir(there.home), "bin", "loginctl")
	putFile(t, lingers, "#!/bin/sh\ncase $1 in enable-linger) [ -e '"+lingers+".may' ] && : > '"+lingers+".on';; show-user) [ -e '"+lingers+".on' ] && echo yes || echo no;; esac\n")
	sudo := filepath.Join(filepath.Dir(lingers), "sudo") // and never the real one of whoever runs this
	putFile(t, sudo, "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(sudo, 0o755); err != nil {
		t.Fatal(err)
	}
	here.setUp(t)
	sr := filepath.Join(here.home, ".local", "bin", "sr")
	_, port, _ := net.SplitHostPort(there.listen)
	host := func(good bool, pattern string, words ...string) string {
		t.Helper()
		said, err := here.run(sr, append([]string{"host"}, words...)...)
		if (err == nil) != good || !regexp.MustCompile("(?s)"+pattern).MatchString(said) {
			t.Fatalf("sr host %s: %v\n%s\nwant %q", strings.Join(words, " "), err, said, pattern)
		}
		return said
	}
	turn := func() string {
		answer, err := claudeTurnAt("127.0.0.1:"+port, "hi")
		if err != nil {
			return "no answer"
		}
		defer answer.Body.Close()
		return answer.Status
	}
	runs := func() string {
		said, _ := there.run("systemctl", "--user", "show", "subrouter-host", "-p", "ActiveState,MainPID")
		return said
	}
	number, _ := strconv.Atoi(port) // the next port is somebody else's there, where a tunnel could not begin (2026-12-30)
	if taken, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", number+1)); err == nil {
		defer taken.Close()
	}
	// Its user may have no service while nobody is logged in, as where no polkit runs. Once that is allowed, the same command has one.
	host(true, "dev now uses this machine through a tunnel.*good until .*To have it run at once, there: sudo loginctl enable-linger", "attach", "dev", "--port", port)
	if got := turn(); got != "200 OK" || strings.Contains(runs(), "ActiveState=active") {
		t.Errorf("an agent on the host has %s, and the service\n%s", got, runs())
	}
	putFile(t, lingers+".may", "")
	host(true, "The services of its user go on there after a logout now", "attach", "dev")
	if got := turn(); got != "200 OK" {
		t.Errorf("an agent on the host has %s", got)
	}
	was := runs()
	if said := host(true, "dev now uses this machine", "attach", "dev"); runs() != was || !strings.Contains(was, "ActiveState=active") || strings.Contains(said, "Putting") {
		t.Errorf("the same command once more: the relay was\n%sand is\n%s%s", was, runs(), said)
	}
	host(true, "tunnel:  running .*pool:    ok\n  token:   host-dev", "status", "dev")
	secret, err := os.ReadFile(filepath.Join(there.home, ".local", "share", "subrouter-host", "token"))
	if err != nil {
		t.Fatal(err)
	}
	if said, err := here.run("systemctl", "--user", "stop", "subrouter-host.dev"); err != nil {
		t.Fatal(said)
	}
	host(true, "this machine ✗ tunnel stopped", "watch", "--once")
	host(true, "^Detached dev\nThe services of its user still go on there after a logout.*\n$", "detach", "dev")
	if got := turn(); got != "no answer" {
		t.Errorf("after detach an agent on the host has %s", got)
	}
	settings, _, err := config.Read(filepath.Join(here.home, ".subrouter"))
	units, _ := filepath.Glob(filepath.Join(filepath.Dir(userSystemdUnitPath(here.home)), "*host*"))
	theirs, _ := filepath.Glob(filepath.Join(filepath.Dir(userSystemdUnitPath(there.home)), "*host*"))
	links, _ := filepath.Glob(filepath.Join(there.home, ".local", "*", "*"))
	if tokens, _ := here.run(sr, "token", "list"); err != nil || settings.PublicListen != "" || len(units)+len(theirs)+len(links) > 0 || strings.Contains(tokens, "active") {
		t.Errorf("after detach there are still %q, %q and %q, the address %q (%v), and\n%s", units, theirs, links, settings.PublicListen, err, tokens)
	}
	asked, _ := os.ReadFile(filepath.Join(bin, "asked"))
	logs, _ := here.run("journalctl", "--user", "--since", "-5min", "--no-pager", "-o", "cat")
	if said := string(asked) + logs; len(asked) == 0 || len(secret) < 60 || strings.Contains(said, strings.TrimSpace(string(secret))) {
		t.Error("the token of the host stands in a log or a command line")
	}
}

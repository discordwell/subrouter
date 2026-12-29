//go:build !edge && unix

package edge

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The run gets this many loopback ports, and on macOS and Linux nothing else of the network.
const ports = 60

// fenced is the inner binary, about to run where it can reach none of this machine's logins, settings or daemons:
// a home of its own, a few settings, and the fence of the system that it runs on.
func fenced(work, here string) (*exec.Cmd, error) {
	first, err := freePorts()
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{"home", "tmp"} {
		if err := os.Mkdir(filepath.Join(work, dir), 0o700); err != nil {
			return nil, err
		}
	}
	var args []string
	write := false
	for _, arg := range os.Args[1:] {
		if !strings.HasPrefix(arg, "-test.testlogfile") { // with it go test would answer the next run from its cache
			args = append(args, arg)
		}
		write = write || strings.TrimLeft(arg, "-") == "update"
	}
	c, err := fence(work, here, first, write, args)
	if err != nil {
		return nil, err
	}
	// Without the key exchange against quantum computers a world takes a tenth less, and goes the same way.
	c.Env = []string{"HOME=" + filepath.Join(work, "home"), "TMPDIR=" + filepath.Join(work, "tmp"), "PATH=/usr/bin:/bin", "TZ=UTC", "LANG=C", "GOMAXPROCS=" + os.Getenv("GOMAXPROCS"),
		"GODEBUG=x509usefallbackroots=1,tlsmlkem=0", "EDGE_WORK=" + work, fmt.Sprintf("EDGE_PORTS=%d", first)}
	if os.Getenv("EDGE_PROFILE") != "" {
		c.Env = append(c.Env, "EDGE_PROFILE=1")
	}
	if real, err := os.UserHomeDir(); err == nil {
		if _, err := os.ReadDir(real); err == nil { // so a refusal inside is the fence's
			c.Env = append(c.Env, "EDGE_REAL_HOME="+real)
		}
	}
	return c, nil
}

// freePorts is the first of a row of ports that nobody has, below those that the system hands out by itself.
func freePorts() (int, error) {
	for first := 20000 + os.Getpid()%120*ports; first < 32000; first += ports {
		free := true
		for port := first; free && port < first+ports; port++ {
			l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if free = err == nil; free {
				l.Close()
			}
		}
		if free {
			return first, nil
		}
	}
	return 0, fmt.Errorf("no %d free ports in a row", ports)
}

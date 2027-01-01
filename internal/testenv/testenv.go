// Package testenv is test-process setup shared by more than one package's
// TestMain. Only _test.go files import it, so it never reaches a binary.
package testenv

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// HomeOverrides names the variables that relocate a store the code otherwise
// derives from HOME: the state dir (every pooled Codex and Claude record), the
// cloud config, the Codex CLI home (auth.json, config.toml) and the Claude Code
// config dir (settings.json, .claude.json). Most tests isolate themselves with
// t.Setenv("HOME", t.TempDir()) alone. An exported value of any of these beats
// that fallback, so on a host that exports one, those tests read and write the
// live store instead of their temp dir. With a read-only decoy exported, 159
// tests across cmd/subrouter, internal/accounts and internal/proxy failed on
// their first write into it (PATCHES.md §45). A Superset shell exports
// CODEX_HOME, so a bare go test there writes test credentials into that Codex
// home's auth.json. Every subrouter-wrapped Claude Code session exports
// CLAUDE_CONFIG_DIR, so a bare go test there rewrote that profile's
// settings.json with a token no daemon accepts.
var HomeOverrides = []string{"SUBROUTER_STATE_DIR", "SUBROUTER_CLOUD_CONFIG", "CODEX_HOME", "CLAUDE_CONFIG_DIR"}

// IsolateHome unsets HomeOverrides and points HOME at a new empty directory for
// the rest of the process, and returns the func that removes that directory. A
// package whose tests reach one of those stores calls it from TestMain, around
// m.Run, so a test's HOME decides where those stores live, and a test that sets
// no HOME finds an empty one. The developer's HOME reached such tests before:
// internal/proxy builds an AccountRef on agentclaude.DefaultStore(), so a test
// that set no HOME listed the live Claude profiles, and its failure message
// printed their refresh tokens (PATCHES.md §61). A test that wants HOME or an
// override still sets it with t.Setenv. It closes the network too (StayHere).
func IsolateHome() (remove func()) {
	StayHere()
	for _, key := range HomeOverrides {
		_ = os.Unsetenv(key)
	}
	home, err := os.MkdirTemp("", "subrouter-test-home-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("HOME", home); err != nil {
		panic(err)
	}
	// Google's own program finds the developer's login in the Keychain, whatever HOME says, and would ask Google.
	bin := filepath.Join(home, "no-agy")
	if err := errors.Join(os.Mkdir(bin, 0o700), os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\necho 'Error: not signed in' >&2\nexit 1\n"), 0o700),
		os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))); err != nil {
		panic(err)
	}
	return func() { _ = os.RemoveAll(home) }
}

// StayHere has this process find nobody outside the machine. No name but those of the
// machine itself leads anywhere, whoever dials it: the daemon has dialers of its own,
// and its front looked for Anthropic and OpenAI in thirty tests of internal/proxy
// (2026-12-29). A TestMain that is also a daemon which its tests start calls this first.
// An address by number is still dialed by such a dialer, so a test names none outside.
//
// The default transport, and each copy of it, reaches no address by number either, nor
// the one where the machine's own daemon listens. `sr claude list` in a test asked
// Anthropic with a made-up login, and on a rented machine, which has a relay at that
// address, a test read the relay's answer for its own daemon's (2026-12-28).
//
// It ends with the test that started it, also with one that was killed: on 2026-12-30 two daemons of such a test had run for a day.
var StayHere = sync.OnceFunc(func() {
	endWithTheTest()
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		asks, knowsNobody := net.Pipe()
		go func() {
			defer knowsNobody.Close()
			size := make([]byte, 2)
			for {
				if _, err := io.ReadFull(knowsNobody, size); err != nil {
					return
				}
				message := make([]byte, binary.BigEndian.Uint16(size))
				if _, err := io.ReadFull(knowsNobody, message); err != nil || len(message) < 4 {
					return
				}
				message[2], message[3] = message[2]|0x80, 0x83 // the question again, as the answer that there is no such name
				if _, err := knowsNobody.Write(append(size, message...)); err != nil {
					return
				}
			}
		}()
		return asks, nil
	}}
	transport := http.DefaultTransport.(*http.Transport)
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(address)
		if ip := net.ParseIP(host); address == config.DefaultListen || host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
		}
		return dial(ctx, network, address)
	}
})

// testRunEnv is the process of the test, for each program that it starts.
const testRunEnv = "SUBROUTER_TEST_RUN"

func endWithTheTest() {
	pid, err := strconv.Atoi(os.Getenv(testRunEnv))
	if err != nil {
		_ = os.Setenv(testRunEnv, strconv.Itoa(os.Getpid()))
		return
	}
	test, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	go func() {
		for !errors.Is(test.Signal(syscall.Signal(0)), os.ErrProcessDone) {
			time.Sleep(time.Second)
		}
		os.Exit(1)
	}()
}

const (
	probeEnv     = "SUBROUTER_TESTENV_HOME_OVERRIDE_PROBE"
	probeHomeEnv = "SUBROUTER_TESTENV_DECOY_HOME"
)

// CheckHomeIsolated is the whole body of a test that proves its package's
// TestMain calls IsolateHome. CI exports no override and has no live store in
// HOME, so a check made in place could not fail there. Instead it re-runs the
// test binary for this one test with HOME and every override exported at a
// decoy, the way a developer shell does, and fails unless that run passes.
// Inside the re-run it is the probe: it fails if an override or the decoy HOME
// survived TestMain, and otherwise sets HOME to a temp dir and requires every
// path resolve returns to lie under it.
func CheckHomeIsolated(t *testing.T, resolve func() (map[string]string, error)) {
	t.Helper()
	if os.Getenv(probeEnv) == "1" {
		for _, key := range HomeOverrides {
			if value, ok := os.LookupEnv(key); ok {
				t.Fatalf("%s=%q reached a test; TestMain must call testenv.IsolateHome", key, value)
			}
		}
		if home := os.Getenv("HOME"); home == os.Getenv(probeHomeEnv) {
			t.Fatalf("HOME=%q, the developer's, reached a test; TestMain must call testenv.IsolateHome", home)
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		paths, err := resolve()
		if err != nil {
			t.Fatal(err)
		}
		for name, path := range paths {
			if !strings.HasPrefix(path, home+string(os.PathSeparator)) {
				t.Fatalf("%s = %q, want a path under the test's HOME %q", name, path, home)
			}
		}
		return
	}

	decoy := t.TempDir()
	probe := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1", "-test.v")
	probe.Env = append(os.Environ(),
		probeEnv+"=1",
		"HOME="+filepath.Join(decoy, "home"),
		probeHomeEnv+"="+filepath.Join(decoy, "home"),
		"SUBROUTER_STATE_DIR="+filepath.Join(decoy, "state"),
		"SUBROUTER_CLOUD_CONFIG="+filepath.Join(decoy, "config", "cloud.json"),
		"CODEX_HOME="+filepath.Join(decoy, "codex"),
		"CLAUDE_CONFIG_DIR="+filepath.Join(decoy, "claude"),
	)
	out, err := probe.CombinedOutput()
	if err != nil {
		t.Fatalf("a test run with HOME and the overrides exported saw them: %v\n%s", err, out)
	}
	// A -test.run that matched nothing also exits 0.
	if !strings.Contains(string(out), "--- PASS: "+t.Name()) {
		t.Fatalf("the probe run did not report %s passing:\n%s", t.Name(), out)
	}
	if entries, err := os.ReadDir(decoy); err != nil || len(entries) != 0 {
		t.Fatalf("the probe run wrote into the decoy: entries=%v err=%v", entries, err)
	}
}

// reservedAddresses are those that a test of this run has already. Two workers
// may serve one address (setReusePort in cmd/subrouter), so of two tests with
// the same one neither would be refused it, and each would hear the other's
// worker.
var reservedAddresses sync.Map

// ReserveAddress returns a loopback address that nothing listens on, for a
// listener that a test opens later, or closes and opens again. The port is
// below the ones that the kernel gives to a socket that asks for any port
// (32768 and up on Linux, 49152 and up on macOS), so neither another listener
// nor an outgoing connection can be given it in between. Another run of tests
// on this machine sees that it is taken by the UDP socket on the same number:
// five at once met on one in 15 of 90 runs (2026-12-29).
func ReserveAddress(t testing.TB) string {
	t.Helper()
	const lowest, ports = 10000, 10000 // cmd/subrouter and internal/edge begin at 20000
	for range 100 {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(lowest+rand.IntN(ports)))
		mark, err := net.ListenPacket("udp", address)
		if err != nil {
			continue
		}
		listener, err := net.Listen("tcp", address)
		if err == nil {
			err = listener.Close()
		}
		if _, taken := reservedAddresses.LoadOrStore(address, true); err != nil || taken {
			_ = mark.Close()
			continue
		}
		t.Cleanup(func() { _ = mark.Close() })
		return address
	}
	t.Fatalf("found no free loopback port from %d to %d", lowest, lowest+ports-1)
	return ""
}

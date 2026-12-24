package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
)

// The admin gate's twin, for the surface that costs money.
//
// Until 2026-12-23 an empty proxy token opened the pool to every host that
// could reach the port (proxy.TestWithoutAProxyTokenOnlyThisMachineIsServed).
// The gate is closed to them now, and a daemon that no other machine can use
// still does not start on an address of theirs.
//
// Port 0 and serveMustReturn: this gate sits after the cloud-config load, so
// nothing stops a regressed run from starting a daemon. On 0.0.0.0:31415 it
// did (a mutation run, 2026-09-24): a wildcard listener beside the live
// 127.0.0.1:31415 daemon, blocking the package for minutes.
func TestServeRefusesNonLoopbackBindWithoutProxyToken(t *testing.T) {
	for _, addr := range []string{"100.64.0.5:0", "0.0.0.0:0", ":0"} {
		t.Run(addr, func(t *testing.T) {
			clearControlSecretEnv(t)
			tempDir := t.TempDir()
			t.Setenv("SUBROUTER_STATE_DIR", tempDir)
			t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(tempDir, "cloud.json"))

			putFile(t, config.PathIn(tempDir), `{"listen":"`+addr+`"}`)

			err := serveMustReturn(t, []string{
				"--fetch-usage=false",
				"--sr-switch-interval=0",
			})
			if err == nil {
				t.Fatal("serve accepted a non-loopback bind with no proxy token")
			}
			if !strings.Contains(err.Error(), "refusing to bind") ||
				!strings.Contains(err.Error(), "subrouter token mint") ||
				!strings.Contains(err.Error(), "--allow-unauthenticated-proxy") {
				t.Fatalf("gate error %q does not name the fix", err)
			}
		})
	}
}

// A loopback bind is the default and must stay unaffected: every existing
// developer install runs tokenless on 127.0.0.1 and must keep booting.
func TestServeAllowsLoopbackBindWithoutProxyToken(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:31415", "localhost:31415", "[::1]:31415"} {
		t.Run(addr, func(t *testing.T) {
			clearControlSecretEnv(t)
			tempDir := t.TempDir()
			t.Setenv("SUBROUTER_STATE_DIR", tempDir)
			t.Setenv("SUBROUTER_CLOUD_CONFIG", tempDir) // directory: deliberate failure past both gates

			putFile(t, config.PathIn(tempDir), `{"listen":"`+addr+`"}`)

			err := serve([]string{
				"--fetch-usage=false",
				"--sr-switch-interval=0",
			})
			if err != nil && strings.Contains(err.Error(), "refusing to bind") {
				t.Fatalf("proxy gate fired on a loopback bind: %v", err)
			}
		})
	}
}

// Every sanctioned way past the proxy gate must work.
func TestServeProxyGateHonorsTokenAndExplicitOptIn(t *testing.T) {
	for name, setup := range map[string]func(*testing.T) []string{
		"a named token": func(t *testing.T) []string {
			store := accesstoken.Store{Path: accesstoken.PathIn(os.Getenv("SUBROUTER_STATE_DIR"))}
			if _, _, err := store.Mint("laptop", accesstoken.RolePeer, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			return nil
		},
		"allow-unauthenticated-proxy": func(t *testing.T) []string {
			return []string{"--allow-unauthenticated-proxy"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearControlSecretEnv(t)
			tempDir := t.TempDir()
			t.Setenv("SUBROUTER_STATE_DIR", tempDir)
			extra := setup(t)
			// A directory makes the cloud-config read fail deterministically at
			// a step AFTER both gates, proving the gates let this through.
			t.Setenv("SUBROUTER_CLOUD_CONFIG", tempDir)

			putFile(t, config.PathIn(tempDir), `{"listen":"100.64.0.5:31415","public_listen":"127.0.0.1:0"}`)

			args := append([]string{
				"--fetch-usage=false",
				"--sr-switch-interval=0",
			}, extra...)
			err := serve(args)
			if err == nil {
				t.Fatal("expected the deliberate cloud-config failure")
			}
			if strings.Contains(err.Error(), "refusing to bind") {
				t.Fatalf("gate fired despite %s: %v", name, err)
			}
		})
	}
}

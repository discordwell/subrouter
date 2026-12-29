package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
)

// On 2026-08-13 a box served every subscription to a whole tailnet for a day, since it had no token for turns and nothing said so. So a
// daemon does not start on an address of other machines until there is a token for them, or somebody says that it needs none, and it
// says what helps. One that has run out counts, or this machine's own agents had no daemon either after the next restart. This
// machine's own address needs none. That there is no administrator's token is no reason to refuse (owner
// decision 8, 2026-09-24). A setting that is none ends each start that gets past the gate, before it opens a door.
func TestAnAddressOfOtherMachinesNeedsAToken(t *testing.T) {
	const token, spent, optOut = "a token", "a token that was good once", "--allow-unauthenticated-proxy"
	for _, c := range []struct {
		listen, with string
		starts       bool
	}{
		{"100.64.0.5:0", "", false},
		{"192.168.1.10:0", "", false},
		{"0.0.0.0:0", "", false},
		{"[::]:0", "", false},
		{":0", "", false},
		{"my-machine.tail1234.ts.net:0", "", false},
		{"127.0.0.1:0", "", true},
		{"127.0.0.99:0", "", true},
		{"localhost:0", "", true},
		{"[::1]:0", "", true},
		{"100.64.0.5:0", token, true},
		{"0.0.0.0:0", token, true},
		{"100.64.0.5:0", spent, true},
		{"100.64.0.5:0", optOut, true},
	} {
		t.Run(c.listen+" "+c.with, func(t *testing.T) {
			clearControlSecretEnv(t)
			dir := t.TempDir()
			args := []string{"--fetch-usage=false", "--sr-switch-interval=0", "--sharing-policy=none-such"}
			t.Setenv("SUBROUTER_STATE_DIR", dir)
			t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(dir, "cloud.json"))
			putFile(t, config.PathIn(dir), `{"listen":"`+c.listen+`"}`)
			switch c.with {
			case token, spent:
				minted := time.Now()
				if c.with == spent {
					minted = minted.Add(-2 * time.Hour)
				}
				store := accesstoken.Store{Path: accesstoken.PathIn(dir), Now: func() time.Time { return minted }}
				if _, _, err := store.Mint("laptop", accesstoken.RolePeer, minted.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			case optOut:
				args = append(args, optOut)
			}
			err := serveMustReturn(t, args)
			if err == nil {
				t.Fatal("serve ended without a word")
			}
			if refused := strings.Contains(err.Error(), "refusing to bind") && containsAll(err.Error(), "subrouter token mint", optOut); refused == c.starts {
				t.Fatalf("serve ended with %v", err)
			}
			if c.starts && !strings.Contains(err.Error(), "invalid --sharing-policy") {
				t.Fatalf("serve ended before it had passed the gate: %v", err)
			}
		})
	}
}

// clearControlSecretEnv makes the test immune to ambient token configuration —
// an exported SUBROUTER_ADMIN_TOKEN on the host would silently satisfy the
// gate and turn these tests vacuous.
func clearControlSecretEnv(t *testing.T) {
	t.Helper()
	for _, name := range controlSecretEnvNames {
		t.Setenv(name, "")
	}
}

var controlSecretEnvNames = []string{
	"SUBROUTER_ADMIN_TOKEN", "SUBROUTER_ADMIN_TOKEN_FILE",
	"SUBROUTER_ACCOUNT_IMPORT_TOKEN", "SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE",
	"SUBROUTER_PROXY_TOKEN", "SUBROUTER_PROXY_TOKEN_FILE",
}

// serveMustReturn runs serve and requires it to return: every caller expects a refusal or the deliberate cloud-config failure. A
// broken gate would else hang the package. Callers use port 0, since one that got past a gate once sat beside the live daemon on
// 31415 and took its connections (2026-09-24).
func serveMustReturn(t *testing.T, args []string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- serve(args) }()
	select {
	case err := <-done:
		return err
	case <-time.After(90 * time.Second):
		t.Fatalf("serve %v did not return: it passed every startup gate and is serving", args)
		return nil
	}
}

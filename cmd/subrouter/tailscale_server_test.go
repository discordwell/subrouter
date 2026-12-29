package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testRoundTripFunc func(*http.Request) (*http.Response, error)

func (f testRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestFindTailscaleBinaryHonorsExecutableOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tailscale-test")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tailscaleBinaryEnv, path)
	got, err := findTailscaleBinary()
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("binary = %q, want %q", got, path)
	}
}

// A slow `tailscale status` is started again once, and no more than that.
func TestDefaultTailscaleStatusLoaderTriesASlowStatusTwice(t *testing.T) {
	bound := tailscaleStatusTimeout
	tailscaleStatusTimeout = 500 * time.Millisecond
	t.Cleanup(func() { tailscaleStatusTimeout = bound })
	for _, tc := range []struct {
		slow, runs int
		answers    bool
	}{{slow: 1, runs: 2, answers: true}, {slow: 9, runs: 2}} {
		t.Run(fmt.Sprintf("%d slow", tc.slow), func(t *testing.T) {
			dir := t.TempDir()
			binary := filepath.Join(dir, "tailscale-test")
			script := fmt.Sprintf("#!/bin/sh\ncd '%s'\necho run >> runs\n[ $(wc -l < runs) -gt %d ] || exec sleep 60\necho '{}'\n", dir, tc.slow)
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv(tailscaleBinaryEnv, binary)
			if _, err := defaultTailscaleStatusLoader(t.Context()); (err == nil) != tc.answers {
				t.Fatalf("answered = %v, want %v (%v)", err == nil, tc.answers, err)
			}
			runs, _ := os.ReadFile(filepath.Join(dir, "runs"))
			if got := strings.Count(string(runs), "run"); got != tc.runs {
				t.Fatalf("ran %d times, want %d", got, tc.runs)
			}
		})
	}
}

func TestDefaultTailscaleStatusLoaderForcesCLIMode(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "tailscale-test")
	script := "#!/bin/sh\n[ \"$TAILSCALE_BE_CLI\" = true ] || exit 42\nprintf '{\"Self\":{}}\\n'\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tailscaleBinaryEnv, binary)
	t.Setenv("TAILSCALE_BE_CLI", "0")
	if got, err := findTailscaleBinary(); err != nil || got != binary {
		t.Fatalf("binary = %q, %v; want %q", got, err, binary)
	}
	output, err := defaultTailscaleStatusLoader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(output)) != `{"Self":{}}` {
		t.Fatalf("status output = %q", output)
	}
}

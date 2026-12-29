package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// On 2026-12-22 one slow answer of `tailscale status` on a busy Mac stopped an upload, so it is asked a second time, and no more
// (PATCHES §161). The program is that of the Mac's app, which opens its window unless TAILSCALE_BE_CLI says otherwise.
func TestDefaultTailscaleStatusLoaderTriesASlowStatusTwice(t *testing.T) {
	bound := tailscaleStatusTimeout
	tailscaleStatusTimeout = 500 * time.Millisecond
	t.Cleanup(func() { tailscaleStatusTimeout = bound })
	t.Setenv("TAILSCALE_BE_CLI", "0")
	for slow, answers := range map[int]bool{1: true, 9: false} {
		dir := t.TempDir()
		binary := filepath.Join(dir, "tailscale-test")
		script := fmt.Sprintf("#!/bin/sh\n[ \"$TAILSCALE_BE_CLI\" = true ] || exit 42\ncd '%s'\necho run >> runs\n[ $(wc -l < runs) -gt %d ] || exec sleep 60\necho '{}'\n", dir, slow)
		if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(tailscaleBinaryEnv, binary)
		_, err := defaultTailscaleStatusLoader(t.Context())
		if runs, _ := os.ReadFile(filepath.Join(dir, "runs")); (err == nil) != answers || strings.Count(string(runs), "run") != 2 {
			t.Errorf("with %d slow answers: %v, after\n%s", slow, err, runs)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// `sr setup junk --plan` used to stop parsing at "junk", so --plan -- the flag
// whose whole promise is "change nothing" -- was silently dropped. cloudSetup
// then went past its --plan return, wrote cloud.json and minted the local proxy
// token (the key ceremony) before the review screen; only a non-terminal stdin
// kept it from going further. A stray word must fail the command before any of
// that.
func TestSetupStrayArgumentFailsBeforeWritingAnything(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cloudConfig := filepath.Join(home, ".config", "subrouter", "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", cloudConfig)
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: &out, errOut: &out}
	err := runner.run(context.Background(), []string{"setup", "junk", "--plan"})
	if err == nil || !strings.Contains(err.Error(), "unexpected arguments: junk") {
		t.Errorf("err = %v, want an unexpected-arguments refusal", err)
	}
	if _, statErr := os.Stat(cloudConfig); !os.IsNotExist(statErr) {
		t.Errorf("setup with a stray argument wrote %s (stat err %v)", cloudConfig, statErr)
	}
	if t.Failed() {
		t.Logf("output:\n%s", out.String())
	}
}

package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/config"
)

func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

// ops/deploy/lightsail/deploy-box.sh looks for these words in the log of the daemon that it has just started, and goes by them when it
// checks what the public address answers. serve says them before it reads its cloud config, which fails here, so it binds nothing.
func TestServeWarnsLoudlyWhenPublicAdminIsOn(t *testing.T) {
	for file, want := range map[string]bool{
		`{"public_listen":"127.0.0.1:31416","public_admin":true}`: true,
		`{"public_listen":"127.0.0.1:31416"}`:                     false,
		`{"public_admin":true}`:                                   false,
	} {
		restoreRules(t)
		stateDir := settingsHome(t)
		t.Setenv("SUBROUTER_CLOUD_CONFIG", stateDir) // a directory
		putFile(t, config.PathIn(stateDir), file)
		logs := captureDefaultLog(t)
		if err := serveMustReturn(t, []string{"--fetch-usage=false", "--sr-switch-interval=0"}); err == nil {
			t.Fatal("expected the deliberate cloud-config failure")
		}
		if said := logs.String(); strings.Contains(said, "PUBLIC ADMIN IS ON") != want {
			t.Errorf("%s: the log says\n%s", file, said)
		}
	}
}

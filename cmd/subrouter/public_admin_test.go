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

// serve says it at the top of every start: a WARN naming the setting and the
// public address it applies to. Run through serve itself; the fixture fails
// serve at the cloud-config load, after the line, without binding anything.
func TestServeWarnsLoudlyWhenPublicAdminIsOn(t *testing.T) {
	for file, want := range map[string]bool{
		`{"public_listen":"127.0.0.1:31416","public_admin":true}`: true,
		`{"public_listen":"127.0.0.1:31416"}`:                     false,
	} {
		restoreRules(t)
		stateDir := settingsHome(t)
		t.Setenv("SUBROUTER_CLOUD_CONFIG", stateDir) // a directory: serve fails after the warning
		putFile(t, config.PathIn(stateDir), file)
		logs := captureDefaultLog(t)
		if err := serveMustReturn(t, []string{"--fetch-usage=false", "--sr-switch-interval=0"}); err == nil {
			t.Fatal("expected the deliberate cloud-config failure")
		}
		if said := logs.String(); strings.Contains(said, "PUBLIC ADMIN IS ON") != want || want && !strings.Contains(said, "public_listen=127.0.0.1:31416") {
			t.Errorf("%s: the log says\n%s", file, said)
		}
	}
}

// With no public_listen there is no public listener to expose, and the line
// says the setting does nothing rather than that admin is public.
func TestPublicAdminWithoutAPublicListenerSaysItDoesNothing(t *testing.T) {
	var buf bytes.Buffer
	warnPublicAdmin(slog.New(slog.NewTextHandler(&buf, nil)), "")
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "no effect") ||
		strings.Contains(got, "PUBLIC ADMIN IS ON") {
		t.Fatalf("warnPublicAdmin with no public address logged:\n%s", got)
	}
}

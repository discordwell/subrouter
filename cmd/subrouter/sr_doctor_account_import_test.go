package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/config"
)

func TestDoctorFailsWhenServerRejectsImportCredential(t *testing.T) {
	isolateCloudConfig(t)
	// A box check: a keyless machine has no selected remote (PATCHES 17), so
	// doctor rightly skips it there. State the unlock.
	unlockRemoteGateForTest(t)
	local := healthServer(t, http.StatusOK)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "protected account import credential required", http.StatusUnauthorized)
	}))
	t.Cleanup(remote.Close)

	store := emptyStore(t)
	boxesHere(t, config.Box{Name: "mac-mini", Address: remote.URL, AdminToken: "stale-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "mac-mini")

	var out bytes.Buffer
	_ = runDoctorWith(context.Background(), &fakeController{present: true}, nil, store, &out)
	if !strings.Contains(out.String(), "FAIL  server account import") {
		t.Fatalf("expected a failing account import check:\n%s", out.String())
	}
}

func TestDoctorPassesWhenServerAcceptsImports(t *testing.T) {
	isolateCloudConfig(t)
	// A box check: a keyless machine has no selected remote (PATCHES 17), so
	// doctor rightly skips it there. State the unlock.
	unlockRemoteGateForTest(t)
	local := healthServer(t, http.StatusOK)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != serverAccountImportPath {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer import-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(remote.Close)

	store := emptyStore(t)
	boxesHere(t, config.Box{Name: "mac-mini", Address: remote.URL, AdminToken: "import-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "mac-mini")

	var out bytes.Buffer
	_ = runDoctorWith(context.Background(), &fakeController{present: true}, nil, store, &out)
	if !strings.Contains(out.String(), "ok    server account import") {
		t.Fatalf("expected a passing account import check:\n%s", out.String())
	}
}

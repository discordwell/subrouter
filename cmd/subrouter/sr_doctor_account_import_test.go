package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

func TestDoctorFailsWhenServerRejectsImportCredential(t *testing.T) {
	for token, want := range map[string]string{"stale-token": "FAIL  server account import", "import-token": "ok    server account import"} {
		isolateCloudConfig(t)
		t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
		local := healthServer(t, http.StatusOK)
		t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Header.Get("Authorization") != "Bearer import-token":
				http.Error(w, "protected account import credential required", http.StatusUnauthorized)
			case r.URL.Path != serverAccountImportPath:
				http.NotFound(w, r)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
		}))
		t.Cleanup(remote.Close)
		store := emptyStore(t)
		boxesHere(t, config.Box{Name: "mac-mini", Address: remote.URL, AdminToken: config.Secret(token)})
		t.Setenv("SUBROUTER_CODEX_SERVER", "mac-mini")

		var out bytes.Buffer
		_ = runDoctorWith(context.Background(), &fakeController{present: true}, nil, store, &out)
		if !strings.Contains(out.String(), want) {
			t.Fatalf("with %s, doctor does not say %q:\n%s", token, want, out.String())
		}
	}
}

// From the first tenant on, the agents on the server itself need a token. Nobody but `sr tenant create` said so.
func TestDoctorSaysWhatAgentsHereNeedAmongTenants(t *testing.T) {
	isolateCloudConfig(t)
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", healthServer(t, http.StatusOK).URL+"/v1")
	names := func() bool {
		var out bytes.Buffer
		_ = runDoctorWith(t.Context(), &fakeController{present: true}, nil, emptyStore(t), &out)
		return strings.Contains(out.String(), "config set token")
	}
	if names() {
		t.Error("a machine without tenants is told of a token")
	}
	if _, _, err := localTenantRegistry().Create("acme"); err != nil {
		t.Fatal(err)
	}
	if !names() {
		t.Error("after the first tenant doctor does not name the command that gives agents a token")
	}
}

// Two copies of the program, of which an update changes one, were seen by nobody until a command failed.
func TestDoctorNamesTwoBuildsOnlyWhenThereAreTwo(t *testing.T) {
	isolateCloudConfig(t)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", healthServer(t, http.StatusOK).URL+"/v1")
	for daemon, named := range map[string]bool{buildversion.Version(): false, "": false, "0.0.1-other": true} {
		daemonSays(t, proxy.SettingsReport{Settings: config.Default(), Version: daemon, Program: "/opt/subrouter"}, true, nil)
		var out bytes.Buffer
		_ = runDoctorWith(t.Context(), &fakeController{present: true}, nil, emptyStore(t), &out)
		if strings.Contains(out.String(), "the daemon runs 0.0.1-other (/opt/subrouter)") != named || strings.Contains(out.String(), "warn  version") != named {
			t.Errorf("the daemon is %q:\n%s", daemon, out.String())
		}
	}
}

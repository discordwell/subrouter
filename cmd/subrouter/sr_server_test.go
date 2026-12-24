package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
)

// A credential field that secrets leaves out passes through every redaction of
// a server's error text.
func TestServerConfigSecretsNamesEveryCredential(t *testing.T) {
	var server srServerConfig
	fields := reflect.ValueOf(&server).Elem()
	var credentials []string
	for i := range fields.NumField() {
		field := fields.Type().Field(i)
		if !field.IsExported() || field.Type.Kind() != reflect.String {
			continue
		}
		if name := field.Name; strings.HasSuffix(name, "Token") || strings.HasSuffix(name, "Key") || strings.HasSuffix(name, "Secret") {
			fields.Field(i).SetString("credential-of-" + name)
			credentials = append(credentials, name)
		}
	}
	if len(credentials) < 2 {
		t.Fatalf("found only %q; the scan no longer sees the credential fields", credentials)
	}
	secrets := server.secrets()
	for _, name := range credentials {
		if !slices.Contains(secrets, "credential-of-"+name) {
			t.Errorf("srServerConfig.%s is a credential that secrets() leaves out", name)
		}
	}
}

func TestServerControlRequestsNeverFollowRedirects(t *testing.T) {
	var redirected atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Add(1)
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", destination.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	runner := srRunner{client: source.Client()}
	server := srServerConfig{Name: "team", URL: source.URL}

	if _, err := runner.fetchServerAccounts(t.Context(), server); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("accounts redirect error = %v", err)
	}
	if _, _, err := runner.fetchServerUsageStatuses(t.Context(), server); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("usage status redirect error = %v", err)
	}
	if redirected.Load() != 0 {
		t.Fatalf("control request followed redirect %d time(s)", redirected.Load())
	}
}

func TestRemoteClaudeUsagePlanRoundTripAndFallback(t *testing.T) {
	statuses := []remoteServerUsageStatus{
		{ID: "max", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, PlanType: "max"},
		{ID: "pro", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, PlanType: "pro"},
		{ID: "free", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, PlanType: "free"},
		{ID: "missing", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		{ID: "legacy", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, PlanType: "claude"},
	}
	rows := usageRowsFromServerUsageStatuses(statuses)
	got := map[string]string{}
	for _, row := range rows {
		got[row.email] = row.planType
		if row.planType == "claude" {
			t.Fatalf("remote row retained provider placeholder: %+v", row)
		}
	}
	want := map[string]string{"max": "max", "pro": "pro", "free": "free", "missing": "unknown", "legacy": "unknown"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("remote plan labels = %v, want %v", got, want)
	}
}

func TestServerControlTransportErrorRedactsEmbeddedTenantKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	client := server.Client()
	baseURL := server.URL
	server.Close()
	runner := srRunner{client: client}
	credential := "srt_embedded_path_secret"
	_, err := runner.fetchServerAccounts(t.Context(), srServerConfig{
		Name: "legacy", URL: baseURL + "/t/" + credential,
	})
	if err == nil {
		t.Fatal("closed server request unexpectedly succeeded")
	}
	if strings.Contains(err.Error(), credential) || !strings.Contains(err.Error(), "/t/[redacted]") {
		t.Fatalf("control transport error exposed tenant path: %v", err)
	}
}

func TestSrBoxStatusReadsTheSweepCache(t *testing.T) {
	t.Setenv("COLUMNS", "200")
	home := t.TempDir()
	t.Setenv("HOME", home)
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if got := req.Header.Get("Authorization"); got != "Bearer secret-token" {
			t.Errorf("Authorization = %q", got)
		}
		if req.URL.Path == "/_subrouter/bedrock-cost" || req.URL.Path == "/_subrouter/azure-codex-cost" {
			_, _ = io.WriteString(w, `{"requests":0,"throttled":0}`)
			return
		}
		if req.URL.Path != "/_subrouter/usage-status" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		// Upstream asks for ?refresh=1 (a live provider sweep, #479/#544/#554).
		// This fork reads the daemon's shared sweep cache: each sweep refreshes
		// every account's token, and §44 refused extra sweep triggers.
		if req.URL.RawQuery != "" {
			t.Errorf("usage status query = %q, want the plain cached read", req.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]remoteServerUsageStatus{{
			ID: "acct@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth,
			Email: "acct@example.com", AuthValid: true, PlanType: "pro",
			Windows:            []accounts.UsageWindow{{UsedPercent: 20, LimitWindowSeconds: int64((5 * time.Hour) / time.Second)}},
			ComplimentaryReset: &accounts.ComplimentaryResetInfo{Known: true, Available: true},
		}})
	}))
	defer serverHTTP.Close()
	boxesHere(t, config.Box{Name: "team", Address: serverHTTP.URL, AdminToken: "secret-token"})

	var out bytes.Buffer
	runner := srRunner{
		store:  store,
		out:    &out,
		errOut: &out,
		client: serverHTTP.Client(),
	}
	if err := runner.run(context.Background(), []string{"box", "status", "team"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "acct@example.com") {
		t.Fatalf("status did not render usage table:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "avail") {
		t.Fatalf("status did not render complimentary reset status:\n%s", out.String())
	}
}

// Upstream's TestRemoteSingleAccountStatusChecksLiveUsage, adapted: in this
// fork `sr status <account>` on a remote reads the daemon's shared sweep cache
// with no ?refresh=1 (PATCHES §44, as in TestSrBoxStatusReadsTheSweepCache).
func TestRemoteSingleAccountStatusReadsTheSweepCache(t *testing.T) {
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/_subrouter/usage-status" || req.URL.RawQuery != "" {
			t.Errorf("single-account status requested %s?%s instead of the cached read", req.URL.Path, req.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]remoteServerUsageStatus{{
			ID: "acct@example.com", Email: "acct@example.com",
			Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth,
			AuthValid: true, PlanType: "max",
			Windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 20, LimitWindowSeconds: 18000}},
		}})
	}))
	defer serverHTTP.Close()
	var out bytes.Buffer
	runner := srRunner{out: &out, errOut: &out, client: serverHTTP.Client()}
	server := srServerConfig{Name: "team", URL: serverHTTP.URL}
	if err := runner.statusOneRemote(context.Background(), server, "acct@example.com"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "acct@example.com") || !strings.Contains(out.String(), "80%") {
		t.Fatalf("single-account status failed to show the account's quota: %s", out.String())
	}
}

func TestSRAddUsesDefaultRemoteServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The login reads the account list, with the admin token, to say
		// whether the server already held the account (PATCHES §136).
		if req.URL.Path == "/_subrouter/accounts" && req.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		if req.URL.Path != serverAccountImportPath {
			t.Errorf("unexpected path: %s", req.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		if got := req.Header.Get("Authorization"); got != "Bearer import-secret" {
			t.Error("Authorization header did not match the expected protected import credential")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer remote.Close()
	boxesHere(t, config.Box{Name: "team", Address: remote.URL, AdminToken: "import-secret"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "team")

	var out bytes.Buffer
	fake := &recordingSRCommandRunner{loginAuth: testCodexAuth("fresh@example.com", "acct_fresh")}
	runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake, client: remote.Client()}
	if err := runner.run(context.Background(), []string{"add", "codex", "--device-auth"}); err != nil {
		t.Fatal(err)
	}

	if !fake.hasCommand("codex", "login", "--device-auth") {
		t.Fatalf("missing remote login command: %#v", fake.commands)
	}
	for _, forbidden := range []string{"ssh", "scp", "gcloud"} {
		if fake.hasCommandPrefix(forbidden) {
			t.Fatalf("remote add must not execute %s: %#v", forbidden, fake.commands)
		}
	}
	if strings.Contains(out.String(), "this machine's pool") {
		t.Fatalf("top-level add should not add to local account store when a server is selected:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Added Codex account fresh@example.com to server team.") {
		t.Fatalf("missing server add confirmation:\n%s", out.String())
	}
}

func TestSRAddUsesExplicitRemoteServerWhileTeamStorageIsActive(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unlockRemoteGateForTest(t)
	t.Setenv("SUBROUTER_CODEX_SERVER", "gcp-staging")
	cloudConfigPath := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", cloudConfigPath)
	if err := os.WriteFile(cloudConfigPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var methods []string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != serverAccountImportPath {
			http.NotFound(w, req)
			return
		}
		methods = append(methods, req.Method)
		if got := req.Header.Get("Authorization"); got != "Bearer import-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer remote.Close()

	store := accounts.DefaultCodexStore()
	boxesHere(t, config.Box{Name: "gcp-staging", Address: remote.URL, AdminToken: "import-secret"})

	var out bytes.Buffer
	fake := &recordingSRCommandRunner{loginAuth: testCodexAuth("fresh@example.com", "acct_fresh")}
	runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake, client: remote.Client()}
	if err := runner.run(context.Background(), []string{"add", "codex", "--device-auth"}); err != nil {
		t.Fatal(err)
	}

	if !fake.hasCommand("codex", "login", "--device-auth") {
		t.Fatalf("missing remote login command: %#v", fake.commands)
	}
	if got, want := strings.Join(methods, ","), "GET,POST"; got != want {
		t.Fatalf("account-import methods = %q, want %q", got, want)
	}
	for _, forbidden := range []string{"ssh", "scp", "gcloud"} {
		if fake.hasCommandPrefix(forbidden) {
			t.Fatalf("remote add must not execute %s: %#v", forbidden, fake.commands)
		}
	}
	if !strings.Contains(out.String(), "Added Codex account fresh@example.com to server gcp-staging.") {
		t.Fatalf("missing server add confirmation:\n%s", out.String())
	}
}

func TestSRListUsesDefaultRemoteServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/_subrouter/accounts" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		if got := req.Header.Get("Authorization"); got != "Bearer secret-token" {
			t.Errorf("Authorization = %q", got)
		}
		_ = json.NewEncoder(w).Encode([]remoteServerAccount{{ID: "codex-owner-remote", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "remote@example.com"}})
	}))
	defer serverHTTP.Close()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "local@example.com",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    testCodexAuth("local@example.com", "acct_local"),
	}); err != nil {
		t.Fatal(err)
	}
	boxesHere(t, config.Box{Name: "team", Address: serverHTTP.URL, AdminToken: "secret-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "team")

	var out bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   store,
		out:     &out,
		errOut:  &out,
		client:  serverHTTP.Client(),
	}
	if err := runner.run(context.Background(), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "Server: team") || !strings.Contains(got, "remote@example.com") {
		t.Fatalf("list did not render remote server accounts:\n%s", got)
	}
	if strings.Contains(got, "local@example.com") {
		t.Fatalf("list read local accounts despite selected remote server:\n%s", got)
	}
	if strings.Contains(got, "codex-owner-remote") {
		t.Fatalf("default remote list leaked stable ID:\n%s", got)
	}
	out.Reset()
	if err := runner.run(context.Background(), []string{"list", "--ids"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "remote@example.com [codex-owner-remote]") {
		t.Fatalf("explicit remote ID list omitted stable ID:\n%s", out.String())
	}
}

func TestSRPickFailsWhenDefaultRemoteServerLacksUsageStatus(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/_subrouter/usage-status" {
			t.Errorf("unexpected remote request to %s", req.URL)
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer serverHTTP.Close()
	boxesHere(t, config.Box{Name: "team", Address: serverHTTP.URL, AdminToken: "box-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "team")

	runner := srRunner{
		program: "sr",
		store:   store,
		out:     io.Discard,
		errOut:  io.Discard,
		client:  serverHTTP.Client(),
	}

	err := runner.run(context.Background(), []string{"pick"})
	if err == nil || !strings.Contains(err.Error(), "does not support remote pick") {
		t.Fatalf("err = %v, want unsupported remote pick error", err)
	}
}

func TestSRServerEnvLocalKeepsCommandsLocal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_CODEX_SERVER", "local")
	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "local@example.com",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    testCodexAuth("local@example.com", "acct_local"),
	}); err != nil {
		t.Fatal(err)
	}
	boxesHere(t, config.Box{Name: "team", Address: "http://100.64.0.1:31415", AdminToken: "box-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "team")

	var out bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   store,
		out:     &out,
		errOut:  &out,
		client: &http.Client{Transport: srRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			t.Fatalf("unexpected remote request to %s", req.URL)
			return nil, nil
		})},
	}
	if err := runner.run(context.Background(), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "local@example.com") {
		t.Fatalf("local override did not use local account store:\n%s", out.String())
	}
}

func TestSRServerGenericEnvSelectsNamedServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// `sr server` and SUBROUTER_SERVER exist only on a keyed machine (PATCHES 17).
	unlockRemoteGateForTest(t)
	t.Setenv("SUBROUTER_SERVER", "team")
	t.Setenv("SUBROUTER_CODEX_SERVER", "local")
	store := accounts.DefaultCodexStore()
	boxesHere(t, config.Box{Name: "team", Address: "http://team.example:31415", AdminToken: "box-token"}, config.Box{Name: "other", Address: "http://other.example:31415", AdminToken: "box-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "other")

	runner := srRunner{store: store}
	server, ok, err := runner.selectedRemoteServer()
	if err != nil {
		t.Fatal(err)
	}
	if !ok || server.Name != "team" {
		t.Fatalf("selected server = %#v, ok=%v; want team", server, ok)
	}
}

func TestSRSwitchDoesNotMutateLocalWhenDefaultRemoteServerSelected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()
	localAuth := testCodexAuth("local@example.com", "acct_local")
	if err := accounts.WriteActiveCodexAuth(localAuth); err != nil {
		t.Fatal(err)
	}
	boxesHere(t, config.Box{Name: "team", Address: "http://100.64.0.1:31415", AdminToken: "box-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "team")

	var out bytes.Buffer
	runner := srRunner{program: "sr", store: store, out: &out, errOut: &out}
	err := runner.run(context.Background(), []string{"switch", "remote@example.com"})
	if err == nil || !strings.Contains(err.Error(), "will not edit local Codex state") {
		t.Fatalf("err = %v, want remote guard", err)
	}
	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil {
		t.Fatal(err)
	}
	if !ok || active.Tokens.RefreshToken != localAuth.Tokens.RefreshToken {
		t.Fatalf("active local auth was mutated")
	}
}

func TestUsageRowsFromServerUsageStatusesKeepsServerErrorWithoutEmail(t *testing.T) {
	rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{{
		Provider:    accounts.ProviderCodex,
		AuthChecked: true,
		AuthValid:   false,
		Error:       "read account store: permission denied",
	}})
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want one server error row", rows)
	}
	if rows[0].email != "server" || rows[0].err == nil || rows[0].err.Error() != "read account store: permission denied" {
		t.Fatalf("row = %+v", rows[0])
	}
}

func TestUsageRowsFromServerUsageStatusesKeepsStableIDForSelectionAndEmailForDisplay(t *testing.T) {
	rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{{
		ID:          "codex-owner-stable-key",
		Email:       "owner@example.com",
		Provider:    accounts.ProviderCodex,
		AuthMode:    accounts.AuthModeOAuth,
		PlanType:    "team",
		AuthValid:   true,
		AuthChecked: true,
	}})
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want one row", rows)
	}
	if rows[0].email != "codex-owner-stable-key" {
		t.Fatalf("selection ID = %q, want stable key", rows[0].email)
	}
	if got := displayUsageAccountName(rows[0]); got != "owner@example.com" {
		t.Fatalf("display name = %q, want login email", got)
	}
}

func TestUsageRowsFromServerUsageStatusesPreservesComplimentaryReset(t *testing.T) {
	rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{{
		ID:                 "acct@example.com",
		Email:              "acct@example.com",
		Provider:           accounts.ProviderCodex,
		AuthMode:           accounts.AuthModeOAuth,
		PlanType:           "pro",
		Windows:            []accounts.UsageWindow{{UsedPercent: 20, LimitWindowSeconds: int64((5 * time.Hour) / time.Second)}},
		ComplimentaryReset: &accounts.ComplimentaryResetInfo{Known: true, Consumed: true},
	}})
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want one row", rows)
	}
	if rows[0].complimentaryReset == nil || !rows[0].complimentaryReset.Consumed {
		t.Fatalf("complimentary reset not preserved: %+v", rows[0].complimentaryReset)
	}
}

func TestUsageRowsFromServerUsageStatusesKeepsStaleWindowsOnError(t *testing.T) {
	for _, providerError := range []string{
		"usage fetch failed: 401 Unauthorized",
		"usage fetch failed: 429 Too Many Requests",
	} {
		t.Run(providerError, func(t *testing.T) {
			rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{{
				ID:          "claude@example.com",
				Provider:    accounts.ProviderClaude,
				AuthMode:    accounts.AuthModeOAuth,
				AuthChecked: true,
				AuthValid:   true,
				Error:       providerError,
				Windows: []accounts.UsageWindow{
					{Name: "5h", UsedPercent: 25, LimitWindowSeconds: int64((5 * time.Hour) / time.Second), ResetAfterSeconds: 3600},
					{Name: "7d", UsedPercent: 40, LimitWindowSeconds: int64((7 * 24 * time.Hour) / time.Second), ResetAfterSeconds: 3 * 24 * 3600},
				},
			}})
			if len(rows) != 1 {
				t.Fatalf("rows = %+v, want one row", rows)
			}
			row := rows[0]
			if row.err == nil {
				t.Fatal("provider error was dropped")
			}
			if len(row.windows) != 2 || row.headroom != 0.6 {
				t.Fatalf("the last figures were not kept: %+v", row)
			}
			if row.gtoRecommended {
				t.Fatal("errored row must not be recommended for routing")
			}
		})
	}
}

func TestUsageRowsFromServerUsageStatusesPreservesProviderProbe(t *testing.T) {
	models := 12
	rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{{
		ID:                "qwen-token:work",
		Provider:          accounts.ProviderQwenToken,
		AuthMode:          accounts.AuthModeAPIKey,
		PlanType:          "qwen token plan key",
		ProviderHealth:    "ok",
		ProviderModels:    &models,
		ProviderEndpoints: []string{"/qwen-anthropic", "/qwen-token"},
	}})
	if len(rows) != 1 || rows[0].providerHealth != "ok" || rows[0].providerModels != 12 || !slices.Equal(rows[0].providerEndpoints, []string{"/qwen-anthropic", "/qwen-token"}) {
		t.Fatalf("rows = %+v, want provider health and model count", rows)
	}
}

func TestSRServerLoginUploadsFreshAuthAndRestoresLocalChain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()

	oldLocal := testCodexAuth("bob@example.com", "acct_old_local")
	freshServer := testCodexAuth("bob@example.com", "acct_fresh_server")
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "bob@example.com",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    oldLocal,
	}); err != nil {
		t.Fatal(err)
	}
	if err := accounts.WriteActiveCodexAuth(oldLocal); err != nil {
		t.Fatal(err)
	}

	var stateMu sync.Mutex
	var imported accounts.StoredCodexAccount
	var preflightRequests, importRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The login reads the account list, with the admin token, to say
		// whether the server already held the account (PATCHES §136).
		if req.URL.Path == "/_subrouter/accounts" && req.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		if req.URL.Path != "/_subrouter/account-import" {
			t.Errorf("path = %q, want account import endpoint", req.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		if got := req.Header.Get("Authorization"); got != "Bearer box-secret" {
			t.Error("Authorization header did not match the expected protected import credential")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch req.Method {
		case http.MethodGet:
			stateMu.Lock()
			preflightRequests++
			stateMu.Unlock()
		case http.MethodPost:
			var payload struct {
				Provider string                       `json:"provider"`
				Codex    *accounts.StoredCodexAccount `json:"codex"`
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Error(err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if payload.Provider != "codex" || payload.Codex == nil {
				t.Errorf("unexpected import payload: provider=%q codex=%v", payload.Provider, payload.Codex != nil)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			stateMu.Lock()
			importRequests++
			imported = *payload.Codex
			stateMu.Unlock()
		default:
			t.Errorf("method = %s, want GET preflight or POST import", req.Method)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()

	var out bytes.Buffer
	fake := &recordingSRCommandRunner{loginAuth: freshServer}
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake, client: server.Client()}
	boxesHere(t, config.Box{Name: "community", Address: server.URL, AdminToken: "box-secret"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "community")
	if err := runner.run(context.Background(), []string{"codex", "add", "--device-auth"}); err != nil {
		t.Fatal(err)
	}

	stored, ok, err := store.FindStored("bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("local account should have been restored")
	}
	if stored.Auth.Tokens.RefreshToken != oldLocal.Tokens.RefreshToken {
		t.Fatalf("local refresh token = %q, want old chain", stored.Auth.Tokens.RefreshToken)
	}
	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil {
		t.Fatal(err)
	}
	if !ok || active.Tokens.RefreshToken != oldLocal.Tokens.RefreshToken {
		t.Fatalf("active auth was not restored")
	}
	if !fake.hasCommand("codex", "login", "--device-auth") {
		t.Fatalf("missing device-auth login command: %#v", fake.commands)
	}
	stateMu.Lock()
	gotPreflightRequests := preflightRequests
	gotImportRequests := importRequests
	gotImported := imported
	stateMu.Unlock()
	if gotPreflightRequests != 1 || gotImportRequests != 1 {
		t.Fatalf("account import requests = preflight:%d post:%d, want 1 each", gotPreflightRequests, gotImportRequests)
	}
	expectedIdentifier, err := accounts.CodexOAuthIdentifier(freshServer)
	if err != nil {
		t.Fatal(err)
	}
	if gotImported.Email != expectedIdentifier || gotImported.Auth.Tokens == nil || gotImported.Auth.Tokens.RefreshToken != freshServer.Tokens.RefreshToken {
		t.Fatalf("server did not receive fresh OAuth account for bob@example.com")
	}
	if gotImported.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin {
		t.Fatalf("server OAuth origin = %q, want isolated server login", gotImported.OAuthCredentialOrigin)
	}
	for _, forbidden := range []string{"ssh", "scp", "gcloud"} {
		if fake.hasCommandPrefix(forbidden) {
			t.Fatalf("server login must never execute %s: %#v", forbidden, fake.commands)
		}
	}
	if !strings.Contains(out.String(), "Your own Codex login (~/.codex) was not touched.") {
		t.Fatalf("missing ownership message:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "The new bob@example.com refresh token is stored on community, not kept as your local active login.") {
		t.Fatalf("missing server token ownership message:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Uploading bob@example.com to server community...") {
		t.Fatalf("missing upload progress message:\n%s", out.String())
	}
	if !fake.hasEnvPrefix("CODEX_HOME=") {
		t.Fatalf("server login should isolate Codex auth via CODEX_HOME: %#v", fake.envs)
	}
}

func TestSRServerLoginRejectsUnexpectedEmailWithoutUpload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()

	oldLocal := testCodexAuth("alice@example.com", "acct_old_local")
	wrongLogin := testCodexAuth("wrong@example.com", "acct_wrong")
	if err := accounts.WriteActiveCodexAuth(oldLocal); err != nil {
		t.Fatal(err)
	}
	var postCountMu sync.Mutex
	postCount := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			postCountMu.Lock()
			postCount++
			postCountMu.Unlock()
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer remote.Close()

	var out bytes.Buffer
	fake := &recordingSRCommandRunner{loginAuth: wrongLogin}
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: fake, client: remote.Client()}
	server := srServerConfig{Name: "community", URL: remote.URL, AccountImportToken: "import-secret"}

	err := runner.serverLoginOne(context.Background(), server, true, codexLoginPin{email: "alice@example.com", typed: true})
	if err == nil || !strings.Contains(err.Error(), "expected alice@example.com") {
		t.Fatalf("error = %v", err)
	}
	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil {
		t.Fatal(err)
	}
	if !ok || active.Tokens.RefreshToken != oldLocal.Tokens.RefreshToken {
		t.Fatalf("active auth was not restored")
	}
	postCountMu.Lock()
	gotPostCount := postCount
	postCountMu.Unlock()
	if gotPostCount != 0 {
		t.Fatalf("wrong OAuth identity triggered %d account import POST(s)", gotPostCount)
	}
	for _, forbidden := range []string{"ssh", "scp", "gcloud"} {
		if fake.hasCommandPrefix(forbidden) {
			t.Fatalf("wrong login must not execute %s: %#v", forbidden, fake.commands)
		}
	}
}

func TestSRServerLoginPreflightFailureDoesNotStartOAuth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()

	fake := &recordingSRCommandRunner{loginAuth: testCodexAuth("fresh@example.com", "fresh-refresh")}
	var out bytes.Buffer
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer serverHTTP.Close()
	boxesHere(t, config.Box{Name: "team", Address: serverHTTP.URL, AdminToken: "import-secret"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "team")
	runner := srRunner{
		program: "sr",
		store:   store,
		in:      strings.NewReader(""),
		out:     &out,
		errOut:  &out,
		cmd:     fake,
		client:  serverHTTP.Client(),
	}

	err := runner.run(context.Background(), []string{"add"})
	if err == nil || !strings.Contains(err.Error(), "account-import preflight failed") {
		t.Fatalf("error = %v, want preflight failure", err)
	}
	if fake.hasCommandPrefix("codex", "login") {
		t.Fatalf("OAuth started despite failed account-import preflight: %#v", fake.commands)
	}
	for _, forbidden := range []string{"ssh", "scp", "gcloud"} {
		if fake.hasCommandPrefix(forbidden) {
			t.Fatalf("login preflight must not execute %s: %#v", forbidden, fake.commands)
		}
	}
}

type recordingSRCommandRunner struct {
	mu                  sync.Mutex
	loginAuth           accounts.CodexAuthFile
	loginAuths          []accounts.CodexAuthFile
	onLogin             func(env []string)
	commands            [][]string
	envs                [][]string
	failCommandPrefixes []failCommandPrefix
}

func (r *recordingSRCommandRunner) Run(ctx context.Context, name string, args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	return r.RunWithEnv(ctx, name, args, nil, stdin, stdout, stderr)
}

func (r *recordingSRCommandRunner) RunWithEnv(_ context.Context, name string, args []string, env []string, _ io.Reader, _ io.Writer, _ io.Writer) error {
	r.mu.Lock()
	command := append([]string{name}, args...)
	r.commands = append(r.commands, command)
	r.envs = append(r.envs, append([]string(nil), env...))
	for i := range r.failCommandPrefixes {
		failure := &r.failCommandPrefixes[i]
		if failure.times > 0 && commandHasPrefix(command, failure.prefix) {
			failure.times--
			err := failure.err
			r.mu.Unlock()
			return err
		}
	}
	loginAuth := r.loginAuth
	if name == "codex" && len(args) > 0 && args[0] == "login" {
		if len(r.loginAuths) > 0 {
			loginAuth = r.loginAuths[0]
			r.loginAuths = r.loginAuths[1:]
		}
		onLogin := r.onLogin
		r.mu.Unlock()
		if onLogin != nil {
			onLogin(env)
		}
		body, err := jsonMarshalIndent(loginAuth)
		if err != nil {
			return err
		}
		path := authPathFromEnv(env)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, body, 0o600)
	}
	r.mu.Unlock()
	return nil
}

func authPathFromEnv(env []string) string {
	for _, item := range env {
		if strings.HasPrefix(item, "CODEX_HOME=") {
			return filepath.Join(strings.TrimPrefix(item, "CODEX_HOME="), "auth.json")
		}
	}
	return accounts.DefaultCodexAuthPath()
}

type failCommandPrefix struct {
	prefix []string
	times  int
	err    error
}

func (r *recordingSRCommandRunner) Output(context.Context, string, []string) ([]byte, error) {
	return nil, nil
}

func (r *recordingSRCommandRunner) hasEnvPrefix(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, env := range r.envs {
		for _, item := range env {
			if strings.HasPrefix(item, prefix) {
				return true
			}
		}
	}
	return false
}

func (r *recordingSRCommandRunner) hasCommand(parts ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, command := range r.commands {
		if len(command) != len(parts) {
			continue
		}
		matches := true
		for i := range parts {
			if command[i] != parts[i] {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func (r *recordingSRCommandRunner) countCommand(parts ...string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, command := range r.commands {
		if len(command) != len(parts) {
			continue
		}
		matches := true
		for i := range parts {
			if command[i] != parts[i] {
				matches = false
				break
			}
		}
		if matches {
			count++
		}
	}
	return count
}

func (r *recordingSRCommandRunner) hasCommandPrefix(parts ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, command := range r.commands {
		if commandHasPrefix(command, parts) {
			return true
		}
	}
	return false
}

func (r *recordingSRCommandRunner) countCommandPrefix(parts ...string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, command := range r.commands {
		if commandHasPrefix(command, parts) {
			count++
		}
	}
	return count
}

func commandHasPrefix(command []string, parts []string) bool {
	if len(command) < len(parts) {
		return false
	}
	for i := range parts {
		if command[i] != parts[i] {
			return false
		}
	}
	return true
}

func TestParallelServerLoginSerializesAndPreservesLocalAuth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()

	local := testCodexAuth("local@example.com", "acct_local")
	if err := accounts.WriteActiveCodexAuth(local); err != nil {
		t.Fatal(err)
	}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer remote.Close()
	server := srServerConfig{Name: "team", URL: remote.URL, AccountImportToken: "import-secret"}

	var outA bytes.Buffer
	outB := &signalingWriter{marker: "Another sr add/login is in progress; waiting...", seen: make(chan struct{})}
	errB := make(chan error, 1)
	doneB := make(chan struct{})
	fakeB := &recordingSRCommandRunner{loginAuth: testCodexAuth("lc+5@cmux.com", "acct_lc5")}
	fakeA := &recordingSRCommandRunner{
		loginAuth: testCodexAuth("lc+4@cmux.com", "acct_lc4"),
		// A holds the login lock while it logs in. B starts here, and A stays
		// in its login until B says it waits, so B always finds the lock held.
		// A B that ends without waiting, or waits without saying so, fails
		// the checks below instead of hanging the test.
		onLogin: func([]string) {
			go func() {
				defer close(doneB)
				runner := srRunner{program: "sr", store: store, out: outB, errOut: outB, cmd: fakeB, client: remote.Client()}
				errB <- runner.serverLoginOne(context.Background(), server, true, codexLoginPin{})
			}()
			select {
			case <-outB.seen:
			case <-doneB:
			case <-time.After(10 * time.Second):
			}
		},
	}

	runner := srRunner{store: store, out: &outA, errOut: &outA, cmd: fakeA, client: remote.Client()}
	if err := runner.serverLoginOne(context.Background(), server, true, codexLoginPin{}); err != nil {
		t.Fatalf("login A: %v\n%s", err, outA.String())
	}
	if err := <-errB; err != nil {
		t.Fatalf("login B: %v\n%s", err, outB.buf.String())
	}

	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil {
		t.Fatal(err)
	}
	if !ok || active.Tokens.RefreshToken != local.Tokens.RefreshToken {
		t.Fatalf("local active auth was mutated by parallel server logins")
	}
	combined := outA.String() + outB.buf.String()
	if !strings.Contains(combined, "Another sr add/login is in progress; waiting...") {
		t.Fatalf("expected waiter message for concurrent login:\n%s", combined)
	}
	if !strings.Contains(combined, "Added Codex account lc+4@cmux.com to server team.") {
		t.Fatalf("missing lc+4 upload:\n%s", combined)
	}
	if !strings.Contains(combined, "Added Codex account lc+5@cmux.com to server team.") {
		t.Fatalf("missing lc+5 upload:\n%s", combined)
	}
	if !strings.Contains(combined, "Uploading lc+4@cmux.com to server team...") ||
		!strings.Contains(combined, "Uploading lc+5@cmux.com to server team...") {
		t.Fatalf("missing upload progress indicators:\n%s", combined)
	}
}

func TestParseAPIKeyProviderClaude(t *testing.T) {
	provider, err := parseAPIKeyProvider("claude")
	if err != nil {
		t.Fatal(err)
	}
	if provider != accounts.ProviderClaude {
		t.Fatalf("provider = %q, want claude", provider)
	}
}

func jsonMarshalIndent(value any) ([]byte, error) {
	return json.MarshalIndent(value, "", "  ")
}

func TestParseAPIKeyProviderCoversEveryProvider(t *testing.T) {
	cases := map[string]accounts.Provider{
		"":                accounts.ProviderCodex,
		"codex":           accounts.ProviderCodex,
		"openai":          accounts.ProviderCodex,
		"claude":          accounts.ProviderClaude,
		"anthropic":       accounts.ProviderClaude,
		"kimi":            accounts.ProviderKimi,
		"kimi-for-coding": accounts.ProviderKimi,
		"zai":             accounts.ProviderZAI,
		"glm":             accounts.ProviderZAI,
		"openrouter":      accounts.ProviderOpenRouter,
		"open-router":     accounts.ProviderOpenRouter,
		"  OpenRouter  ":  accounts.ProviderOpenRouter,
		"qwen-anthropic":  accounts.ProviderQwenToken,
		"deepseek":        accounts.ProviderDeepSeek,
		"together":        accounts.ProviderTogether,
		"together-ai":     accounts.ProviderTogether,
		"fireworks":       accounts.ProviderFireworks,
		"fireworks-ai":    accounts.ProviderFireworks,
		"opencode-zen":    accounts.ProviderOpenCodeZen,
		"zen":             accounts.ProviderOpenCodeZen,
	}
	for value, want := range cases {
		got, err := parseAPIKeyProvider(value)
		if err != nil {
			t.Fatalf("parseAPIKeyProvider(%q) failed: %v", value, err)
		}
		if got != want {
			t.Fatalf("parseAPIKeyProvider(%q) = %q, want %q", value, got, want)
		}
	}
	if _, err := parseAPIKeyProvider("gemini"); err == nil {
		t.Fatal("an unsupported provider must be rejected")
	} else if !strings.Contains(err.Error(), "openrouter") {
		t.Fatalf("the error should list openrouter as supported, got %v", err)
	}
	if got, err := parseAPIKeyProvider("acme-relay"); err != nil || got != accounts.Provider("acme-relay") {
		t.Fatalf("declared provider name = %q, %v", got, err)
	}
	for _, invalid := range []string{"a/b", "two words", "v1"} {
		if _, err := parseAPIKeyProvider(invalid); err == nil {
			t.Fatalf("invalid declared provider name %q should be rejected", invalid)
		}
	}
}

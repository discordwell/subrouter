package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
)

const hostedTestKey, otherTeamsKey = "srt_0123456789abcdef0123456789abcdef", "srt_fedcba9876543210fedcba9876543210"

// sr login goes from the page in the browser to a machine whose commands and whose Codex go to hosted storage: with the team's own key
// there, which is given for the login of a moment ago. A page that fails for a moment is asked again, and a login that gets no key says so.
// sr team use takes both to the other team, or Codex went on with the accounts of the one before.
func TestSignInToHostedStorage(t *testing.T) {
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user","project_id":"project","selected_team_id":"team-1"}`))
	access := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256"}`)) + "." + claims + ".signature"
	for _, noKey := range []bool{false, true} {
		polls, exchangedFor := 0, ""
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			says := func(body map[string]any) { _ = json.NewEncoder(w).Encode(body) }
			switch r.URL.Path {
			case "/api/cli/config":
				says(map[string]any{"version": 1,
					"auth":      map[string]string{"apiUrl": server.URL, "projectId": "project", "publishableClientKey": "pck_test", "confirmUrl": server.URL + "/handler/cli-auth-confirm"},
					"subrouter": map[string]string{"url": "https://published.example", "exchangeUrl": server.URL + "/api/subrouter/exchange"}})
			case "/auth/cli":
				says(map[string]any{"polling_code": "poll", "login_code": "login", "expires_at": time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)})
			case "/auth/cli/poll":
				if polls++; polls == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusCreated)
				says(map[string]any{"status": "success", "refresh_token": "refresh"})
			case "/auth/oauth/token":
				if polls < 2 {
					w.WriteHeader(http.StatusBadRequest) // nobody has approved it yet
					return
				}
				says(map[string]any{"access_token": access, "refresh_token": "rotated"})
			case "/teams":
				says(map[string]any{"items": []map[string]string{{"id": "team-1", "display_name": "Acme"}, {"id": "team-2", "display_name": "Beta"}}})
			case "/api/subrouter/exchange":
				if exchangedFor = r.Header.Get("Authorization") + " " + r.Header.Get("X-Stack-Refresh-Token"); noKey {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				key := map[string]string{"team-1": hostedTestKey, "team-2": otherTeamsKey}[r.Header.Get("X-Cmux-Team-Id")]
				says(map[string]any{"tenantId": r.Header.Get("X-Cmux-Team-Id"), "tenantName": "a team", "tenantKey": key, "proxyUrl": server.URL + "/t/" + key, "capabilities": []string{"use", "manage_accounts"}})
			case "/users/me": // the team is chosen
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		home := sandboxHostConfig(t)
		runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, client: server.Client(), cloudLoginPollInterval: 10 * time.Millisecond}
		line := "login --no-browser --hosted-url " + server.URL
		if noKey {
			line += " --base-url " + server.URL
		} else if err := broker.SaveConfig(os.Getenv("SUBROUTER_CLOUD_CONFIG"), broker.Config{BaseURL: server.URL}); err != nil { // a login of before went there
			t.Fatal(err)
		}
		err := runner.run(t.Context(), strings.Fields(line))
		if exchangedFor != "Bearer "+access+" rotated" {
			t.Errorf("the team's key was asked for with %q", exchangedFor)
		}
		if noKey {
			if err == nil || !strings.Contains(err.Error(), "exchange failed") {
				t.Errorf("without a key the login ends with %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, now := range []struct{ line, team, key string }{{"", "team-1", hostedTestKey}, {"team use Beta", "team-2", otherTeamsKey}} {
			if now.line != "" {
				if err := runner.run(t.Context(), strings.Fields(now.line)); err != nil {
					t.Fatal(err)
				}
			}
			if to, ok, err := runner.selectedRemoteServer(); err != nil || !ok || to.URL != server.URL || to.TenantKey != now.key {
				t.Errorf("%s: the commands go to %+v (%v, %v)", now.team, to, ok, err)
			}
			if kept := signedInAs(t); kept.AccessToken != access || kept.RefreshToken != "rotated" || kept.TeamID != now.team || kept.CredentialSource != broker.CredentialSourceHosted {
				t.Errorf("%s: the next command finds %+v", now.team, kept)
			}
			if codex, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml")); err != nil || !strings.Contains(string(codex), server.URL+"/t/"+now.key+"/v1") {
				t.Errorf("%s: Codex goes to %v\n%s", now.team, err, codex)
			}
		}
	}
}

// A repair signs in to an account that the team has, and puts the new login in the place of the old one under the name there, whatever
// address it was signed in with. Your own login stays as it is.
func TestARepairOfATeamsLoginReplacesIt(t *testing.T) {
	sandboxHostConfig(t)
	writeActiveCodex(t, testCodexAuth("me@example.com", "acct_me"))
	own := codexFile(t)
	var repaired broker.AccountUpload
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.String() {
		case "GET /api/subrouter/accounts":
			_, _ = io.WriteString(w, `{"accounts":[{"id":"shared-codex","kind":"codex","label":"Production Codex","email":"hosted@example.com"}]}`)
		case "POST /api/subrouter/accounts/shared-codex/repair?adopt=1":
			_ = json.NewDecoder(r.Body).Decode(&repaired)
			_, _ = io.WriteString(w, `{"account":{"id":"shared-codex","kind":"codex","label":"Production Codex"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := broker.NewClient(broker.Config{BaseURL: server.URL, AccessToken: "access", RefreshToken: "refresh", TeamID: "team-1", CredentialSource: broker.CredentialSourceTeam})
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out, cmd: &recordingSRCommandRunner{loginAuth: testCodexAuth("hosted@example.com", "acct_new")}}
	if err := runner.cloudAccountRepair(t.Context(), client, []string{"shared-codex"}); err != nil {
		t.Fatal(err)
	}
	if repaired["accountId"] != "shared-codex" || repaired["label"] != "Production Codex" || repaired["oauthCredentialOrigin"] != string(accounts.CodexOAuthOriginIsolatedServerLogin) || !strings.Contains(out.String(), "Signed in again as hosted@example.com") {
		t.Errorf("the team gets %v (the tokens apart), and the person hears\n%s", repaired["accountId"], out.String())
	}
	if !bytes.Equal(own, codexFile(t)) {
		t.Error("your own login changed")
	}
}

// On a machine whose storage is the hosted one, sr shows the accounts there, and what to do when there are none. The word local in
// SUBROUTER_CODEX_SERVER keeps a command here, and then nobody is asked there.
func TestWhatSrShowsWithHostedStorage(t *testing.T) {
	asked, page := 0, []proxy.AccountUsageStatus{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked++; r.URL.Path != "/t/"+hostedTestKey+"/_subrouter/usage-status" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer server.Close()
	for _, test := range []struct {
		line, box string
		held      bool
		says      []string
	}{
		{"", "", true, []string{"hosted cmux (Hosted team, team-1)", "hosted@example.com", "75%"}},
		{"", "", false, []string{"sr add codex"}},
		{"", "local", true, nil}, {"switch", "local", true, nil}, {"status", "local", true, nil},
	} {
		sandboxHostConfig(t)
		t.Setenv("COLUMNS", "160")
		t.Setenv("SUBROUTER_SERVER", "")
		t.Setenv("SUBROUTER_CODEX_SERVER", test.box)
		if err := broker.SaveConfig(os.Getenv("SUBROUTER_CLOUD_CONFIG"), broker.Config{Version: 1, BaseURL: "https://cmux.com", AccessToken: "access", RefreshToken: "refresh",
			TeamID: "team-1", TeamName: "Hosted team", CredentialSource: broker.CredentialSourceHosted, HostedURL: server.URL, TenantKey: hostedTestKey}); err != nil {
			t.Fatal(err)
		}
		asked, page = 0, nil
		if test.held {
			page = []proxy.AccountUsageStatus{codexRow("hosted@example.com", false, 0, 25)}
		}
		var out bytes.Buffer
		err := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out}.run(t.Context(), strings.Fields(test.line))
		if here := test.box == "local"; (asked == 0) != here || !here && err != nil {
			t.Errorf("sr %s, with %q: hosted storage was asked %d times (%v)", test.line, test.box, asked, err)
		}
		for _, says := range test.says {
			if !strings.Contains(out.String(), says) {
				t.Errorf("sr %s does not say %q:\n%s", test.line, says, out.String())
			}
		}
	}
}

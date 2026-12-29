package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/stackauth"
)

// hostedAt is a machine that is signed in to hosted storage, whose sign-ins are at stack.
func hostedAt(t *testing.T, stack string) (srRunner, *bytes.Buffer) {
	t.Helper()
	sandboxHostConfig(t)
	if err := broker.SaveConfig(os.Getenv("SUBROUTER_CLOUD_CONFIG"), broker.Config{BaseURL: "https://cmux.com", AccessToken: "access", RefreshToken: "refresh", TeamID: "team-a", TeamName: "Alpha",
		CredentialSource: broker.CredentialSourceHosted, HostedURL: "https://sr.cmux.dev", TenantKey: hostedTestKey, StackAPIURL: stack, StackProjectID: "project", StackPublishable: "pck_test"}); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	return srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: out, errOut: out}, out
}

func signedInAs(t *testing.T) broker.Config {
	t.Helper()
	config, err := broker.LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// Somebody of several teams has to say which one is meant, and reads what there is to choose from.
func TestSomebodyOfSeveralTeamsNamesOne(t *testing.T) {
	teams := []stackauth.Team{{ID: "team-a", DisplayName: "Alpha"}, {ID: "team-b", DisplayName: "Beta"}}
	if _, err := matchNativeStackTeam(teams, ""); err == nil || !strings.Contains(err.Error(), "Alpha") || !strings.Contains(err.Error(), "Beta") || !strings.Contains(err.Error(), "--team") {
		t.Errorf("of two: %v", err)
	}
	if only, err := matchNativeStackTeam(teams[:1], ""); err != nil || only.ID != "team-a" {
		t.Errorf("of one: %+v, %v", only, err)
	}
}

// Hosted storage cannot be chosen without a login there, and then every command would fail until somebody chose another.
func TestNobodyChoosesAStorageThatTheyCannotUse(t *testing.T) {
	sandboxHostConfig(t)
	err := srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: io.Discard, errOut: io.Discard}.cloudStorage([]string{"hosted"})
	if _, left := os.Stat(os.Getenv("SUBROUTER_CLOUD_CONFIG")); err == nil || !strings.Contains(err.Error(), "sr login") || !os.IsNotExist(left) {
		t.Errorf("it ends with %v, and the choice was written: %v", err, left)
	}
}

// Each question of a command that renews the login spends the refresh token. The new one is kept though the command fails after it:
// sr team use, which renews it twice, kept the first (2026-12-29), and then nobody was signed in any more.
func TestACommandThatFailsKeepsTheRenewedLogin(t *testing.T) {
	for line, fails := range map[string]string{"team list": "/teams", "team use Beta": "/api/subrouter/exchange"} {
		renewals := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, fails):
				w.WriteHeader(http.StatusServiceUnavailable)
			case r.URL.Path == "/auth/oauth/token":
				renewals++
				_, _ = fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-%[1]d"}`, renewals)
			case r.URL.Path == "/teams":
				_, _ = io.WriteString(w, `{"items":[{"id":"team-a","display_name":"Alpha"},{"id":"team-b","display_name":"Beta"}]}`)
			}
		}))
		defer server.Close()
		runner, _ := hostedAt(t, server.URL)
		path := os.Getenv("SUBROUTER_CLOUD_CONFIG")
		before := signedInAs(t)
		before.HostedExchangeURL = server.URL + "/api/subrouter/exchange"
		if err := broker.SaveConfig(path, before); err != nil {
			t.Fatal(err)
		}
		err := runner.run(t.Context(), strings.Fields(line))
		if left := signedInAs(t); err == nil || renewals == 0 || left.RefreshToken != fmt.Sprint("refresh-", renewals) || left.AccessToken != fmt.Sprint("access-", renewals) || left.TeamID != "team-a" || left.TenantKey != before.TenantKey {
			t.Errorf("sr %s ends with %v after %d renewals, and leaves the login %q of %s", line, err, renewals, left.RefreshToken, left.TeamID)
		}
	}
}

// A logout renews its session to end it, since the token that is stored may have run out. The login goes from this machine once the
// session is over, and with it the team's key from Codex's settings. It stays, in its newest form, while that is not known, and while
// Codex's settings could not be changed, or no second logout would finish that.
func TestWhatALogoutLeavesHere(t *testing.T) {
	const renewed = `{"access_token":"fresh-access","refresh_token":"fresh-refresh"}`
	for _, row := range []struct {
		name                 string
		renewal, end         int
		renewalSays, endSays string
		says                 string
		left                 string // the refresh token
		stuck                bool   // whether Codex's settings cannot be written
	}{
		{name: "it ends", renewal: http.StatusOK, renewalSays: renewed, end: http.StatusNoContent, says: "Logged out of cmux.com"},
		{name: "it had run out", renewal: http.StatusBadRequest, renewalSays: `{"code":"REFRESH_TOKEN_EXPIRED"}`, says: "already expired or revoked"},
		{name: "it was ended elsewhere", renewal: http.StatusOK, renewalSays: renewed, end: http.StatusNotFound, endSays: `{"code":"SESSION_NOT_FOUND"}`, says: "already expired or revoked"},
		{name: "the client is refused", renewal: http.StatusBadRequest, renewalSays: `{"code":"INVALID_CLIENT"}`, says: "kept so logout can be retried", left: "refresh"},
		{name: "no answer to the renewal", renewal: http.StatusServiceUnavailable, says: "kept so logout can be retried", left: "refresh"},
		{name: "Codex's settings are stuck", renewal: http.StatusOK, renewalSays: renewed, end: http.StatusNoContent, says: "rerun 'sr logout'", left: "fresh-refresh", stuck: true},
		{name: "no answer to the end", renewal: http.StatusOK, renewalSays: renewed, end: http.StatusServiceUnavailable, says: "refreshed local credentials were kept", left: "fresh-refresh"},
	} {
		t.Run(row.name, func(t *testing.T) {
			ends := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/auth/oauth/token":
					w.WriteHeader(row.renewal)
					_, _ = io.WriteString(w, row.renewalSays)
				case "/auth/sessions/current":
					ends++
					if r.Header.Get("X-Stack-Access-Token") != "fresh-access" || r.Header.Get("X-Stack-Refresh-Token") != "fresh-refresh" {
						t.Error("the end of the session is asked for with its old tokens")
					}
					w.WriteHeader(row.end)
					_, _ = io.WriteString(w, row.endSays)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			runner, output := hostedAt(t, server.URL)
			codex, err := writeCodexConfigForServer(hostedServer(signedInAs(t)))
			if err != nil {
				t.Fatal(err)
			}
			if row.stuck {
				if err := errors.Join(os.Rename(codex, codex+".kept"), os.Mkdir(codex, 0o700)); err != nil {
					t.Fatal(err)
				}
				codex += ".kept"
			}
			err = runner.cloudLogout(t.Context())
			if there := strings.Contains(readFile(t, codex), hostedTestKey); there != (row.left != "") {
				t.Errorf("Codex still goes to hosted storage: %t", there)
			}
			said := output.String()
			if err != nil {
				said += err.Error()
			}
			if (err != nil) != (row.left != "") || !strings.Contains(said, row.says) || (ends > 0) != (row.end != 0) {
				t.Errorf("it ends with %v, asked for the end %d times, and says %q; want %q", err, ends, said, row.says)
			}
			config := signedInAs(t)
			if row.left == "" {
				if config.AccessToken+config.RefreshToken+config.TeamID+config.TeamName+config.HostedURL+config.HostedExchangeURL+config.TenantKey != "" || len(config.TenantCapabilities) != 0 || config.CredentialSource != broker.CredentialSourceLocal {
					t.Errorf("something of the login is still here: %+v", config)
				}
				return
			}
			if config.RefreshToken != row.left || config.TenantKey == "" || strings.Contains(said, "Logged out of cmux.com") {
				t.Errorf("left here: %+v; want the refresh token %q and the key. It says %q", config, row.left, said)
			}
		})
	}
}

// With hosted storage a login is pushed to no box, whether one is named or not: its place is the store.
func TestWithHostedStorageNoLoginIsPushedToABox(t *testing.T) {
	runner, _ := hostedAt(t, "https://api.stack-auth.com/api/v1")
	for _, server := range []string{"", "home"} {
		if err := runner.pushClaudeProfileToServer(t.Context(), "work", server, false); err == nil || !strings.Contains(err.Error(), "hosted cmux") {
			t.Errorf("a push to %q ends with %v", server, err)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A spent meter is the first thing a Status cell says, ahead of "not
// serving" (PATCHES §136): it says when the account is back, which a switch
// to it needs to know. The realistic state is an account the person uses
// themselves: a record from before isolated logins whose chain ~/.codex
// holds. Bare sr shows the meter; sr status shows the meter in the cell and
// still says under the table that the account does not serve, so nothing
// is hidden.
func TestStatusCellPutsASpentMeterAheadOfNotServing(t *testing.T) {
	for _, tc := range []struct {
		name            string
		primary, second float64
		cell            string
	}{
		{"week out", 0, 100, "week out"},
		{"5h out", 100, 55, "5h out, back "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CODEX_HOME", "")
			t.Setenv("SUBROUTER_STATE_DIR", "")
			t.Setenv("COLUMNS", "200")
			t.Setenv("NO_COLOR", "1")
			store := accounts.DefaultCodexStore()
			auth := testCodexAuth("alice@example.com", "acct_active")
			if err := store.SaveStored(accounts.StoredCodexAccount{
				Email: "alice@example.com", AddedAt: time.Now().UTC().Format(time.RFC3339), Auth: auth,
			}); err != nil {
				t.Fatal(err)
			}
			if err := accounts.WriteActiveCodexAuth(auth); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) string {
				t.Helper()
				var out bytes.Buffer
				runner := srRunner{
					program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out,
					kimi: fakeKimiUsageStore{}, grok: &fakeGrokStore{},
					client: &http.Client{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) {
						return usageResponseWindows(tc.primary, tc.second), nil
					})},
				}
				if err := runner.run(context.Background(), args); err != nil {
					t.Fatalf("sr %v: %v\n%s", args, err, out.String())
				}
				return out.String()
			}

			for _, args := range [][]string{nil, {"status"}} {
				text := run(args...)
				row := tableRowNaming(t, text, "alice@example.com")
				if !strings.Contains(row, tc.cell) || strings.Contains(row, "not serving") {
					t.Errorf("sr %v: alice's row = %q, want %q and not \"not serving\":\n%s", args, row, tc.cell, text)
				}
			}
			text := run("status")
			if want := "  alice@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add alice@example.com\n"; !strings.Contains(text, want) {
				t.Errorf("sr status no longer says alice does not serve, want %q:\n%s", want, text)
			}
		})
	}
}

// tableRowNaming is the table row that names account, numbered (bare sr) or
// not (sr status).
func tableRowNaming(t *testing.T, text, account string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && (fields[0] == account || fields[1] == account) {
			return line
		}
	}
	t.Fatalf("no table row for %s:\n%s", account, text)
	return ""
}

// On a machine holding remote.key, a server's API-key row is repaired on
// that server, as its OAuth and Claude rows are: the footnote says so
// (PATCHES §136). It named add-key with no place, a command that adds the
// key to this machine. A machine without remote.key names no server
// (PATCHES §17).
func TestServerAPIKeyFootnoteSaysOnThatServer(t *testing.T) {
	t.Setenv("COLUMNS", "200")
	statuses := []remoteServerUsageStatus{
		{ID: "apikey:team", Email: "apikey:team", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey,
			Error: "usage fetch failed: 401 Unauthorized"},
		{ID: "kimi:team", Email: "kimi:team", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey,
			Error: "usage fetch failed: 401 Unauthorized"},
	}
	footnotes := func(t *testing.T) string {
		t.Helper()
		var out bytes.Buffer
		displayUsageRows(&out, "cx", usageRowsFromServerUsageStatuses(statuses), false)
		return out.String()
	}

	t.Run("keyed machine", func(t *testing.T) {
		unlockRemoteGateForTest(t)
		text := footnotes(t)
		for _, want := range []string{
			"team (api key) [codex]: usage fetch failed: 401 Unauthorized (re-add on that server with: cx add-key)",
			"(re-add on that server with: cx add-key --provider kimi)",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("footnotes are missing %q:\n%s", want, text)
			}
		}
	})
	t.Run("keyless machine", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
		resetRemoteGateCache()
		t.Cleanup(resetRemoteGateCache)
		text := footnotes(t)
		if strings.Contains(text, "server") || !strings.Contains(text, "(re-add with: cx add-key)") ||
			!strings.Contains(text, "(re-add with: cx add-key --provider kimi)") {
			t.Fatalf("keyless footnotes:\n%s", text)
		}
	})
}

// A not-serving line names its account exactly as the account's table row
// and sr status --json do, by the login email (PATCHES §87, §136). The line
// used DisplayName, which prefers an explicit label and gives an
// owner-keyed record with no plan claim a "[workspace ...]" suffix the row
// does not show. The stored key (codex-owner-...) never prints.
func TestNotServingLineNamesTheAccountAsItsRowDoes(t *testing.T) {
	m := newCodexServingMachine(t)
	if err := m.store.SaveStored(accounts.StoredCodexAccount{
		Email: "gina@example.com", Label: "work", AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth: testCodexAuth("gina@example.com", "acct_gina"),
	}); err != nil {
		t.Fatal(err)
	}
	frank := saveOwnerKeyedCodexRecord(t, m.store, "frank@example.com", "acct_frank_workspace", "")
	if !strings.Contains(frank.DisplayName(), "[workspace") {
		t.Fatalf("fixture: frank's DisplayName %q has no workspace suffix, so the test cannot tell the names apart", frank.DisplayName())
	}
	lines := map[string]string{
		"gina@example.com":  "  gina@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add gina@example.com\n",
		"frank@example.com": "  frank@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: sr codex add frank@example.com\n",
	}

	text := m.run(t, "sr", "status")
	for account, line := range lines {
		if row := tableRowNaming(t, text, account); !strings.Contains(row, "not serving") {
			t.Errorf("%s's row does not say not serving: %q", account, row)
		}
		if !strings.Contains(text, line) {
			t.Errorf("sr status is missing %q:\n%s", line, text)
		}
	}
	if strings.Contains(text, "work does not serve") || strings.Contains(text, "[workspace") || strings.Contains(text, frank.Email) {
		t.Errorf("sr status names an account other than as its row does:\n%s", text)
	}

	var status srStatusJSON
	if err := json.Unmarshal([]byte(m.run(t, "sr", "status", "--json")), &status); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{}
	for _, account := range status.Providers["codex"].Accounts {
		labels[account.ID] = account.Label
	}
	if labels["gina@example.com"] != "gina@example.com" || labels[frank.Email] != "frank@example.com" {
		t.Errorf("sr status --json labels = %v, want the login emails the lines print", labels)
	}

	one := m.run(t, "sr", "frank@example.com")
	if !strings.Contains(one, lines["frank@example.com"]) || strings.Contains(one, frank.Email) || strings.Contains(one, "[workspace") {
		t.Errorf("sr frank@example.com:\n%s", one)
	}

	var out bytes.Buffer
	runner := srRunner{program: "sr", store: m.store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.codexAccount(context.Background(), []string{"isolation-check"}); !errors.Is(err, errCodexIsolationCheckFailed) {
		t.Fatalf("isolation-check: %v\n%s", err, out.String())
	}
	for _, line := range lines {
		if !strings.Contains(out.String(), line) {
			t.Errorf("isolation-check is missing %q:\n%s", line, out.String())
		}
	}
	if strings.Contains(out.String(), frank.Email) || strings.Contains(out.String(), "[workspace") || strings.Contains(out.String(), "work does not serve") {
		t.Errorf("isolation-check names an account other than as sr status does:\n%s", out.String())
	}
}

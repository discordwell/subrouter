package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

// askFirst runs `sr claude first` on a machine whose daemon has the account held,
// and answers with status and entry.
func askFirst(t *testing.T, status int, entry proxy.BudgetedEntry, args ...string) (out string, exit int, asked []proxy.FirstRequest) {
	t.Helper()
	daemon := &resetDaemonFake{t: t, statuses: []proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "held", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}, Windows: claudeWindows(0, 90)}}}
	store := resetMachine(t, daemon)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != proxy.FirstPath {
			daemon.handler()(w, r)
			return
		}
		var request proxy.FirstRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if asked = append(asked, request); status != http.StatusOK {
			http.Error(w, "it is for pinned chats only", status)
			return
		}
		_ = json.NewEncoder(w).Encode(entry)
	}))
	t.Cleanup(server.Close)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL+"/v1")
	out, err := runReset(t, store, strings.NewReader(""), append([]string{"claude", "first"}, args...)...)
	if err != nil {
		var said strings.Builder
		exit = commandExit(&said, "sr", err)
		out += said.String()
	}
	return out, exit, asked
}

// An account that takes no chats now is a no (3), one that the daemon refuses is
// 2, and so is a wish that sr cannot read, which reaches no daemon. The story
// somebody-puts-an-account-first shows what it says.
func TestFirstSaysWhatIsOn(t *testing.T) {
	entry := proxy.BudgetedEntry{ID: "held", TakesChats: true, First: &proxy.First{Until: time.Date(2030, 1, 5, 23, 0, 0, 0, time.Local)}}
	none := entry
	none.TakesChats, none.Why = false, "its login is refused"
	for _, tc := range []struct {
		status int
		entry  proxy.BudgetedEntry
		args   []string
		exit   int
		asked  int
	}{
		{http.StatusOK, entry, []string{"held"}, 0, 1},
		{http.StatusOK, none, []string{"--until", "3h", "held"}, 3, 1},
		{http.StatusOK, proxy.BudgetedEntry{ID: "held"}, []string{"held", "--off"}, 0, 1},
		{http.StatusConflict, entry, []string{"held"}, 2, 1},
		{http.StatusNotFound, entry, []string{"held"}, 1, 1}, // an older daemon
		{http.StatusOK, entry, []string{"held", "--until", "soon"}, 2, 0},
		{http.StatusOK, entry, []string{"--off"}, 2, 0},
		{http.StatusOK, entry, []string{"held", "other"}, 2, 0},
		{http.StatusOK, entry, []string{"--untill"}, 2, 0},
	} {
		if out, exit, asked := askFirst(t, tc.status, tc.entry, tc.args...); exit != tc.exit || len(asked) != tc.asked {
			t.Errorf("%d to %v: exit %d, want %d, asked %+v\n%s", tc.status, tc.args, exit, tc.exit, asked, out)
		}
	}
}

func TestWhenAWishEnds(t *testing.T) {
	now := time.Date(2026, 1, 5, 20, 0, 0, 0, time.Local)
	for words, want := range map[string]time.Time{"roll": {}, "empty": {}, "3h": now.Add(3 * time.Hour), "21:30": now.Add(90 * time.Minute),
		"18:00": now.Add(22 * time.Hour), "2026-01-07 20:00": now.Add(48 * time.Hour)} {
		if got, empty, err := firstUntil(words, now); err != nil || !got.Equal(want) || empty != (words == "empty") {
			t.Errorf("%s: %v, %v, %v", words, got, empty, err)
		}
	}
	for _, words := range []string{"", "soon", "-3h", "25:00", "2026-13-01 10:00"} {
		if got, _, err := firstUntil(words, now); err == nil {
			t.Errorf("%q is %v", words, got)
		}
	}
}

// The table of sr status and its JSON say who comes first, as the command does.
func TestEveryPageSaysWhoIsFirst(t *testing.T) {
	row := boxAccounts()[0]
	row.ID, row.First = "chip-4", &proxy.First{Until: time.Date(2030, 1, 5, 23, 0, 0, 0, time.Local), By: "laptop"}
	row.Normalized.NewSession = &selectacct.NewSessionVerdict{Eligible: true, Reason: selectacct.VerdictEligible, LiveSessions: 5, AllowedSessions: 64}
	rows := usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{row})
	var out strings.Builder
	displayUsageRows(&out, "sr", rows, false)
	printRowNotes(&out, "sr", rows)
	if got := out.String(); !strings.Contains(got, "first 5/64") || !strings.Contains(got, "chip-4 comes first for new Claude chats until 2030-01-05 23:00") {
		t.Errorf("the table:\n%s", got)
	}
	rows[0].budget = &proxy.BudgetedEntry{First: row.First}
	if got := srStatusAccountFromRow(rows[0], time.Now()).First; got != row.First {
		t.Errorf("the JSON: %+v", got)
	}
}

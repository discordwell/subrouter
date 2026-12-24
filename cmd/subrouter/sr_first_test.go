package main

import (
	"context"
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
	daemon := &resetDaemonFake{t: t, statuses: []remoteServerUsageStatus{{ID: "held", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Windows: claudeWindows(0, 90)}}}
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

// The command says what is on, until when, who asked and how to take it back. That
// the account takes no chats now is a no.
func TestFirstSaysWhatIsOn(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", oneChat)
	until := time.Date(2030, 1, 5, 23, 0, 0, 0, time.Local)
	entry := proxy.BudgetedEntry{ID: "held", Sessions: 5, Most: 64, TakesChats: true, First: &proxy.First{Until: until, By: "laptop, chat 5f3c1a20"}}
	out, exit, asked := askFirst(t, http.StatusOK, entry, "held")
	want := "held comes first for new Claude chats until 2030-01-05 23:00. Asked by laptop, chat 5f3c1a20. To take it back: sr claude first held --off\n" +
		"5 chats run there, and it takes up to 64 now. Running chats stay where they are.\n"
	if out != want || exit != 0 || len(asked) != 1 || asked[0].Account != "held" || !asked[0].Until.IsZero() || !strings.HasSuffix(asked[0].By, ", chat 5f3c1a20") {
		t.Errorf("exit %d, asked %+v\n%s", exit, asked, out)
	}
	entry.TakesChats, entry.Why = false, "first, but takes none now: its login is refused"
	if out, exit, _ := askFirst(t, http.StatusOK, entry, "--until", "3h", "held"); exit != 3 || !strings.Contains(out, "New chats go elsewhere for now: first, but takes none now: its login is refused\n") {
		t.Errorf("an account that takes none: exit %d\n%s", exit, out)
	}
	if out, exit, asked := askFirst(t, http.StatusOK, proxy.BudgetedEntry{ID: "held", Sessions: 5}, "held", "--off"); exit != 0 || !asked[0].Off || !strings.HasPrefix(out, "held (") {
		t.Errorf("taken back: exit %d\n%s", exit, out)
	}
	if out, exit, _ := askFirst(t, http.StatusConflict, entry, "held"); exit != 2 || !strings.Contains(out, "is as it was: it is for pinned chats only") {
		t.Errorf("an account for pinned chats: exit %d\n%s", exit, out)
	}
	if out, exit, _ := askFirst(t, http.StatusNotFound, entry, "held"); exit != 1 || !strings.Contains(out, "deploy this build there first") {
		t.Errorf("an older daemon: exit %d\n%s", exit, out)
	}
	for _, args := range [][]string{{"held", "--until", "soon"}, {"--off"}, {"held", "other"}, {"--untill"}} {
		if out, exit, asked := askFirst(t, http.StatusOK, entry, args...); exit != 2 || len(asked) != 0 {
			t.Errorf("%v: exit %d, asked %v\n%s", args, exit, asked, out)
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

// Without a name the command lists what is on, on any machine, and the tables of
// sr status say it too.
func TestEveryPageSaysWhoIsFirst(t *testing.T) {
	was := fetchBudget
	t.Cleanup(func() { fetchBudget = was })
	wish := &proxy.First{Until: time.Date(2030, 1, 5, 23, 0, 0, 0, time.Local), Empty: true, By: "laptop"}
	report := proxy.BudgetReport{Judged: true, Accounts: []proxy.BudgetedEntry{{Pool: "box", Provider: accounts.ProviderClaude, ID: "chip-4", First: wish},
		{Pool: "local", Provider: accounts.ProviderClaude, ID: "chip-1"}, {Pool: "local", Provider: accounts.ProviderCodex, ID: "codex-1", First: wish}}}
	fetchBudget = func(srRunner, context.Context) (proxy.BudgetReport, bool, error) { return report, true, nil }
	const says = "chip-4 comes first for new Claude chats until 2030-01-05 23:00 or until it is empty. Asked by laptop. To take it back: sr claude first chip-4 --off\n"
	list := func() string {
		var out strings.Builder
		if err := (srRunner{out: &out, errOut: &out}).claudeFirst(t.Context(), nil); err != nil {
			t.Error(err)
		}
		return out.String()
	}
	if got := list(); got != says {
		t.Errorf("the list:\n%s", got)
	}
	report.Accounts = report.Accounts[1:]
	if got := list(); got != "No Claude account is put first.\n" {
		t.Errorf("an empty list:\n%s", got)
	}
	row := boxAccounts()[0]
	row.ID, row.First = "chip-4", wish
	row.Normalized.NewSession = &selectacct.NewSessionVerdict{Eligible: true, Reason: selectacct.VerdictEligible, LiveSessions: 5, AllowedSessions: 64}
	var out strings.Builder
	rows := usageRowsFromServerUsageStatuses([]remoteServerUsageStatus{row})
	displayUsageRows(&out, "sr", rows, false)
	printRowNotes(&out, "sr", rows)
	if got := out.String(); !strings.Contains(got, "first 5/64") || !strings.Contains(got, says) {
		t.Errorf("the table:\n%s", got)
	}
	rows[0].budget = &proxy.BudgetedEntry{First: wish}
	if got := srStatusAccountFromRow(rows[0], time.Now()).First; got != wish {
		t.Errorf("the JSON: %+v", got)
	}
	rows[0].verdict.Eligible = false
	if _, cell := usageRowStatus(rows[0]); strings.HasPrefix(cell.Text, "first") {
		t.Errorf("an account that takes no chats: %q", cell.Text)
	}
}

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// statusRows is what usage-status says of each account.
func statusRows(t *testing.T, server Server) map[string]AccountUsageStatus {
	t.Helper()
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, loopbackAdminRequest(http.MethodGet, "/_subrouter/usage-status", nil))
	var rows []AccountUsageStatus
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatalf("usage-status = %d %s", w.Code, w.Body)
	}
	byID := map[string]AccountUsageStatus{}
	for _, row := range rows {
		byID[row.ID] = row
	}
	return byID
}

func saysItsLimits(w http.ResponseWriter, fiveHours string) {
	h := w.Header()
	for window, used := range map[string]string{"5h": fiveHours, "7d": "0.2"} {
		h.Set("Anthropic-Ratelimit-Unified-"+window+"-Utilization", used)
		h.Set("Anthropic-Ratelimit-Unified-"+window+"-Status", "allowed")
		h.Set("Anthropic-Ratelimit-Unified-"+window+"-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	}
}

// An answer brings the limits of its account and of no other. While no reading of all stands, as after a login came in, it must not
// pass for one: a page of one row told the other boxes that every other account was gone. Nor does it write to the disk each time.
func TestAnAnswerIsNoReadingOfAllAccounts(t *testing.T) {
	server, _, upstream, _ := e2eMeasuredServer(t, map[string]string{"ann": weekOf(40, 30*time.Hour), "bee": weekOf(10, 100*time.Hour)})
	upstream.setAnswer(func(_ string, w http.ResponseWriter) bool { saysItsLimits(w, "0.5"); return false })
	e2eMeasure(t, server)
	page := usageStatusSnapshotPath(server.AccountRef.store)
	if err := os.Remove(page); err != nil {
		t.Fatal(err)
	}
	answers := func() {
		if got := e2eTurn(t, server.Handler(), "chat", nil); got.Status != http.StatusOK {
			t.Fatalf("a turn is answered %d", got.Status)
		}
	}
	answers()
	if _, err := os.Stat(page); !os.IsNotExist(err) {
		t.Errorf("an answer wrote the page to the disk: %v", err)
	}
	server.AccountRef.InvalidateUsageStatusCache()
	answers()
	if rows := statusRows(t, server); len(rows) != 2 || !rows["ann"].AuthValid || !rows["bee"].AuthValid {
		t.Errorf("the page has %+v, want both accounts", rows)
	}
}

// The limits in an answer are from when its question went out. An account that refused another chat meanwhile is still shut: the
// answer opened it once, and routing went straight back to it.
func TestAnAnswerOlderThanARefusalOpensNothing(t *testing.T) {
	server, store, upstream, _ := e2eMeasuredServer(t, map[string]string{"ann": weekOf(40, 30*time.Hour), "bee": weekOf(10, 100*time.Hour)})
	e2eMeasure(t, server)
	for _, chat := range []string{"slow", "refused"} {
		if _, err := store.Put("claude", chat, "ann", ""); err != nil {
			t.Fatal(err)
		}
	}
	handler, asked, refused := server.Handler(), make(chan struct{}), make(chan struct{})
	first := true
	upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		switch {
		case account != "ann":
			return false
		case first:
			first = false
			close(asked)
			<-refused
			saysItsLimits(w, "0.3")
			return false
		}
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
		e2eRejected(w)
		return true
	})
	slow := make(chan e2eResult, 1)
	go func() { slow <- e2eTurn(t, handler, "slow", nil) }()
	<-asked
	if got := e2eTurn(t, handler, "refused", nil); got.ServedBy != "bee" {
		t.Errorf("the refused turn is served by %q (%d)", got.ServedBy, got.Status)
	}
	close(refused)
	if got := <-slow; got.ServedBy != "ann" {
		t.Errorf("the slow turn is served by %q (%d)", got.ServedBy, got.Status)
	}
	if ann := statusRows(t, server)["ann"].Normalized; ann == nil || ann.Usable || ann.NewSession.Reason != selectacct.VerdictExhausted {
		t.Errorf("after both the account that refused is published as %+v", ann)
	}
}

// The account that a bare claude starts on is marked, and when it cannot serve the best one that can: not one whose login is refused,
// nor one whose five hours are spent.
func TestTheActiveAccountIsOneThatCanServe(t *testing.T) {
	now := time.Now()
	server, _, _ := claudeUsageBox(t, map[string]string{
		"dead":   claudeUsageJSON(now, 0, 3*time.Hour, 0, 100*time.Hour, ""),
		"full":   claudeUsageJSON(now, 100, 3*time.Hour, 10, 100*time.Hour, ""),
		"usable": claudeUsageJSON(now, 30, 3*time.Hour, 20, 100*time.Hour, ""),
	}, map[string]bool{"dead": true})
	if err := server.AccountRef.claudeStore.SetActiveProfile("dead"); err != nil {
		t.Fatal(err)
	}
	for id, row := range statusRows(t, server) {
		if row.Active != (id == "usable") {
			t.Errorf("%s: active %v, %s", id, row.Active, row.Error)
		}
	}
}

// What another box, the laptop and scripts read of an account is subrouter's own view and not the provider's windows: a reader that
// looked for "7d" took five untouched Codex accounts for spent. The week of Fable stands apart, an account that nobody has measured
// has no such block, and one whose login is refused takes no chat, whatever its last score was. A reading that was cut short refuses
// nobody.
func TestWhatIsPublishedOfAnAccount(t *testing.T) {
	now := time.Now()
	window := func(name, feature string, used float64, seconds int64) selectacct.LimitWindow {
		return selectacct.LimitWindow{Name: name, Feature: feature, UsedPercent: used, LimitWindowSeconds: seconds, ResetAfterSeconds: 8667}
	}
	claude := selectacct.ScoreFromLimitWindowsAt("claude", 0, []selectacct.LimitWindow{window("5h", "", 0, 18000), window("7d", "", 10, 604800),
		window("oauth-apps-weekly", "claude-fable", 100, 604800)}, now)
	claude.Provider, claude.Fresh = accounts.ProviderClaude, true
	codex := selectacct.Score{AccountID: "codex", Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1, Fresh: true}
	server := Server{Scheduler: selectacct.NewScheduler([]selectacct.Score{claude, codex})}
	publishes := func(id string, provider accounts.Provider, change func(*AccountUsageStatus)) *NormalizedUsage {
		row := AccountUsageStatus{AccountStatus: AccountStatus{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true}}
		if change != nil {
			change(&row)
		}
		return server.withNewSessionVerdicts(server.withNormalizedUsage([]AccountUsageStatus{row}))[0].Normalized
	}
	if got := publishes("codex", accounts.ProviderCodex, nil); got == nil || got.Headroom != 1 || !got.Usable {
		t.Errorf("an untouched Codex account: %+v", got)
	}
	if got := publishes("claude", accounts.ProviderClaude, nil); got == nil || !got.Usable || got.Pools["claudefable"] == nil || got.Pools["claudefable"].Usable {
		t.Errorf("an account whose week of Fable is spent: %+v", got)
	}
	if got := publishes("nobody has measured it", accounts.ProviderCodex, nil); got != nil {
		t.Errorf("an account that nobody has measured: %+v", got)
	}
	if got := publishes("codex", accounts.ProviderCodex, func(s *AccountUsageStatus) { s.AuthMode = accounts.AuthModeAPIKey }); got != nil && got.NewSession != nil {
		t.Errorf("an API key, which no other machine may choose: %+v", got)
	}
	for name, c := range map[string]struct {
		change func(*AccountUsageStatus)
		takes  bool
	}{
		"its login is refused":     {func(s *AccountUsageStatus) { s.AuthValid, s.Error = false, `{"error":"invalid_grant"}` }, false},
		"nobody came to look":      {func(s *AccountUsageStatus) { s.AuthValid, s.AuthChecked, s.SweepCut = false, false, true }, true},
		"the look ran out of time": {func(s *AccountUsageStatus) { s.AuthValid, s.Error = false, "context deadline exceeded" }, true},
	} {
		got := publishes("codex", accounts.ProviderCodex, c.change)
		if got == nil || got.NewSession == nil || got.NewSession.Eligible != c.takes || got.NewSession.Evicted == c.takes {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

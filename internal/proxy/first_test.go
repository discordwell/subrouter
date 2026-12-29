package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// weekOf is an account by its week alone: its five hours are full.
func weekOf(used float64, rollsIn time.Duration) string {
	return e2eUsage(time.Now(), 0, 4*time.Hour, used, rollsIn)
}

// putFirst asks a daemon to put an account first, with the credential given.
func putFirst(t *testing.T, s Server, token string, request FirstRequest) (entry BudgetedEntry, status int, said string) {
	t.Helper()
	if request.Provider == "" {
		request.Provider = accounts.ProviderClaude
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, FirstPath, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	_ = json.Unmarshal(w.Body.Bytes(), &entry)
	return entry, w.Code, strings.TrimSpace(w.Body.String())
}

// The owner, 2026-12-23: a wish lasts to the roll of the week, to a time, or until
// the week is spent, and then the account is one of the pool again, also when it has
// a new week. An update does not end it.
func TestAWishEndsByItself(t *testing.T) {
	usage := map[string]string{"ann": weekOf(40, 30*time.Hour), "bee": weekOf(10, 100*time.Hour)}
	s, _, _, _ := e2eMeasuredServer(t, usage)
	s.AutoResetStateDir = t.TempDir()
	e2eMeasure(t, s)
	now := time.Now()
	on := func(in time.Duration) bool { _, ok := s.firsts(now.Add(in))["claude\x00ann"]; return ok }
	entry, _, said := putFirst(t, s, "admin", FirstRequest{Account: "ann", By: "laptop\x1b[2J"})
	if entry.First == nil || entry.First.By != "laptop[2J" || !on(29*time.Hour) || on(31*time.Hour) {
		t.Errorf("to the end of the week: %+v: %s", entry.First, said)
	}
	if _, err := os.Stat(filepath.Join(s.AutoResetStateDir, "first.json")); err != nil {
		t.Errorf("the wish is not where the next build looks for it: %v", err)
	}
	if putFirst(t, s, "admin", FirstRequest{Account: "ann", Until: now.Add(3 * time.Hour)}); !on(2*time.Hour) || on(4*time.Hour) {
		t.Error("it does not end at the time that was asked for")
	}
	if putFirst(t, s, "admin", FirstRequest{Account: "ann", Off: true}); on(0) {
		t.Error("it is on after it was taken back")
	}
	if putFirst(t, s, "admin", FirstRequest{Account: "ann", Empty: true}); !on(0) {
		t.Error("it is not on until the week is spent")
	}
	for _, used := range []float64{100, 0} {
		usage["ann"] = weekOf(used, 160*time.Hour)
		s.AccountRef.InvalidateUsageStatusCache()
		s.AccountRef.InvalidateUsageWindowsCache()
		e2eMeasure(t, s)
		for _, entry := range s.ownBudgets(time.Now()) {
			if entry.First != nil {
				t.Errorf("with %.0f%% used, %s is still first", used, entry.ID)
			}
		}
	}
}

func TestAWishThatCannotBe(t *testing.T) {
	s, _, _, _ := e2eMeasuredServer(t, map[string]string{"ann": weekOf(40, 30*time.Hour), "kept": weekOf(0, 30*time.Hour)})
	s.AutoResetStateDir = t.TempDir()
	s.AccountRef.SetPinOnlyAccounts([]string{"kept"})
	e2eMeasure(t, s)
	for name, c := range map[string]struct {
		token   string
		request FirstRequest
		status  int
		says    string
	}{
		"nobody has it":         {"admin", FirstRequest{Account: "cat"}, http.StatusConflict, "no such account"},
		"for pinned chats only": {"admin", FirstRequest{Account: "kept"}, http.StatusConflict, "pinned chats only"},
		"for more than a week":  {"admin", FirstRequest{Account: "ann", Until: time.Now().Add(8 * 24 * time.Hour)}, http.StatusConflict, "within a week"},
		"in the past":           {"admin", FirstRequest{Account: "ann", Until: time.Now().Add(-time.Hour)}, http.StatusConflict, "within a week"},
		"by somebody else":      {"not-admin", FirstRequest{Account: "ann"}, http.StatusUnauthorized, ""},
	} {
		if _, status, said := putFirst(t, s, c.token, c.request); status != c.status || !strings.Contains(said, c.says) {
			t.Errorf("%s: status %d, %s", name, status, said)
		}
	}
	if len(s.firsts(time.Now())) != 0 {
		t.Error("a refused wish is on")
	}
}

package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// A wish lasts to the roll of the week, to a time, or until the week is spent, and
// then the account is one of the pool again, also when it has a new week.
func TestAWishEndsByItself(t *testing.T) {
	usage := map[string]string{"ann": weekOf(40, 30*time.Hour), "bee": weekOf(10, 100*time.Hour)}
	s, _, _, _ := e2eMeasuredServer(t, usage)
	s.AutoResetStateDir = t.TempDir()
	e2eMeasure(t, s)
	now := time.Now()
	entry, status, said := putFirst(t, s, "admin", FirstRequest{Account: "ann", By: "laptop\x1b[2J, chat 5f3c1a20"})
	if status != http.StatusOK || entry.First == nil || entry.First.Until.Sub(now).Round(time.Hour) != 30*time.Hour || entry.First.By != "laptop[2J, chat 5f3c1a20" ||
		!entry.TakesChats || !strings.HasPrefix(entry.Why, "somebody put it first, and it loses 60% of a week") || entry.Most != 15 { // its five hours still limit it
		t.Fatalf("status %d, %+v: %s", status, entry, said)
	}
	on := func(at time.Time) bool { _, ok := s.firsts(at)["claude\x00ann"]; return ok }
	if !on(now.Add(29*time.Hour)) || on(now.Add(31*time.Hour)) {
		t.Error("it does not end with the week")
	}
	if entry, _, _ = putFirst(t, s, "admin", FirstRequest{Account: "ann", Until: now.Add(3 * time.Hour)}); entry.First == nil || on(now.Add(4*time.Hour)) || !on(now.Add(2*time.Hour)) {
		t.Errorf("a time of its own: %+v", entry.First)
	}
	if entry, _, _ = putFirst(t, s, "admin", FirstRequest{Account: "ann", Off: true}); entry.First != nil || on(now) {
		t.Errorf("taken back: %+v", entry.First)
	}
	if entry, _, _ = putFirst(t, s, "admin", FirstRequest{Account: "ann", Empty: true}); entry.First == nil || !entry.First.Empty {
		t.Errorf("until it is empty: %+v", entry.First)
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

// The wish is kept by the box that has the account, and the laptop goes by it. A
// first account that takes no chats says so, and the next one takes them.
func TestAnotherMachineGoesByTheWish(t *testing.T) {
	SetBudgetRouting(true)
	t.Cleanup(func() { SetBudgetRouting(false) })
	usage := map[string]string{"bee": weekOf(40, 160*time.Hour), "bob": weekOf(0, 20*time.Hour)}
	p := newPair(t, map[string]string{"ann": weekOf(0, 10*time.Hour)}, usage, nil, nil)
	next := func(step, id, want string) {
		t.Helper()
		p.measure(t)
		if got := p.claude(t, p.a.front.URL, id, nil); got.status != http.StatusOK || p.provider.last(t).Token != "tok-"+want {
			t.Errorf("%s: status %d on %s, want %s", step, got.status, p.provider.last(t).Token, want)
		}
	}
	next("nobody asked", "s1", "ann")
	if _, status, said := putFirst(t, p.b.server, "admin", FirstRequest{Account: "bee"}); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, said)
	}
	next("bee is first", "s2", "bee")
	next("a running chat stays", "s1", "ann")
	usage["bee"] = weekOf(100, 160*time.Hour)
	p.b.server.AccountRef.InvalidateUsageStatusCache()
	p.b.server.AccountRef.InvalidateUsageWindowsCache()
	next("bee is empty", "s3", "ann")
	for _, entry := range p.b.server.ownBudgets(time.Now()) {
		if entry.ID == "bee" && (entry.First == nil || entry.TakesChats || !strings.HasPrefix(entry.Why, "first, but takes none now: empty, rolls in ")) {
			t.Errorf("the box says of bee: %+v", entry)
		}
	}
}

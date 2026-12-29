package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §146.3: daemons that place new sessions on budget, end to end.

// twoWeeks are accounts the rules and the model order differently: a has more
// to spend for each hour it has left, and b loses its week first.
func twoWeeks(now time.Time) map[string]string {
	return map[string]string{
		"a": e2eUsage(now, 5, 3*time.Hour, 5, 60*time.Hour),
		"b": e2eUsage(now, 5, 3*time.Hour, 70, 40*time.Hour),
	}
}

// A chat stays on its account until that cannot serve it. Then it goes on where
// a new chat would go, to b, which loses its week first. The rules say a.
func TestAChatGoesOnWhereBudgetIsLostFirst(t *testing.T) {
	for name, stop := range map[string]func(*Server, *e2eUpstream){
		"its account has run out": func(_ *Server, upstream *e2eUpstream) {
			upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
				if account == "first" {
					e2eRejected(w)
				}
				return account == "first"
			})
		},
		"its account's login has ended": func(server *Server, _ *e2eUpstream) {
			server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) {
				if account.ID == "first" {
					return account, errors.New("invalid_grant")
				}
				return account, nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			usage := twoWeeks(time.Now())
			usage["first"] = e2eUsage(time.Now(), 5, 3*time.Hour, 70, 10*time.Hour)
			server, _, upstream, _ := e2eMeasuredServer(t, usage)
			e2eMeasure(t, server)
			for turn, want := range []string{"first", "first", "b", "b"} {
				if turn == 2 {
					stop(&server, upstream)
				}
				if got := e2eTurn(t, server.Handler(), "chat", nil); got.Status != http.StatusOK || got.ServedBy != want {
					t.Errorf("turn %d: %d from %q, want %s", turn+1, got.Status, got.ServedBy, want)
				}
			}
		})
	}
}

// Eight chats lose their account at one instant. s1 has 20% of a week for ten
// hours, which three chats spend, and s2 has room for the others.
func TestTheChatsOfASpentAccountGoWhereEachHasRoom(t *testing.T) {
	const chats = 8
	usage := burstUsage(time.Now())
	usage["burn"] = e2eUsage(time.Now(), 5, 3*time.Hour, 70, 5*time.Hour)
	usage["s1"] = e2eUsage(time.Now(), 5, 3*time.Hour, 80, 10*time.Hour)
	server, _, upstream, _ := e2eMeasuredServer(t, usage)
	e2eMeasure(t, server)
	front := newProxyTestServer(t, server.Handler())
	for i := range chats {
		if got, err := e2eDo(front.URL, "s"+strconv.Itoa(i), nil); err != nil || got.ServedBy != "burn" {
			t.Fatalf("calibration: chat %d began on %q (%v), want burn", i, got.ServedBy, err)
		}
	}
	var moved atomic.Int32
	allMoved := make(chan struct{})
	upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		if account == "burn" {
			e2eRejected(w)
			return true
		}
		if moved.Add(1) == chats {
			close(allMoved)
		}
		select {
		case <-allMoved:
		case <-time.After(5 * time.Second):
		}
		return false
	})
	served := startBurst(front.URL, "s", chats).served(t)
	if want := map[string]int{"s1": 3, "s2": 5}; !maps.Equal(served, want) {
		t.Errorf("they went on on %v, want %v", served, want)
	}
}

// The first new session after a restart, before any usage has been read again
// and with no measured pace, goes where it would have gone before it.
func TestTheFirstSessionAfterARestartIsPlacedAsBeforeIt(t *testing.T) {
	server, _, _, _ := e2eMeasuredServer(t, twoWeeks(time.Now()))
	e2eMeasure(t, server)
	if got := e2eTurn(t, server.Handler(), "before", nil); got.ServedBy != "b" {
		t.Fatalf("calibration: before the restart a session went to %s, want b", got.ServedBy)
	}
	ref, err := OpenAccountRef(server.AccountRef.store, server.AccountRef.claudeStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	server.AccountRef, server.ActiveSessions = ref, NewActiveSessions()
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server.ScoreAccounts = func(context.Context, []accounts.Account) ([]selectacct.Score, int) { return nil, 0 }
	server.RefreshAccountFn = func(_ context.Context, account accounts.Account) (accounts.Account, error) { return account, nil }
	if seeded := server.SeedScoresFromRestoredUsage(time.Now()); seeded != 2 {
		t.Fatalf("calibration: %d accounts seeded from disk, want 2", seeded)
	}
	if got := e2eTurn(t, server.Handler(), "after", nil); got.ServedBy != "b" {
		t.Errorf("after the restart a session went to %s, want b", got.ServedBy)
	}
}

// A new worker goes by the pages that the last one saved, and such a page says two things of an account past its week: that it is
// spent, and that it has credits. By the first alone it would be out until the week rolls, since nobody reads a spent account.
func TestAfterARestartAnAccountStillGoesOnWithItsCredits(t *testing.T) {
	const other = "other@example.com"
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 100, goesOn: true}, other: {used: 20}})
	ref, err := OpenAccountRef(f.server.AccountRef.store, f.server.AccountRef.claudeStore, f.server.AccountRef.client)
	if err != nil {
		t.Fatal(err)
	}
	f.server.AccountRef, f.server.SchedulerRef = ref, selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	f.server.ScoreAccounts = func(context.Context, []accounts.Account) ([]selectacct.Score, int) { return nil, 0 }
	if seeded := f.server.SeedScoresFromRestoredUsage(time.Now()); seeded != 2 {
		t.Fatalf("calibration: %d accounts seeded from disk, want 2", seeded)
	}
	f.set(heldCodex, func(a *codexClaimAccount) { a.used = 99 }) // the provider answers it, on credits
	f.set(other, func(a *codexClaimAccount) { a.used = 100 })
	front := httptest.NewServer(f.server.Handler())
	defer front.Close()
	if status, body := codexEgressPost(t, front.URL, "new"); status != http.StatusOK {
		t.Errorf("the plan of one account ran out, and the chat did not go on to the one with credits: %d %.200s", status, body)
	}
}

// Until 2026-12-28 the pool page went by a rule of its own: it refused an account that the router went on placing chats on,
// after sixty turns between two readings and with the last 4% of a Codex week.
func TestThePoolPageRefusesWhatTheRouterRefusesAndNothingElse(t *testing.T) {
	now := time.Now()
	claude := func(week float64, keeps float64, turns int) func(*testing.T) (Server, func() int) {
		return func(t *testing.T) (Server, func() int) {
			server, _, _, _ := e2eMeasuredServer(t, map[string]string{"a": e2eUsage(now, 1, 3*time.Hour, week, 60*time.Hour)})
			server.AccountReserves = keeping(map[string]float64{"a": keeps})
			e2eMeasure(t, server)
			for range turns {
				e2eTurn(t, server.Handler(), "busy", nil)
			}
			return server, func() int { return e2eTurn(t, server.Handler(), "new", nil).Status }
		}
	}
	for name, daemon := range map[string]func(*testing.T) (Server, func() int){
		"sixty turns since the last reading": claude(40, 0, 60),
		"all that is left is its owner's":    claude(95, 0.10, 0),
		"the last 4% of a Codex week": func(t *testing.T) (Server, func() int) {
			f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 96}})
			return f.server, func() int { status, _ := f.post("new"); return status }
		},
	} {
		t.Run(name, func(t *testing.T) {
			server, newChat := daemon(t)
			page := httptest.NewRecorder()
			server.Handler().ServeHTTP(page, loopbackAdminRequest(http.MethodGet, "/_subrouter/pool.json", nil))
			var board poolBoard
			if err := json.Unmarshal(page.Body.Bytes(), &board); err != nil || len(board.Rows) != 1 {
				t.Fatalf("%v %.300s", err, page.Body)
			}
			status := newChat()
			if row := board.Rows[0]; (row.State == poolStateOK) != (status == http.StatusOK) {
				t.Errorf("the page says %s (%s), and a new chat got %d", row.State, row.StateNote, status)
			}
		})
	}
}

// The owner, 2026-12-27, of a Codex account whose week is spent and that goes on with its credits: "I'm fine spending those!"
// Beside it stands one that takes no chat of the pool, and until 2026-12-28 that one was chosen and refused, and the chat got a 503.
func TestAnAccountThatTakesNoChatsHidesNoneThatGoesOnWithCredits(t *testing.T) {
	const other = "other@example.com"
	for name, set := range map[string]func(*Server){
		"kept by its owner":     func(s *Server) { s.AccountReserves = keeping(map[string]float64{other: 0.10}) },
		"for pinned chats only": func(s *Server) { s.AccountRef.SetPinOnlyAccounts([]string{other}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 100}, other: {used: 95}})
			set(&f.server)
			f.set(heldCodex, func(a *codexClaimAccount) { a.used = 99 }) // the provider answers it, on credits
			front := httptest.NewServer(f.server.Handler())
			defer front.Close()
			if status, body := codexEgressPost(t, front.URL, "new"); status != http.StatusOK {
				t.Errorf("the chat got %d: %.200s", status, body)
			}
		})
	}
}

package proxy

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §146.3: daemons that place new sessions on budget, end to end.

func rankOnBudget(t *testing.T) {
	t.Helper()
	SetBudgetRouting(true)
	t.Cleanup(func() { SetBudgetRouting(false) })
}

// twoWeeks are accounts the rules and the model order differently: a has more
// to spend for each hour it has left, and b loses its week first.
func twoWeeks(now time.Time) map[string]string {
	return map[string]string{
		"a": e2eUsage(now, 5, 3*time.Hour, 5, 60*time.Hour),
		"b": e2eUsage(now, 5, 3*time.Hour, 70, 40*time.Hour),
	}
}

func TestANewSessionGoesWhereBudgetIsLostFirstAndAWarmOneStays(t *testing.T) {
	server, _, _, logs := e2eMeasuredServer(t, twoWeeks(time.Now()))
	e2eMeasure(t, server)
	if got := e2eTurn(t, server.Handler(), "warm", nil); got.ServedBy != "a" {
		t.Fatalf("calibration: the rules served the first session on %s, want a", got.ServedBy)
	}
	rankOnBudget(t)
	if got := e2eTurn(t, server.Handler(), "warm", nil); got.ServedBy != "a" {
		t.Errorf("the warm session moved to %s", got.ServedBy)
	}
	if got := e2eTurn(t, server.Handler(), "new", nil); got.ServedBy != "b" {
		t.Errorf("a new session went to %s, and b loses its week first", got.ServedBy)
	}
	lines := e2eLogLines(logs, budgetPlacementMessage)
	if line := lines[len(lines)-1]; line["routed_by"] != "budget" || line["by_budget"] != "b" || line["by_rules"] != "a" {
		t.Errorf("the last placement is logged as %v", line)
	}
}

// Twenty sessions at one instant. Each account has 95% of a five-hour window,
// which lasts fourteen sessions. "burn" loses its week first, and then s1.
// Each placement counts at once, on the daemon's own accounts and on a box's, and
// the box refuses none.
func TestABurstTakesWhatEachAccountCanPayFor(t *testing.T) {
	rankOnBudget(t)
	want := map[string]int{"burn": 14, "s1": 6, "s2": 0, "s3": 0}
	t.Run("own accounts", func(t *testing.T) {
		server, _, upstream, _ := e2eMeasuredServer(t, burstUsage(time.Now()))
		server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
		e2eMeasure(t, server)
		release := holdUpstream(t, upstream)
		turns := startBurst(newProxyTestServer(t, server.Handler()).URL, "burst-", burstSize)
		live := awaitLive(t, server, burstSize, release)
		release()
		turns.served(t)
		if !maps.Equal(live, want) {
			t.Errorf("live %v, want %v", live, want)
		}
	})
	t.Run("a box's", func(t *testing.T) {
		box := newE2EBox(t, burstUsage(time.Now()))
		laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
		e2ePrime(t, laptop.server.RemotePool)
		release := holdUpstream(t, box.upstream)
		turns := startBurst(newProxyTestServer(t, laptop.server.Handler()).URL, "burst-", burstSize)
		live := awaitLive(t, box.server, burstSize, release)
		release()
		turns.served(t)
		for _, turn := range box.seen() {
			if turn.Refused != "" {
				t.Errorf("the box refused %s: %s", turn.Target, turn.Refused)
			}
		}
		if !maps.Equal(live, want) {
			t.Errorf("live %v, want %v", live, want)
		}
	})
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
			rankOnBudget(t)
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
	rankOnBudget(t)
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

// The owner, 2026-12-22: "The 2x priority is only for local system accounts ...
// all box accounts are considered the same." The box's account loses its week
// ten hours before the laptop's.
func TestAnAgentOnTheLaptopPrefersTheLaptopsAccount(t *testing.T) {
	rankOnBudget(t)
	now := time.Now()
	box := newE2EBox(t, map[string]string{"theirs": e2eUsage(now, 5, 3*time.Hour, 40, 90*time.Hour)})
	laptop := newE2ELaptop(t, map[string]string{"ours": e2eUsage(now, 5, 3*time.Hour, 50, 100*time.Hour)}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	for _, turn := range []struct{ from, chat, want string }{
		{"127.0.0.1:5000", "here", "ours"},
		{"203.0.113.4:5000", "elsewhere", "theirs"},
		{"127.0.0.1:5000", "elsewhere", "theirs"}, // It is warm there.
		{"127.0.0.1:5000", "here", "ours"},
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(e2eModelTurn))
		request.RemoteAddr = turn.from
		request.Header.Set("X-Subrouter-Agent", "claude")
		request.Header.Set("X-Subrouter-Session", turn.chat)
		answer := httptest.NewRecorder()
		laptop.server.Handler().ServeHTTP(answer, request)
		if want := `"served_by":"` + turn.want + `"`; !strings.Contains(answer.Body.String(), want) {
			t.Errorf("chat %s, from %s: %d %s, want %s", turn.chat, turn.from, answer.Code, answer.Body, turn.want)
		}
	}
}

// Seen live on 2026-12-21: for some minutes after a restart, or on a slow
// network, no usage body had come from the peer, and every new session went to
// the laptop's own account.
func TestWithThePeerUnreadTheLaptopsAccountTakesOnlyWhatItCanPayFor(t *testing.T) {
	const sessions = 12
	for _, c := range []struct {
		name     string
		onBudget bool
		ours     int
	}{
		{"by the rules", false, sessions},
		{"on budget", true, 1}, // 20% of a week, for 60 hours
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.onBudget {
				rankOnBudget(t)
			}
			now := time.Now()
			box := newE2EBox(t, map[string]string{"theirs": e2eUsage(now, 5, 3*time.Hour, 10, 90*time.Hour)})
			e2eMeasure(t, box.server)
			box.usageDelay = time.Minute
			laptop := newE2ELaptop(t, map[string]string{"ours": e2eUsage(now, 5, 3*time.Hour, 80, 60*time.Hour)}, box.newPool().WithName("box"))
			release := holdUpstream(t, laptop.upstream)
			releaseBox := holdUpstream(t, box.upstream)
			turns := startBurst(newProxyTestServer(t, laptop.server.Handler()).URL, "s", sessions)
			deadline := time.Now().Add(20 * time.Second)
			for liveOn(laptop.server, "ours")+liveOn(box.server, "theirs") < sessions && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			ours, theirs := liveOn(laptop.server, "ours"), liveOn(box.server, "theirs")
			release()
			releaseBox()
			turns.served(t)
			if ours != c.ours || theirs != sessions-c.ours {
				t.Errorf("%d sessions on the laptop's account and %d on the box's, want %d and %d", ours, theirs, c.ours, sessions-c.ours)
			}
		})
	}
}

// The first new session after a restart, before any usage has been read again
// and with no measured pace, goes where it would have gone before it.
func TestTheFirstSessionAfterARestartIsPlacedAsBeforeIt(t *testing.T) {
	rankOnBudget(t)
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

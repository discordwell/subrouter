package proxy

import (
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
)

// The provider answers "too many requests" while more than 35 sessions run. The
// account settles around that, and goes up again once the provider allows more.
func TestAnAccountSettlesWhereRefusalsBegin(t *testing.T) {
	const wanted, tick = 60, 5 * time.Second
	start := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	var caps sessionCaps
	running, serves := 0, 35
	play := func(from, to time.Duration) (lowest, highest int, mean float64) {
		lowest, n := wanted, 0
		for at := from; at < to; at += tick {
			now := start.Add(at)
			most := config.InForce().MostChats()
			if found, ok := caps.at(now)["a"]; ok {
				most = found
			}
			// A session ends every 20 seconds, and new ones come up to the cap.
			if at%(20*time.Second) == 0 && running > 0 {
				running--
			}
			running = max(running, min(wanted, most))
			if running > serves && at%(20*time.Second) == 0 {
				caps.refused("a", fmt.Sprint("s", at/tick), running, now)
			}
			lowest, highest, mean, n = min(lowest, running), max(highest, running), mean+float64(running), n+1
		}
		return lowest, highest, mean / float64(n)
	}
	play(0, 30*time.Minute)
	if lowest, highest, mean := play(30*time.Minute, 6*time.Hour); lowest < 24 || highest > 40 || mean < 28 || mean > 36 {
		t.Errorf("where 35 sessions are served, %d to %d ran, %.1f on average", lowest, highest, mean)
	}
	serves = wanted
	if _, highest, _ := play(6*time.Hour, 7*time.Hour+30*time.Minute); highest != wanted {
		t.Errorf("an hour and a half after the refusals ended %d sessions run, want %d", highest, wanted)
	}
}

func TestWhatLowersASessionCap(t *testing.T) {
	most := config.InForce().MostChats()
	type refusal struct {
		at      time.Duration
		session string
	}
	for _, c := range []struct {
		name     string
		running  int
		refusals []refusal
		want     int
	}{
		{"not one refusal", 50, []refusal{{0, "a"}}, most},
		{"not a burst", 50, []refusal{{0, "a"}, {2 * time.Second, "b"}, {4 * time.Second, "c"}, {9 * time.Second, "d"}}, most},
		{"not one turn's retries", 50, []refusal{{0, "a"}, {15 * time.Second, "a"}, {40 * time.Second, "a"}, {90 * time.Second, "a"}}, most},
		{"not three in half an hour", 50, []refusal{{0, "a"}, {10 * time.Minute, "b"}, {20 * time.Minute, "c"}}, most},
		{"three in a minute", 50, []refusal{{0, "a"}, {20 * time.Second, "b"}, {40 * time.Second, "c"}}, 37},
		{"no further before the sessions above it have ended", 50, []refusal{{0, "a"}, {20 * time.Second, "b"}, {40 * time.Second, "c"}, {60 * time.Second, "d"}, {80 * time.Second, "e"}, {100 * time.Second, "f"}}, 37},
		{"three on a quiet account", 2, []refusal{{0, "a"}, {20 * time.Second, "b"}, {40 * time.Second, "c"}}, config.InForce().ChatsPerAccount / 2},
	} {
		var caps sessionCaps
		start, now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), time.Time{}
		for _, r := range c.refusals {
			now = start.Add(r.at)
			caps.refused("a", r.session, c.running, now)
		}
		got, ok := caps.at(now)["a"]
		if !ok {
			got = most
		}
		if got != c.want {
			t.Errorf("%s with %d sessions running: the cap is %d, want %d", c.name, c.running, got, c.want)
		}
	}
}

// Through the gate itself: a throttle counts, a spent week does not, and each
// move is logged once and reaches the peers.
func TestTheGateFindsACapAndPublishesIt(t *testing.T) {
	box := newTargetBox(t)
	control := box.server.AccountRef.sharedAdmission()
	box.server.admission = control
	control.setLogger(box.server.Logger)
	control.setLimits(admissionLimits{Limit: config.InForce().MostChats(), Tune: admissionTune{On: true, Min: 4, Max: config.InForce().MostChats()}})
	key := admissionKeyFor(accounts.ProviderClaude, "roomy", "claude-opus")
	var leases []*admissionLease
	for i := range 40 {
		lease, ok := control.tryAcquire(key, admissionSessionKey{agent: "claude", session: fmt.Sprint("s", i)})
		if !ok {
			t.Fatalf("the gate held session %d", i)
		}
		leases = append(leases, lease)
	}
	published := func() int {
		row := AccountUsageStatus{}
		row.ID, row.Provider = "roomy", accounts.ProviderClaude
		return box.server.withSessionFigures([]AccountUsageStatus{row}, time.Now())[0].SessionCap
	}
	now := time.Now()
	spent := http.Header{"Anthropic-Ratelimit-Unified-Status": {"rejected"}}
	for i := range 4 {
		leases[i].observe(http.StatusTooManyRequests, spent, now.Add(time.Duration(i-10)*20*time.Second))
	}
	if got := published(); got <= config.InForce().MostChats() {
		t.Fatalf("a spent week set a cap of %d", got)
	}
	for i := range 5 {
		curl, ok := control.tryAcquire(key, admissionSessionKey{agent: "claude", session: fmt.Sprint("fallback:", i)})
		if !ok {
			t.Fatal("the gate held a request that names no session")
		}
		curl.observe(http.StatusTooManyRequests, http.Header{}, now.Add(time.Duration(i-10)*20*time.Second))
		curl.release()
	}
	if cap, limit := published(), bucketLimit(control, key); cap <= config.InForce().MostChats() || limit != config.InForce().MostChats() {
		t.Fatalf("requests that name no session set a cap of %d and the gate's limit to %d", cap, limit)
	}
	for i := range 3 {
		leases[i].observe(http.StatusTooManyRequests, http.Header{}, now.Add(time.Duration(i-2)*20*time.Second))
	}
	if got := published(); got < config.InForce().ChatsPerAccount || got > 30 {
		t.Errorf("three throttles with 40 sessions running publish a cap of %d, want 30 at the most", got)
	}
	for range 2 {
		control.logRisenCaps(now.Add(capQuiet))
	}
	logs := box.logs.String()
	for _, want := range []string{"session cap lowered", "account=roomy sessions=40 from=64 to=30", "account=roomy sessions=40 from=30 to=34"} {
		if strings.Count(logs, want) != 1 {
			t.Errorf("%q is logged %d times, want once", want, strings.Count(logs, want))
		}
	}
}

// Many subagents start one after the other while an account is on its last day, which takes more of them than usual, under a daemon that
// started a moment ago: its gate lets few turns of one account run side by side. Each subagent goes on where it began. One that
// is sent to another account for a turn writes its cache again there, and again at home.
func TestSubagentsStayWhereTheyBeganOnAnAccountsLastDay(t *testing.T) {
	t.Parallel()
	week := func(used int, rolls time.Duration) string {
		return fmt.Sprintf(`{"seven_day":{"utilization":%d,"resets_at":%q}}`, used, time.Now().Add(rolls).UTC().Format(time.RFC3339))
	}
	server, _, upstream, _ := e2eMeasuredServer(t, map[string]string{
		"lastday": week(13, 13*time.Hour), "s1": week(20, 100*time.Hour), "s2": week(30, 140*time.Hour), "s3": week(40, 160*time.Hour)})
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	server.SchedulerRef.NotePoolBurn(0.0075, time.Now())
	limits := defaultAdmissionLimits()
	limits.Limit = 12 // as on the boxes
	server.AccountRef.sharedAdmission().setLimits(limits)
	e2eMeasure(t, server)
	upstream.setAnswer(func(string, http.ResponseWriter) bool { time.Sleep(200 * time.Millisecond); return false })
	front := newProxyTestServer(t, server.Handler())
	served := make([][]string, 46)
	var wg sync.WaitGroup
	for i := range served {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * 10 * time.Millisecond)
			for range 6 {
				got, err := e2eDoBody(t.Context(), front.URL, fmt.Sprintf("chat:agent-%d", i), e2eModelTurn, nil)
				if err != nil || got.Status != http.StatusOK {
					t.Errorf("subagent %d got no answer: %d, %v", i, got.Status, err)
					return
				}
				served[i] = append(served[i], got.ServedBy)
			}
		})
	}
	wg.Wait()
	moved, there := 0, 0
	for _, by := range served {
		if len(slices.Compact(slices.Clone(by))) > 1 {
			moved++
		} else if slices.Contains(by, "lastday") {
			there++
		}
	}
	if moved > 0 {
		t.Errorf("%d of %d subagents were sent from one account to another and back", moved, len(served))
	}
	if there == 0 {
		t.Error("no subagent works on the account that loses its week first")
	}
}

// On 2026-12-29 an account with 92% left and 15 hours to go took 18 sessions, for each chat counted as one that goes on for twelve hours.
// Of 560 that had just run there one had, and half were three minutes old. So a chat counts for as long as this daemon's chats last, and a
// machine whose chats do go on for long keeps to the usual number.
func TestAnAccountsLastDayGoesByHowLongItsChatsLast(t *testing.T) {
	takes := func(age time.Duration) int {
		box := newTargetBox(t)
		box.server.SchedulerRef.NotePoolBurn(0.0055, time.Now())
		for i := range 20 {
			id := fmt.Sprint("chat-", i)
			box.pin(t, id, "roomy")
			defer box.active.Begin("claude", id)()
		}
		box.server.SessionBurnFile = filepath.Join(t.TempDir(), "session-burn.json")
		for range 4 * 120 {
			box.server.samplePace(time.Now().Add(age))
		}
		// The next worker goes on from what this one measured.
		box.server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
		box.server.RestoreSessionBurn(time.Now().Add(age))
		row := readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", 8, oneWeek, 15*time.Hour))
		row.ID = "roomy"
		row = box.server.withSessionFigures([]AccountUsageStatus{row}, budgetNow)[0]
		row.SessionCap = 0 // the gate has tests of its own
		return budgetAccount(row, "", budgetNow).Most("", budgetNow)
	}
	short, long, open := takes(10*time.Minute), takes(12*time.Hour), takes(7*24*time.Hour)
	if short < 40 || short > config.InForce().MostChats() || long > config.InForce().ChatsPerAccount+2 || open != long {
		t.Errorf("it takes %d sessions that last ten minutes, %d that last twelve hours and %d that have been open for a week, want 40 or more, about %d, and as many",
			short, long, open, config.InForce().ChatsPerAccount)
	}
}

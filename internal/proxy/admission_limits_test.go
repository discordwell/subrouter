package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// admitted counts how many requests key runs at once, then gives them back.
func admitted(t *testing.T, control *admissionControl, key admissionKey) int {
	t.Helper()
	var leases []*admissionLease
	for range 1000 {
		lease, ok := control.tryAcquire(key, admissionSessionKey{})
		if !ok {
			break
		}
		leases = append(leases, lease)
	}
	for _, lease := range leases {
		lease.release()
	}
	return len(leases)
}

type queuedAttempt struct {
	lease *admissionLease
	err   error
	order int
}

// queueAttempts queues n attempts on key one at a time, so their FIFO order
// is their index, and returns a channel of their outcomes as they finish.
func queueAttempts(t *testing.T, control *admissionControl, key admissionKey, n int) <-chan queuedAttempt {
	t.Helper()
	out := make(chan queuedAttempt, n)
	for i := range n {
		before := queuedOn(control, key)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			lease, err := control.acquire(ctx, key)
			out <- queuedAttempt{lease: lease, err: err, order: i}
		}()
		waitFor(t, fmt.Sprintf("attempt %d to queue", i), func() bool { return queuedOn(control, key) == before+1 })
	}
	return out
}

func queuedOn(control *admissionControl, key admissionKey) int {
	control.mu.Lock()
	defer control.mu.Unlock()
	if bucket := control.buckets[key]; bucket != nil {
		return len(bucket.waiters)
	}
	return 0
}

func expectGranted(t *testing.T, results <-chan queuedAttempt, order int) *admissionLease {
	t.Helper()
	select {
	case got := <-results:
		if got.err != nil || got.lease == nil {
			t.Fatalf("queued attempt %d: lease=%v err=%v, want a grant", got.order, got.lease, got.err)
		}
		if got.order != order {
			t.Fatalf("attempt %d granted before attempt %d: the queue was reordered", got.order, order)
		}
		return got.lease
	case <-time.After(2 * time.Second):
		t.Fatalf("attempt %d was never granted", order)
	}
	return nil
}

func expectNoGrant(t *testing.T, results <-chan queuedAttempt) {
	t.Helper()
	select {
	case got := <-results:
		t.Fatalf("attempt %d finished (lease=%v err=%v) while it should still wait", got.order, got.lease, got.err)
	case <-time.After(30 * time.Millisecond):
	}
}

// limitOf is a gate's limits with another number of turns.
func limitOf(turns int) admissionLimits {
	limits := defaultAdmissionLimits()
	limits.Limit = turns
	return limits
}

// accounts.<name>.turns counts before turns_per_account, and the page for administrators names no account.
func TestAnAccountsOwnTurnsCountBeforeThoseOfAll(t *testing.T) {
	control := newAdmissionControl()
	limits := limitOf(3)
	limits.PerAccount = map[string]int{"claw-1": 9}
	control.setLimits(limits)
	for account, want := range map[string]int{"claw-1": 9, "owner": 3} {
		for _, model := range []string{"claude-opus", "claude-sonnet"} {
			if got := admitted(t, control, admissionKeyFor(accounts.ProviderClaude, account, model)); got != want {
				t.Errorf("%s admits %d %s turns at once, want %d", account, got, model, want)
			}
		}
	}
	page, err := json.Marshal(control.snapshot())
	if err != nil || strings.Contains(string(page), "claw-1") || !strings.Contains(string(page), admissionAccountHash("claw-1")) {
		t.Errorf("the page names an account, or does not know it (%v): %s", err, page)
	}
}

func TestALowerNumberOfTurnsEndsNoneAndDropsNone(t *testing.T) {
	control := newAdmissionControl()
	control.setLimits(limitOf(4))
	key := admissionKeyFor(accounts.ProviderClaude, "owner", "claude-opus")
	active := fill(t, control, key, 4)
	results := queueAttempts(t, control, key, 2)
	control.setLimits(limitOf(2))
	active[0].release()
	active[1].release()
	expectNoGrant(t, results) // two run, as many as may
	active[2].release()
	first := expectGranted(t, results, 0)
	active[3].release()
	expectGranted(t, results, 1).release()
	first.release()
}

// TestAdmissionLimitsChangesUnderLiveLoadDropNothing changes the limits
// over and over while requests stream through one bucket: every request must
// still be served, whatever the limit was when it queued.
func TestAdmissionLimitsChangesUnderLiveLoadDropNothing(t *testing.T) {
	control := newAdmissionControl()
	control.setLimits(limitOf(3))
	key := admissionKeyFor(accounts.ProviderClaude, "owner", "claude-opus")
	const workers, rounds = 40, 25
	var running, peak, served, failed atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for round := range rounds {
				attemptCtx, attemptCancel := context.WithTimeout(context.Background(), 20*time.Second)
				lease, err := control.acquire(attemptCtx, key)
				attemptCancel()
				if err != nil {
					failed.Add(1)
					t.Errorf("round %d: %v", round, err)
					return
				}
				now := running.Add(1)
				for {
					old := peak.Load()
					if now <= old || peak.CompareAndSwap(old, now) {
						break
					}
				}
				time.Sleep(time.Duration(round%3) * 200 * time.Microsecond)
				running.Add(-1)
				served.Add(1)
				lease.release()
			}
		})
	}
	writes := []int{1, 8, 2, 12, 3, 6, 5}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	inForce := map[int]bool{}
	for i := 0; ; i++ {
		if accounts := control.snapshot().Accounts; len(accounts) == 1 {
			inForce[accounts[0].Limit] = true
		}
		select {
		case <-done:
			if len(inForce) < 3 {
				t.Fatalf("limits in force during the load = %v, want the changes to land", inForce)
			}
			if failed.Load() != 0 || served.Load() != workers*rounds {
				t.Fatalf("served %d of %d requests, %d failed", served.Load(), workers*rounds, failed.Load())
			}
			if peak.Load() > 12 {
				t.Fatalf("%d ran at once, above the highest limit that was ever set (12)", peak.Load())
			}
			snapshot := control.snapshot().Accounts[0]
			if snapshot.Active != 0 || snapshot.Queued != 0 {
				t.Fatalf("after the load the bucket holds %+v, want it empty", snapshot)
			}
			return
		case <-time.After(3 * time.Millisecond):
		}
		control.setLimits(limitOf(writes[i%len(writes)]))
	}
}

// oneClaudeAccount is a daemon with one Claude account, and a provider that counts what reaches it and answers nothing before release.
func oneClaudeAccount(t *testing.T) (handler http.Handler, ref *AccountRef, arrived *atomic.Int32, release func()) {
	t.Helper()
	const id = "a@example.com"
	now, let := time.Now(), make(chan struct{})
	arrived, release = &atomic.Int32{}, sync.OnceFunc(func() { close(let) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Add(1)
		<-let
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"message","content":[]}`))
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(release)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	ref = &AccountRef{}
	return Server{
		Sessions:       store,
		ClaudeUpstream: mustParseURL(t, upstream.URL),
		Accounts: []accounts.Account{{
			ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + id,
		}},
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			scoreFromUsageWindows(accounts.ProviderClaude, id, []accounts.UsageWindow{
				fiveHour(10, now.Add(2*time.Hour)), sevenDay(10, now.Add(72*time.Hour)),
			}),
		})),
		// The one that every Server copy over ref shares.
		admission:    ref.sharedAdmission(),
		MaxBodyBytes: 1 << 20,
	}.Handler(), ref, arrived, release
}

// askAll sends n requests of a chat each at once, and returns what waits for their answers and says which were none.
func askAll(t *testing.T, handler http.Handler, n int, request func() *http.Request) (wait func()) {
	t.Helper()
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			req, recorder := request(), httptest.NewRecorder()
			req.Header.Set("X-Subrouter-Agent", "claude")
			req.Header.Set("X-Subrouter-Session", fmt.Sprintf("session%d-7c1f-4b0e-9d55-2f1e5a7b9c3d", i))
			if handler.ServeHTTP(recorder, req); recorder.Code != http.StatusOK {
				t.Errorf("request %d got %d %s", i, recorder.Code, recorder.Body)
			}
		})
	}
	return wg.Wait
}

func opusTurnFromHere() *http.Request {
	req := requestFromHere(http.MethodPost, "http://subrouter.local/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// Until 2026-12-28 a daemon let 6 turns of an account run at once after each start and one more each half minute, so the chats of one
// account waited for each other while the provider refused nothing: 2,350 turns for four and a half hours in two weeks.
func TestEachChatOfAnAccountGetsItsTurnRightAfterAStart(t *testing.T) {
	handler, ref, arrived, release := oneClaudeAccount(t)
	ref.SetTurns(config.InForce().TurnsPerAccount, nil)
	wait := askAll(t, handler, config.InForce().ChatsPerAccount, opusTurnFromHere)
	waitFor(t, "every chat's turn to reach the provider", func() bool { return int(arrived.Load()) == config.InForce().ChatsPerAccount })
	release()
	wait()
}

// The person's own number is a wall, and one that is raised lets those go that wait behind it, with no restart. What is no turn does not
// stand in that line: Claude Code asks two things at each start, and waited there for up to 9.5 seconds.
func TestTheTurnsOfConfigJSONAreAsManyAsRun(t *testing.T) {
	handler, ref, arrived, release := oneClaudeAccount(t)
	ref.SetTurns(1, nil)
	turns := askAll(t, handler, 3, opusTurnFromHere)
	waiting := func(active, queued int) func() bool {
		return func() bool {
			gate := ref.sharedAdmission().snapshot().Accounts
			return len(gate) == 1 && gate[0].Active == active && gate[0].Queued == queued
		}
	}
	waitFor(t, "one turn to run and two to wait", waiting(1, 2))
	checks := askAll(t, handler, 2, func() *http.Request { return requestFromHere(http.MethodHead, "http://subrouter.local/api/hello", nil) })
	waitFor(t, "the checks of two chats that start", func() bool { return arrived.Load() == 3 })
	ref.SetTurns(3, nil)
	waitFor(t, "the turns that waited", waiting(3, 0))
	release()
	turns()
	checks()
}

// A raise that lands while a bucket ramps back from a transient 429, after
// the ramp reached the old limit: its waiters armed no timer, so before the
// fix they stayed put until a running request finished.
func TestAdmissionLimitsRaiseDuringARecoveryRampKeepsRamping(t *testing.T) {
	control := newAdmissionControl()
	control.setLimits(limitOf(2))
	key := admissionKeyFor(accounts.ProviderClaude, "owner", "claude-opus")
	pauseEnds := time.Now().Add(100 * time.Millisecond)
	control.pauseWithRecovery(key, pauseEnds, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var granted atomic.Int32
	for range 6 {
		go func() {
			if lease, err := control.acquire(ctx, key); err == nil && lease != nil {
				granted.Add(1)
			}
		}()
	}
	waitFor(t, "six requests to queue behind the pause", func() bool { return queuedOn(control, key) == 6 })
	// The ramp reaches the old limit of 2 one second after the pause.
	time.Sleep(time.Until(pauseEnds.Add(1200 * time.Millisecond)))
	control.setLimits(limitOf(8))
	// 4 at +2 s and 8 at +3 s: all six run by about +3 s.
	waitFor(t, "the ramp to carry on to the new limit", func() bool { return granted.Load() == 6 })
}

package proxy

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §117: a placement counts as live on its account from the moment it
// is chosen. These daemons are real Servers measured by their real usage
// sweep (crosspool_e2e_test.go): burn is in its burndown window and allows 4
// sessions, and s1, s2 and s3 are steady, in that drain order.

var burstAccounts = []string{"burn", "s1", "s2", "s3"}

// burstUsage: burn has 30% of its week left and rolls in 12 hours, so it
// drains with allowed_sessions 4; the steady accounts follow it.
func burstUsage(now time.Time) map[string]string {
	return map[string]string{
		"burn": e2eUsage(now, 5, 3*time.Hour, 70, 12*time.Hour),
		"s1":   e2eUsage(now, 5, 3*time.Hour, 20, 100*time.Hour),
		"s2":   e2eUsage(now, 5, 3*time.Hour, 30, 140*time.Hour),
		"s3":   e2eUsage(now, 5, 3*time.Hour, 40, 160*time.Hour),
	}
}

// burstCalibrate checks the fixture: burn drains with an allowance of 4 and
// the others take new sessions.
func burstCalibrate(t *testing.T, server Server) {
	t.Helper()
	want := map[string]string{"burn": selectacct.VerdictBurndown, "s1": selectacct.VerdictEligible,
		"s2": selectacct.VerdictEligible, "s3": selectacct.VerdictEligible}
	for account, reason := range want {
		if got := server.selectionScheduler("", "").NewSessionVerdict("claude", account, time.Now()); got.Reason != reason ||
			(account == "burn" && got.AllowedSessions != 4) {
			t.Fatalf("calibration: %s verdict %+v, want %s (burn allowing 4)", account, got, reason)
		}
	}
}

// holdUpstream makes every turn on upstream wait until the returned release
// runs; the test's cleanup releases them too.
func holdUpstream(t *testing.T, upstream *e2eUpstream) func() {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	upstream.setAnswer(func(string, http.ResponseWriter) bool { <-gate; return false })
	t.Cleanup(release)
	return release
}

// liveByAccount is each burst account's live count on server.
func liveByAccount(server Server) map[string]int {
	out := map[string]int{}
	for _, account := range burstAccounts {
		out[account] = liveOn(server, account)
	}
	return out
}

// awaitLive waits, at most 10 s, until server counts n live sessions across
// the burst accounts, and returns them by account.
func awaitLive(t *testing.T, server Server, n int, release func()) map[string]int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		live := liveByAccount(server)
		total := 0
		for _, count := range live {
			total += count
		}
		if total >= n {
			return live
		}
		if time.Now().After(deadline) {
			release()
			t.Fatalf("%d of %d sessions live after 10 s: %v", total, n, live)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// burst is the first turn of n new sessions, all sent at the same instant.
type burst struct {
	wg      sync.WaitGroup
	results []e2eResult
	errs    []error
}

// startBurst posts the first turn of n new sessions to url, all released at
// the same instant.
func startBurst(url, prefix string, n int) *burst {
	b := &burst{results: make([]e2eResult, n), errs: make([]error, n)}
	start := make(chan struct{})
	for i := range n {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			<-start
			b.results[i], b.errs[i] = e2eDoBody(context.Background(), url, prefix+strconv.Itoa(i), e2eModelTurn, nil)
		}()
	}
	close(start)
	return b
}

// served waits for every turn's answer and counts where they were answered,
// failing on any turn that was not answered 200.
func (b *burst) served(t *testing.T) map[string]int {
	t.Helper()
	b.wg.Wait()
	served := map[string]int{}
	for i, got := range b.results {
		if b.errs[i] != nil || got.Status != http.StatusOK {
			t.Fatalf("turn %d: %+v %v; want answered 200", i, got, b.errs[i])
		}
		served[got.ServedBy]++
	}
	return served
}

// inRankOrder reports whether the steady accounts took the turns burn did not
// in their drain order: s1 at least one, and each at least as many as the next.
func inRankOrder(counts map[string]int) bool {
	return counts["s1"] > 0 && counts["s1"] >= counts["s2"] && counts["s2"] >= counts["s3"] &&
		counts["burn"]+counts["s1"]+counts["s2"]+counts["s3"] == burstSize
}

const burstSize = 20

// Twenty new sessions placed on a daemon's own accounts in the same instant:
// burn takes its allowance and no more, and the other sixteen go to the
// steady accounts in drain order. Before §117 each placement counted as live
// only once its request was under way, so all twenty read burn under its
// allowance and were live there.
func TestTwentyNewSessionsAtOnceTakeOnlyTheDrainingAccountsAllowance(t *testing.T) {
	server, _, upstream, _ := e2eMeasuredServer(t, burstUsage(time.Now()))
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	e2eMeasure(t, server)
	burstCalibrate(t, server)
	release := holdUpstream(t, upstream)
	front := newProxyTestServer(t, server.Handler())

	turns := startBurst(front.URL, "burst-", burstSize)
	inFlight := awaitLive(t, server, burstSize, release)
	release()
	served := turns.served(t)

	if inFlight["burn"] != 4 || !inRankOrder(inFlight) {
		t.Fatalf("live while in flight %v; want burn at its 4 and the other 16 on s1, s2 and s3 in drain order", inFlight)
	}
	if served["burn"] != 4 {
		t.Fatalf("served %v; want 4 on burn", served)
	}
}

// The same burst from a daemon with no account of its own, through a box: it
// stops targeting burn once its own placements fill burn's allowance, so the
// box refuses nothing. Before §117 the daemon ranked burn on the box's last
// published live count, 0, and the box judged each targeted turn on a count
// no placement had joined yet, so all twenty went to burn.
func TestTwentyNewSessionsAtOnceThroughABoxTakeOnlyTheAllowanceUnrefused(t *testing.T) {
	box := newE2EBox(t, burstUsage(time.Now()))
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	burstCalibrate(t, box.server)
	release := holdUpstream(t, box.upstream)
	front := newProxyTestServer(t, laptop.server.Handler())

	turns := startBurst(front.URL, "burst-", burstSize)
	inFlight := awaitLive(t, box.server, burstSize, release)
	release()
	served := turns.served(t)

	targeted := map[string]int{}
	refused := 0
	for _, turn := range box.seen() {
		targeted[turn.Target]++
		if turn.Refused != "" {
			refused++
		}
	}
	if inFlight["burn"] != 4 || !inRankOrder(inFlight) {
		t.Fatalf("live on the box while in flight %v; want burn at its 4 and the other 16 on s1, s2 and s3 in drain order", inFlight)
	}
	if served["burn"] != 4 || targeted["burn"] != 4 || refused != 0 {
		t.Fatalf("served %v, targeted %v, %d refused; want burn served and targeted 4 times and nothing refused", served, targeted, refused)
	}
}

// Two daemons target one box at once, ten new sessions each. Neither can see
// the other's placements, so the box holds burn to its allowance itself, and
// every turn it refuses is placed again elsewhere and answered.
func TestTwoDaemonsBurstingAtOneBoxGetOnlyItsAllowance(t *testing.T) {
	box := newE2EBox(t, burstUsage(time.Now()))
	var fronts []string
	for range 2 {
		laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
		e2ePrime(t, laptop.server.RemotePool)
		fronts = append(fronts, newProxyTestServer(t, laptop.server.Handler()).URL)
	}
	burstCalibrate(t, box.server)
	release := holdUpstream(t, box.upstream)

	var bursts []*burst
	for i, url := range fronts {
		bursts = append(bursts, startBurst(url, "burst-"+strconv.Itoa(i)+"-", burstSize/2))
	}
	inFlight := awaitLive(t, box.server, burstSize, release)
	release()
	served := map[string]int{}
	for _, turns := range bursts {
		for account, n := range turns.served(t) {
			served[account] += n
		}
	}

	if inFlight["burn"] != 4 || served["burn"] != 4 {
		t.Fatalf("burn live %v while in flight and served %v; want 4", inFlight, served)
	}
}

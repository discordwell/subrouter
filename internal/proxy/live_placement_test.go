package proxy

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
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
	t.Logf("live while in flight %v, served %v", inFlight, served)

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
	t.Logf("live on the box while in flight %v, served %v, targeted %v, %d refused", inFlight, served, targeted, refused)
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

	refused := 0
	for _, turn := range box.seen() {
		if turn.Refused != "" {
			refused++
		}
	}
	t.Logf("live on the box while in flight %v, served %v, %d refused", inFlight, served, refused)
	if inFlight["burn"] != 4 || served["burn"] != 4 {
		t.Fatalf("burn live %v while in flight and served %v; want 4", inFlight, served)
	}
}

func setPlacementLiveAtChoiceForTest(t *testing.T, on bool) {
	t.Helper()
	prev := PlacementLiveAtChoice()
	SetPlacementLiveAtChoice(on)
	t.Cleanup(func() { SetPlacementLiveAtChoice(prev) })
}

// inFlightHandler counts the requests its handler is still serving, so a
// test can wait for a turn to end on the daemon, not only at its client.
type inFlightHandler struct {
	next http.Handler
	mu   sync.Mutex
	n    int
}

func (h *inFlightHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.n++
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.n--
		h.mu.Unlock()
	}()
	h.next.ServeHTTP(w, r)
}

func (h *inFlightHandler) await(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		h.mu.Lock()
		got := h.n
		h.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests in flight on the daemon after 10 s, want %d", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// sendHeld posts the first turn of a new session to url on ctx and returns at
// once; the turn's result arrives on the channel.
func sendHeld(ctx context.Context, url, sessionID string) <-chan e2eResult {
	out := make(chan e2eResult, 1)
	go func() {
		got, _ := e2eDoBody(ctx, url, sessionID, e2eModelTurn, nil)
		out <- got
	}()
	return out
}

// lastDecisionFor is the laptop's last `remote pool decision` line for
// sessionID.
func lastDecisionFor(t *testing.T, laptop *e2eLaptop, sessionID string) map[string]any {
	t.Helper()
	var last map[string]any
	for _, line := range laptop.decisions() {
		if line["session"] == sessionID {
			last = line
		}
	}
	if last == nil {
		t.Fatalf("no decision line for %s", sessionID)
	}
	return last
}

// A session whose placement is in flight and whose request is under way
// counts once on its account: three such sessions on burn are 3 live there,
// so a fourth new session still finds room on burn.
func TestAPlacementUnderWayCountsOnceOnItsAccount(t *testing.T) {
	server, _, upstream, _ := e2eMeasuredServer(t, burstUsage(time.Now()))
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	e2eMeasure(t, server)
	burstCalibrate(t, server)
	release := holdUpstream(t, upstream)
	front := newProxyTestServer(t, server.Handler())

	var held []<-chan e2eResult
	for i := range 3 {
		held = append(held, sendHeld(context.Background(), front.URL, "once-"+strconv.Itoa(i)))
		// At the upstream: its request is under way.
		awaitUpstreamHits(t, upstream, i+1, release)
	}
	if live := liveByAccount(server); live["burn"] != 3 {
		release()
		t.Fatalf("three sessions under way on burn count %v; want burn 3", live)
	}
	held = append(held, sendHeld(context.Background(), front.URL, "once-3"))
	awaitUpstreamHits(t, upstream, 4, release)
	live := liveByAccount(server)
	release()
	for i, turn := range held {
		if got := <-turn; got.Status != http.StatusOK || got.ServedBy != "burn" {
			t.Fatalf("session %d: %+v; want served on burn", i, got)
		}
	}
	if live["burn"] != 4 {
		t.Fatalf("live %v; want the fourth session on burn too", live)
	}
}

// A decider's placement on a box account counts on top of the box's body only
// until a body is read after it was chosen: three sessions in flight on burn,
// then a fresh body that counts them, leave room for a fourth on burn.
func TestAPlacementOnABoxCountsOnceAfterTheBoxCountsIt(t *testing.T) {
	box := newE2EBox(t, burstUsage(time.Now()))
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	pool := laptop.server.RemotePool
	e2ePrime(t, pool)
	burstCalibrate(t, box.server)
	release := holdUpstream(t, box.upstream)
	front := newProxyTestServer(t, laptop.server.Handler())

	var held []<-chan e2eResult
	for i := range 3 {
		held = append(held, sendHeld(context.Background(), front.URL, "once-"+strconv.Itoa(i)))
		// At the box's upstream: under way on the box.
		awaitUpstreamHits(t, box.upstream, i+1, release)
	}
	e2eRefetch(t, pool)
	held = append(held, sendHeld(context.Background(), front.URL, "once-3"))
	live := awaitLive(t, box.server, 4, release)
	release()
	for i, turn := range held {
		if got := <-turn; got.Status != http.StatusOK || got.ServedBy != "burn" {
			t.Fatalf("session %d: %+v; want served on burn", i, got)
		}
	}
	decision := lastDecisionFor(t, laptop, "once-3")
	if live["burn"] != 4 || decision["target_account"] != "burn" ||
		decision["target_live_sessions"] != float64(3) || decision["target_placed"] != float64(0) {
		t.Fatalf("live on the box %v, the fourth session's decision %v; want it on burn, ranked on the body's 3 and none of its own", live, decision)
	}
}

// A placement ends with its turn, before any answer: two of four sessions
// placed on burn through a box leave while the box still holds them, and the
// decider's next new session finds burn with room for it.
func TestAPlacementEndsWithItsTurn(t *testing.T) {
	box := newE2EBox(t, burstUsage(time.Now()))
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	burstCalibrate(t, box.server)
	release := holdUpstream(t, box.upstream)
	daemon := &inFlightHandler{next: laptop.server.Handler()}
	front := newProxyTestServer(t, daemon)

	var held []<-chan e2eResult
	var cancels []context.CancelFunc
	for i := range 4 {
		ctx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		held = append(held, sendHeld(ctx, front.URL, "ends-"+strconv.Itoa(i)))
		awaitLive(t, box.server, i+1, release)
	}
	if live := liveByAccount(box.server); live["burn"] != 4 {
		release()
		t.Fatalf("calibration: live on the box %v; want the four on burn", live)
	}
	cancels[0]()
	cancels[1]()
	daemon.await(t, 2)
	for deadline := time.Now().Add(10 * time.Second); liveOn(box.server, "burn") != 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			release()
			t.Fatalf("the box still counts %v after two of its turns left", liveByAccount(box.server))
		}
	}
	next := sendHeld(context.Background(), front.URL, "ends-next")
	awaitLive(t, box.server, 3, release)
	release()
	for _, turn := range append(held[2:], next) {
		if got := <-turn; got.Status != http.StatusOK || got.ServedBy != "burn" {
			t.Fatalf("a session left in flight: %+v; want served on burn", got)
		}
	}
	decision := lastDecisionFor(t, laptop, "ends-next")
	if decision["target_account"] != "burn" || decision["target_placed"] != float64(2) {
		t.Fatalf("the next session's decision %v; want it on burn, counting the two placements still in flight", decision)
	}
}

// A placement the peer refuses moves with its turn: refused on burn, which
// the box's own sessions filled after its body, the turn is placed on s1 and
// counts there, so the next session ranks s1 with it.
func TestARefusedPlacementCountsWhereItsTurnGoes(t *testing.T) {
	box := newE2EBox(t, burstUsage(time.Now()))
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	burstCalibrate(t, box.server)
	for range 4 {
		t.Cleanup(box.live(t, "burn"))
	}
	release := holdUpstream(t, box.upstream)
	front := newProxyTestServer(t, laptop.server.Handler())

	first := sendHeld(context.Background(), front.URL, "refused")
	awaitLive(t, box.server, 5, release)
	second := sendHeld(context.Background(), front.URL, "after")
	awaitLive(t, box.server, 6, release)
	release()
	for _, turn := range []<-chan e2eResult{first, second} {
		if got := <-turn; got.Status != http.StatusOK || got.ServedBy != "s1" {
			t.Fatalf("%+v; want served on s1", got)
		}
	}
	refused := lastDecisionFor(t, laptop, "refused")
	after := lastDecisionFor(t, laptop, "after")
	if refused["refused_account"] != "burn" || refused["target_account"] != "s1" ||
		after["target_account"] != "s1" || after["target_placed"] != float64(1) {
		t.Fatalf("decisions %v then %v; want the refused turn moved to s1 and counted there by the next", refused, after)
	}
}

// A burst leaves nothing counted when it ends: on a daemon's own accounts and
// through a box, every account is idle again and the next new session goes to
// burn as the first of the burst did.
func TestABurstLeavesNothingCountedWhenItEnds(t *testing.T) {
	server, _, upstream, _ := e2eMeasuredServer(t, burstUsage(time.Now()))
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	e2eMeasure(t, server)
	release := holdUpstream(t, upstream)
	local := newProxyTestServer(t, server.Handler())
	turns := startBurst(local.URL, "local-", burstSize)
	awaitLive(t, server, burstSize, release)
	release()
	turns.served(t)

	box := newE2EBox(t, burstUsage(time.Now()))
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	release = holdUpstream(t, box.upstream)
	front := newProxyTestServer(t, laptop.server.Handler())
	turns = startBurst(front.URL, "peer-", burstSize)
	awaitLive(t, box.server, burstSize, release)
	release()
	turns.served(t)

	for name, daemon := range map[string]Server{"local": server, "box": box.server, "laptop": laptop.server} {
		for account, n := range liveByAccount(daemon) {
			if n != 0 {
				t.Fatalf("%s still counts %d live on %s after the burst", name, n, account)
			}
		}
	}
	if got := e2eTurn(t, server.Handler(), "local-next", nil); got.ServedBy != "burn" {
		t.Fatalf("the next local session went to %+v; want burn", got)
	}
	if got := e2eTurn(t, laptop.server.Handler(), "peer-next", nil); got.ServedBy != "burn" {
		t.Fatalf("the next session through the box went to %+v; want burn", got)
	}
	if decision := lastDecisionFor(t, laptop, "peer-next"); decision["target_placed"] != float64(0) {
		t.Fatalf("the next session's decision %v; want no placement of the burst counted", decision)
	}
}

// A warm session's turn is not a placement: on burn at its allowance, its
// next turn stays on burn and counts once, through its request under way. And
// new sessions placed one after another, each answered before the next, rank
// as they always did: every one on burn.
func TestAWarmTurnIsNoPlacementAndSequentialSessionsRankAsBefore(t *testing.T) {
	server, _, upstream, _ := e2eMeasuredServer(t, burstUsage(time.Now()))
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	e2eMeasure(t, server)
	burstCalibrate(t, server)
	for i := range 6 {
		if got := e2eTurn(t, server.Handler(), "seq-"+strconv.Itoa(i), nil); got.Status != http.StatusOK || got.ServedBy != "burn" {
			t.Fatalf("sequential session %d: %+v; want burn", i, got)
		}
	}
	release := holdUpstream(t, upstream)
	front := newProxyTestServer(t, server.Handler())
	var held []<-chan e2eResult
	for i := range 4 {
		held = append(held, sendHeld(context.Background(), front.URL, "full-"+strconv.Itoa(i)))
		awaitLive(t, server, i+1, release)
	}
	warm := sendHeld(context.Background(), front.URL, "seq-0")
	live := awaitLive(t, server, 5, release)
	release()
	if got := <-warm; got.Status != http.StatusOK || got.ServedBy != "burn" {
		t.Fatalf("the warm session's turn: %+v; want it kept on burn", got)
	}
	for _, turn := range held {
		<-turn
	}
	if live["burn"] != 5 {
		t.Fatalf("live %v; want burn's four placements and the warm session once", live)
	}
}

// Off (SUBROUTER_PLACEMENT_LIVE_AT_CHOICE=0), a burst lands as before §117.
// On a daemon's own accounts it lands on burn past its allowance (twenty of
// twenty in the measurement of §117). Through a box, how far past depends on
// the hop's timing: the forwards reach the box spread out, so the box's own
// selections can see the earlier ones under way, and one CI run (46776806151)
// saw burn stop at its allowance of 4. So through a box the test reads what
// off changes there: the laptop's decisions count no placement of the burst.
func TestPlacementLiveAtChoiceOffPlacesABurstAsBefore(t *testing.T) {
	setPlacementLiveAtChoiceForTest(t, false)
	server, _, upstream, _ := e2eMeasuredServer(t, burstUsage(time.Now()))
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	e2eMeasure(t, server)
	release := holdUpstream(t, upstream)
	local := newProxyTestServer(t, server.Handler())
	turns := startBurst(local.URL, "local-", burstSize)
	localLive := awaitLive(t, server, burstSize, release)
	release()
	turns.served(t)

	box := newE2EBox(t, burstUsage(time.Now()))
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	release = holdUpstream(t, box.upstream)
	front := newProxyTestServer(t, laptop.server.Handler())
	turns = startBurst(front.URL, "peer-", burstSize)
	boxLive := awaitLive(t, box.server, burstSize, release)
	release()
	turns.served(t)

	t.Logf("off, live on burn %d locally and %d on the box", localLive["burn"], boxLive["burn"])
	if localLive["burn"] <= 4 {
		t.Fatalf("off, live on burn %d locally; want past its allowance of 4, as before", localLive["burn"])
	}
	for i := range burstSize {
		session := "peer-" + strconv.Itoa(i)
		if placed := lastDecisionFor(t, laptop, session)["target_placed"]; placed != float64(0) {
			t.Fatalf("off, the decision for %s counted %v placements of the burst; want none, as before", session, placed)
		}
	}
}

// A turn served on this daemon counts here, wherever its last ranking placed
// it: refused by two box accounts, the turn's recompute names a third, the
// refusal bound sends it to the laptop's own account, and it counts there.
func TestAPlacementServedHereAfterThePeersRefuseCountsHere(t *testing.T) {
	now := time.Now()
	box := newE2EBox(t, map[string]string{
		"p1": e2eUsage(now, 5, 3*time.Hour, 95, 10*time.Hour),
		"p2": e2eUsage(now, 5, 3*time.Hour, 95, 11*time.Hour),
		"p3": e2eUsage(now, 5, 3*time.Hour, 95, 12*time.Hour),
	})
	laptop := newE2ELaptop(t, map[string]string{"own": e2eUsage(now, 5, 3*time.Hour, 20, 100*time.Hour)}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	for _, account := range []string{"p1", "p2", "p3"} {
		if got := box.verdict(account); got.Reason != selectacct.VerdictBurndown || got.AllowedSessions != 1 {
			t.Fatalf("calibration: %s verdict %+v; want burndown allowing 1", account, got)
		}
		t.Cleanup(box.live(t, account))
	}
	release := holdUpstream(t, laptop.upstream)
	front := newProxyTestServer(t, laptop.server.Handler())

	held := sendHeld(context.Background(), front.URL, "bounded")
	awaitUpstreamHit(t, laptop.upstream, "own", release)
	live := liveOn(laptop.server, "own")
	release()
	if got := <-held; got.Status != http.StatusOK || got.ServedBy != "own" {
		t.Fatalf("%+v; want served on own", got)
	}
	reason, _ := lastDecisionFor(t, laptop, "bounded")["reason"].(string)
	if !strings.Contains(reason, "refusal bound reached") {
		t.Fatalf("the turn's last decision says %q; want the refusal bound", reason)
	}
	if live != 1 {
		t.Fatalf("own counted %d live while it served the turn; want 1", live)
	}
}

// A turn that fails over inside the transport counts on the account that
// serves it: refused as spent on one, it is live on the next.
func TestAPlacementFollowsItsTurnThroughAFailover(t *testing.T) {
	now := time.Now()
	server, _, upstream, _ := e2eMeasuredServer(t, map[string]string{
		"first":  e2eUsage(now, 5, 3*time.Hour, 20, 100*time.Hour),
		"second": e2eUsage(now, 5, 3*time.Hour, 30, 140*time.Hour),
	})
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	e2eMeasure(t, server)
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		if account == "first" {
			e2eRejected(w)
			return true
		}
		<-gate
		return false
	})
	front := newProxyTestServer(t, server.Handler())
	held := sendHeld(context.Background(), front.URL, "failover")
	awaitUpstreamHit(t, upstream, "second", release)
	if hits := upstream.accounts(); hits[0] != "first" {
		release()
		t.Fatalf("calibration: upstream hits %v; want first refused, then second", hits)
	}
	first, second := liveOn(server, "first"), liveOn(server, "second")
	release()
	if got := <-held; got.Status != http.StatusOK || got.ServedBy != "second" {
		t.Fatalf("%+v; want served on second", got)
	}
	if first != 0 || second != 1 {
		t.Fatalf("live first %d, second %d while second served the turn; want 0 and 1", first, second)
	}
}

// awaitUpstreamHit waits, at most 10 s, until upstream has seen a turn on
// account.
func awaitUpstreamHit(t *testing.T, upstream *e2eUpstream, account string, release func()) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(upstream.accounts(), account) {
		if time.Now().After(deadline) {
			release()
			t.Fatalf("no turn reached %s after 10 s: %v", account, upstream.accounts())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A turn that chooses again is the one being placed: its own earlier
// placement does not count against it, another turn's does, and a choice that
// fails leaves the turn placed nowhere.
func TestATurnChoosingAgainDoesNotCountItsOwnPlacement(t *testing.T) {
	server, _, _, _ := e2eMeasuredServer(t, burstUsage(time.Now()))
	e2eMeasure(t, server)
	burn := localPlacement(accounts.Account{ID: "burn", Provider: accounts.ProviderClaude})
	onBurn := func(map[string]int) (placedAccount, error) { return burn, nil }
	other := server.openPlacement("claude", "other")
	turn := server.openPlacement("claude", "turn")
	t.Cleanup(other.end)
	t.Cleanup(turn.end)
	if err := other.choose(onBurn); err != nil {
		t.Fatal(err)
	}
	if err := turn.choose(onBurn); err != nil {
		t.Fatal(err)
	}
	var seen int
	if err := turn.choose(func(live map[string]int) (placedAccount, error) {
		seen = live[burn.key]
		return placedAccount{}, errTargetIneligible
	}); err == nil || seen != 1 {
		t.Fatalf("choosing again read %d on burn (err %v); want 1, the other turn's placement and not its own", seen, err)
	}
	if live := liveOn(server, "burn"); live != 1 {
		t.Fatalf("burn counts %d after the failed choice; want 1, the other turn alone", live)
	}
}

// awaitUpstreamHits waits, at most 10 s, until upstream has seen n turns.
func awaitUpstreamHits(t *testing.T, upstream *e2eUpstream, n int, release func()) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(upstream.accounts()) < n {
		if time.Now().After(deadline) {
			release()
			t.Fatalf("%d turns reached the upstream after 10 s, want %d", len(upstream.accounts()), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Twenty new Fable sessions at once on a daemon whose accounts have all spent
// their Fable meter: each turn is substituted to Opus (§11) and selected a
// second time, and that second selection is a choice too, so burn takes its
// allowance and no more. Without the turn's placement on the Opus selection
// every substituted turn reads burn under its allowance.
func TestTwentyFableSessionsAtOnceSubstitutedToOpusTakeOnlyTheAllowance(t *testing.T) {
	now := time.Now()
	fableSpent := func(weeklyUsed float64, weeklyReset time.Duration) string {
		return claudeUsageJSON(now, 5, 3*time.Hour, weeklyUsed, weeklyReset, claudeFableBucket(now, 100, weeklyReset))
	}
	server, _, upstream, _ := e2eMeasuredServer(t, map[string]string{
		"burn": fableSpent(70, 12*time.Hour),
		"s1":   fableSpent(20, 100*time.Hour),
		"s2":   fableSpent(30, 140*time.Hour),
		"s3":   fableSpent(40, 160*time.Hour),
	})
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	e2eMeasure(t, server)
	burstCalibrate(t, server)
	release := holdUpstream(t, upstream)
	front := newProxyTestServer(t, server.Handler())

	fableTurn := strings.Replace(e2eModelTurn, "claude-opus-4-8", subagentFable, 1)
	b := &burst{results: make([]e2eResult, burstSize), errs: make([]error, burstSize)}
	start := make(chan struct{})
	for i := range burstSize {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			<-start
			b.results[i], b.errs[i] = e2eDoBody(context.Background(), front.URL, "fable-burst-"+strconv.Itoa(i), fableTurn, nil)
		}()
	}
	close(start)
	// A turn's placement moves from its Fable selection to its Opus one, and
	// an account's admission queue keeps some turns from the upstream, so
	// this waits until all twenty are live and the counts have stopped moving.
	var inFlight map[string]int
	settled, deadline := time.Now(), time.Now().Add(10*time.Second)
	for {
		live := liveByAccount(server)
		if !maps.Equal(live, inFlight) {
			inFlight, settled = live, time.Now()
		}
		total := 0
		for _, count := range live {
			total += count
		}
		if total == burstSize && time.Since(settled) > 500*time.Millisecond || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	release()
	served := b.served(t)
	t.Logf("live once settled %v, served %v", inFlight, served)

	if inFlight["burn"] != 4 {
		t.Fatalf("live while in flight %v; want burn at its 4", inFlight)
	}

	if served["burn"] != 4 || !inRankOrder(served) {
		t.Fatalf("served %v; want burn at its 4 and the other 16 on s1, s2 and s3 in drain order", served)
	}
}

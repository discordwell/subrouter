package proxy

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// PATCHES §115 across daemons: a laptop whose accounts cannot serve (the
// owner's normal case) and real box Servers measured by their real usage
// sweep (crosspool_e2e_test.go).

const subagentFableTurn = `{"model":"claude-fable-5","messages":[{"role":"user","content":"hi"}]}`

// subagentUsage is a box account's usage body: weeklyUsed percent of its week
// and fableUsed percent of its Fable meter spent, both rolling in 100 hours.
func subagentUsage(now time.Time, weeklyUsed, fableUsed float64) string {
	return claudeUsageJSON(now, 5, 3*time.Hour, weeklyUsed, 100*time.Hour, claudeFableBucket(now, fableUsed, 100*time.Hour))
}

// subagentFableBox: b-fable has Fable left and half its week; b-spent has its
// Fable meter spent and most of its week left, so it leads an Opus ranking
// and takes no Fable.
func subagentFableBox(t *testing.T) *e2eBox {
	t.Helper()
	now := time.Now()
	return newE2EBox(t, map[string]string{"b-fable": subagentUsage(now, 50, 10), "b-spent": subagentUsage(now, 10, 100)})
}

// subagentE2ETurn posts one turn of sessionID to url; a non-empty agentID
// makes it a subagent's.
func subagentE2ETurn(t *testing.T, url, sessionID, body, agentID string, extra http.Header) e2eResult {
	t.Helper()
	got, err := subagentE2EDo(context.Background(), url, sessionID, body, agentID, extra)
	if err != nil || got.Status != http.StatusOK {
		t.Fatalf("turn of %s (agent %q): %+v %v", sessionID, agentID, got, err)
	}
	return got
}

func subagentE2EDo(ctx context.Context, url, sessionID, body, agentID string, extra http.Header) (e2eResult, error) {
	headers := http.Header{}
	for name, values := range extra {
		headers[name] = values
	}
	if agentID != "" {
		headers.Set("X-Claude-Code-Agent-Id", agentID)
		headers.Set("X-Claude-Code-Agent-Type", "workflow-subagent")
	}
	return e2eDoBody(ctx, url, sessionID, body, headers)
}

// gateUpstream holds the first upstream turn on account until release.
type gateUpstream struct {
	once     sync.Once
	arrived  chan struct{}
	release  chan struct{}
	released sync.Once
}

func gateAccount(t *testing.T, upstream *e2eUpstream, account string) *gateUpstream {
	t.Helper()
	gate := &gateUpstream{arrived: make(chan struct{}), release: make(chan struct{})}
	upstream.setAnswer(func(served string, _ http.ResponseWriter) bool {
		if served != account {
			return false
		}
		first := false
		gate.once.Do(func() { first = true })
		if first {
			close(gate.arrived)
			<-gate.release
		}
		return false
	})
	t.Cleanup(gate.open)
	return gate
}

func (g *gateUpstream) open() { g.released.Do(func() { close(g.release) }) }

func (g *gateUpstream) await(t *testing.T) {
	t.Helper()
	select {
	case <-g.arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the gated turn never reached the upstream")
	}
}

func liveOn(server Server, account string) int {
	return server.selectionScheduler("", "").NewSessionVerdict(accounts.ProviderClaude, account, time.Now()).LiveSessions
}

func lastBoxTurn(t *testing.T, box *e2eBox) e2eBoxTurn {
	t.Helper()
	turns := box.seen()
	if len(turns) == 0 {
		t.Fatal("the box saw no turn")
	}
	return turns[len(turns)-1]
}

// A Fable session held on a box account: its Opus subagent is placed on the
// box account the Opus ranking prefers, under its own key on the wire, and
// the main thread stays held where it was. The box pins each to its own
// account, and the parent's pin there never moves.
func TestAnOpusSubagentOfAFableSessionHeldOnABoxIsPlacedOnItsOwn(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	box := subagentFableBox(t)
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	pool := laptop.server.RemotePool
	e2ePrime(t, pool)
	front := newProxyTestServer(t, laptop.server.Handler())
	derived := subagentSessionID(subagentParent, subagentAgentA)

	if got := subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, "", nil); got.ServedBy != "b-fable" || got.Peer != "box" {
		t.Fatalf("calibration: the main thread's Fable turn %+v; want b-fable on box", got)
	}
	got := subagentE2ETurn(t, front.URL, subagentParent, e2eModelTurn, subagentAgentA, nil)
	if got.ServedBy != "b-spent" || got.Peer != "box" || got.Pool != "remote" {
		t.Fatalf("the Opus subagent %+v; want b-spent on box", got)
	}
	requireBoxPins := func(when string) {
		t.Helper()
		if parent, subagent := pinOf(box.store, subagentParent), pinOf(box.store, derived); parent != "b-fable" || subagent != "b-spent" {
			t.Fatalf("%s: the box pins the parent to %q and the subagent to %q; want b-fable and b-spent", when, parent, subagent)
		}
	}
	requireBoxPins("after the subagent's turn")
	if turn := lastBoxTurn(t, box); turn.Session != derived || turn.Target != "b-spent" || turn.Hop != "1" {
		t.Fatalf("the box saw %+v; want the subagent's key, targeted at b-spent", turn)
	}
	if account, held := e2eHold(pool, subagentParent); !held || account != "b-fable" {
		t.Fatalf("the parent's hold is %q (%v); want b-fable", account, held)
	}
	if account, held := e2eHold(pool, derived); !held || account != "b-spent" {
		t.Fatalf("the subagent's hold is %q (%v); want b-spent", account, held)
	}

	if got := subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, "", nil); got.ServedBy != "b-fable" {
		t.Fatalf("the main thread's next turn %+v; want b-fable", got)
	}
	if turn := lastBoxTurn(t, box); turn.Session != subagentParent || turn.Target != "b-fable" {
		t.Fatalf("the main thread's next turn reached the box as %+v; want the parent's key on b-fable", turn)
	}
	requireBoxPins("after the main thread's next turn")
	if got := subagentE2ETurn(t, front.URL, subagentParent, e2eModelTurn, subagentAgentA, nil); got.ServedBy != "b-spent" {
		t.Fatalf("the subagent's second turn %+v; want b-spent", got)
	}

	awaitLogLines(t, laptop.logs, subagentMessage, 1)
	requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentA, agentclaude.FableFeature, agentclaude.OpusFeature, "b-spent", "box")

	rows := e2eSessionRows(t, laptop.server)
	sub := e2eSessionRowsFor(rows, "claude", derived)
	if len(sub) != 1 || sub[0]["served_by"] != "remote" || sub[0]["served_peer"] != "box" || sub[0]["served_account"] != "b-spent" ||
		sub[0]["parent_session_id"] != subagentParent || sub[0]["agent_id"] != subagentAgentA {
		t.Fatalf("subagent rows %v; want one, b-spent on box, naming its parent and agent id", sub)
	}
	filtered := subagentSessionRows(t, laptop.server, subagentParent)
	if len(filtered) != 1 || filtered[0]["session_id"] != subagentParent || filtered[0]["served_account"] != "b-fable" {
		t.Fatalf("?session_id=%s rows %v; want exactly the parent's, b-fable", subagentParent, filtered)
	}
}

// With two peers, the Opus subagent goes to the other peer's account, and
// the parent stays held on the first.
func TestAnOpusSubagentIsPlacedOnAnotherPeer(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	now := time.Now()
	boxA := newE2EBox(t, map[string]string{"a1": subagentUsage(now, 50, 10)})
	boxB := newE2EBox(t, map[string]string{"b1": subagentUsage(now, 10, 100)})
	laptop := newE2ELaptop(t, map[string]string{}, nil)
	poolA, poolB := e2eTwoPeers(t, laptop, boxA, boxB, true)
	front := newProxyTestServer(t, laptop.server.Handler())
	derived := subagentSessionID(subagentParent, subagentAgentA)

	if got := subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, "", nil); got.ServedBy != "a1" || got.Peer != "box-a" {
		t.Fatalf("calibration: the main thread's Fable turn %+v; want a1 on box-a", got)
	}
	if got := subagentE2ETurn(t, front.URL, subagentParent, e2eModelTurn, subagentAgentA, nil); got.ServedBy != "b1" || got.Peer != "box-b" {
		t.Fatalf("the Opus subagent %+v; want b1 on box-b", got)
	}
	if got := subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, "", nil); got.ServedBy != "a1" || got.Peer != "box-a" {
		t.Fatalf("the main thread's next turn %+v; want a1 on box-a", got)
	}
	if account, held := e2eHold(poolA, subagentParent); !held || account != "a1" {
		t.Fatalf("the parent's hold on box-a is %q (%v); want a1", account, held)
	}
	if _, held := e2eHold(poolB, subagentParent); held {
		t.Fatal("the parent is held on box-b")
	}
	if account, held := e2eHold(poolB, derived); !held || account != "b1" {
		t.Fatalf("the subagent's hold on box-b is %q (%v); want b1", account, held)
	}
	if pin := pinOf(boxB.store, derived); pin != "b1" {
		t.Fatalf("box-b pins the subagent to %q, want b1", pin)
	}
	if pin := pinOf(boxA.store, derived); pin != "" {
		t.Fatalf("box-a pins the subagent to %q, want nothing", pin)
	}
	awaitLogLines(t, laptop.logs, subagentMessage, 1)
	requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentA, agentclaude.FableFeature, agentclaude.OpusFeature, "b1", "box-b")
}

// A Fable subagent of an Opus session held on a box account whose Fable
// meter is spent gets real Fable on the box account with Fable left; §71 used
// to send it there as Opus. The main thread stays. Switched off, §71 does.
func TestAFableSubagentOfAnOpusSessionHeldOnABoxGetsRealFable(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			setSubagentOwnPlacementForTest(t, on)
			box := subagentFableBox(t)
			laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
			pool := laptop.server.RemotePool
			e2ePrime(t, pool)
			front := newProxyTestServer(t, laptop.server.Handler())
			derived := subagentSessionID(subagentParent, subagentAgentA)

			if got := subagentE2ETurn(t, front.URL, subagentParent, e2eModelTurn, "", nil); got.ServedBy != "b-spent" {
				t.Fatalf("calibration: the main thread's Opus turn %+v; want b-spent", got)
			}
			got := subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, subagentAgentA, nil)
			turn := lastBoxTurn(t, box)
			if on {
				if got.ServedBy != "b-fable" || turn.Session != derived || turn.Target != "b-fable" || !strings.Contains(turn.Body, subagentFable) {
					t.Fatalf("the Fable subagent %+v reached the box as %+v; want real Fable on b-fable under its own key", got, turn)
				}
				if lines := e2eLogLines(laptop.logs, fablePinLogMessage); len(lines) != 0 {
					t.Fatalf("§71 rewrote a subagent placed on its own: %v", lines)
				}
				awaitLogLines(t, laptop.logs, subagentMessage, 1)
				requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentA, agentclaude.OpusFeature, agentclaude.FableFeature, "b-fable", "box")
			} else {
				if got.ServedBy != "b-spent" || turn.Session != subagentParent || turn.Target != "b-spent" || !strings.Contains(turn.Body, "opus") {
					t.Fatalf("switched off, the Fable subagent %+v reached the box as %+v; want it sent as Opus to b-spent", got, turn)
				}
				// Logged once the turn is answered, which the client can see first.
				if lines := awaitLogLines(t, laptop.logs, fablePinLogMessage, 1); len(lines) != 1 {
					t.Fatalf("switched off, %d §71 lines; want 1", len(lines))
				}
				if lines := e2eLogLines(laptop.logs, subagentMessage); len(lines) != 0 {
					t.Fatalf("switched off, logged %v", lines)
				}
				if _, held := e2eHold(pool, derived); held || pinOf(box.store, derived) != "" {
					t.Fatal("switched off, the subagent has a placement of its own")
				}
			}
			if got := subagentE2ETurn(t, front.URL, subagentParent, e2eModelTurn, "", nil); got.ServedBy != "b-spent" {
				t.Fatalf("the main thread's next turn %+v; want b-spent", got)
			}
			if account, held := e2eHold(pool, subagentParent); !held || account != "b-spent" {
				t.Fatalf("the parent's hold is %q (%v); want b-spent", account, held)
			}
		})
	}
}

// A subagent's turn in flight is a live session on the account serving it,
// not on its parent's: on a local pin, and on a box, which keys it by the
// subagent's X-Subrouter-Session. The box here runs the same code as the
// laptop, but a forwarded turn never reaches §115 there (the hop gate), so
// it stands for a box from before §115: it keys the subagent by the session
// id it was sent and leaves the parent's records alone.
func TestASubagentInFlightIsLiveOnItsOwnAccount(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	t.Run("local", func(t *testing.T) {
		now := time.Now()
		laptop := newE2ELaptop(t, map[string]string{"l-fable": subagentUsage(now, 50, 10), "l-spent": subagentUsage(now, 10, 100)}, nil)
		front := newProxyTestServer(t, laptop.server.Handler())
		if got := subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, "", nil); got.ServedBy != "l-fable" {
			t.Fatalf("calibration: the main thread's Fable turn %+v; want l-fable", got)
		}
		gate := gateAccount(t, laptop.upstream, "l-spent")
		done := make(chan e2eResult, 1)
		go func() {
			got, _ := subagentE2EDo(context.Background(), front.URL, subagentParent, e2eModelTurn, subagentAgentA, nil)
			done <- got
		}()
		gate.await(t)
		if spent, fable := liveOn(laptop.server, "l-spent"), liveOn(laptop.server, "l-fable"); spent != 1 || fable != 0 {
			t.Fatalf("live sessions: l-spent %d, l-fable %d; want 1 and 0", spent, fable)
		}
		gate.open()
		if got := <-done; got.Status != http.StatusOK || got.ServedBy != "l-spent" {
			t.Fatalf("the Opus subagent %+v; want l-spent", got)
		}
	})
	t.Run("box", func(t *testing.T) {
		box := subagentFableBox(t)
		laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
		e2ePrime(t, laptop.server.RemotePool)
		front := newProxyTestServer(t, laptop.server.Handler())
		derived := subagentSessionID(subagentParent, subagentAgentA)
		if got := subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, "", nil); got.ServedBy != "b-fable" {
			t.Fatalf("calibration: the main thread's Fable turn %+v; want b-fable", got)
		}
		parentBefore, _ := box.store.Get("claude", subagentParent)
		gate := gateAccount(t, box.upstream, "b-spent")
		done := make(chan e2eResult, 1)
		go func() {
			got, _ := subagentE2EDo(context.Background(), front.URL, subagentParent, e2eModelTurn, subagentAgentA, nil)
			done <- got
		}()
		gate.await(t)
		if spent, fable := liveOn(box.server, "b-spent"), liveOn(box.server, "b-fable"); spent != 1 || fable != 0 {
			t.Fatalf("box live sessions: b-spent %d, b-fable %d; want 1 and 0", spent, fable)
		}
		if !box.server.activeSession("claude", derived) || box.server.activeSession("claude", subagentParent) {
			t.Fatal("the box does not count the turn in flight under the subagent's key alone")
		}
		if pin := pinOf(box.store, derived); pin != "b-spent" {
			t.Fatalf("the box pins the subagent to %q, want b-spent", pin)
		}
		gate.open()
		if got := <-done; got.Status != http.StatusOK || got.ServedBy != "b-spent" {
			t.Fatalf("the Opus subagent %+v; want b-spent", got)
		}
		if parentAfter, _ := box.store.Get("claude", subagentParent); parentAfter.AccountID != "b-fable" || parentAfter.MainModel != parentBefore.MainModel {
			t.Fatalf("the box's parent record went from %+v to %+v", parentBefore, parentAfter)
		}
	})
}

// A box sent a subagent's turn the way a daemon from before §115 sends it --
// the parent's session id, hop 1, the parent's target or none -- serves it
// under the parent's key on the parent's account, even though it holds a
// main model for the parent that differs from the subagent's, so the old
// origin's hold does not move.
func TestABoxServesAnOldOriginsSubagentTurnUnderItsSession(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	for _, targeted := range []bool{true, false} {
		t.Run(map[bool]string{true: "targeted", false: "untargeted"}[targeted], func(t *testing.T) {
			box := subagentFableBox(t)
			e2ePrime(t, box.newPool())
			if _, err := box.store.Put("claude", subagentParent, "b-fable", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := box.store.NoteMainModel("claude", subagentParent, agentclaude.FableFeature); err != nil {
				t.Fatal(err)
			}
			extra := http.Header{remotePoolHopHeader: {"1"}}
			if targeted {
				extra.Set(remotePoolTargetAccountHeader, "b-fable")
			}
			gate := gateAccount(t, box.upstream, "b-fable")
			done := make(chan e2eResult, 1)
			go func() {
				got, _ := subagentE2EDo(context.Background(), box.srv.URL, subagentParent, e2eModelTurn, subagentAgentA, extra)
				done <- got
			}()
			gate.await(t)
			if fable, spent := liveOn(box.server, "b-fable"), liveOn(box.server, "b-spent"); fable != 1 || spent != 0 {
				t.Fatalf("box live sessions: b-fable %d, b-spent %d; want 1 and 0", fable, spent)
			}
			gate.open()
			got := <-done
			if got.Status != http.StatusOK || got.ServedBy != "b-fable" || got.Header.Get(subrouterAccountHeader) != "b-fable" {
				t.Fatalf("the old origin's subagent turn %+v; want it served and named b-fable", got)
			}
			if turn := lastBoxTurn(t, box); turn.Session != subagentParent {
				t.Fatalf("calibration: the box saw %+v", turn)
			}
			for _, assignment := range box.store.All() {
				if assignment.SessionID != subagentParent {
					t.Fatalf("the box keyed the turn under %q", assignment.SessionID)
				}
			}
			if pin := pinOf(box.store, subagentParent); pin != "b-fable" {
				t.Fatalf("the box moved the parent to %q", pin)
			}
			if lines := box.logLines(subagentMessage); len(lines) != 0 {
				t.Fatalf("the box placed a forwarded turn: %v", lines)
			}
		})
	}
}

// A held subagent whose hold lapsed: /_subrouter/sessions no longer lists it
// (the parent's row stays), and its next turn is placed again, as a new
// session.
func TestASubagentWhoseHoldLapsedIsUnlistedAndPlacedAgain(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	box := subagentFableBox(t)
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	pool := laptop.server.RemotePool
	e2ePrime(t, pool)
	front := newProxyTestServer(t, laptop.server.Handler())
	derived := subagentSessionID(subagentParent, subagentAgentA)
	subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, "", nil)
	if got := subagentE2ETurn(t, front.URL, subagentParent, e2eModelTurn, subagentAgentA, nil); got.ServedBy != "b-spent" {
		t.Fatalf("calibration: the Opus subagent %+v; want b-spent", got)
	}
	awaitLogLines(t, laptop.logs, subagentMessage, 1)
	if rows := e2eSessionRowsFor(e2eSessionRows(t, laptop.server), "claude", derived); len(rows) != 1 {
		t.Fatalf("calibration: subagent rows %v; want one", rows)
	}

	pool.delegations.set(session.ScopedSessionKey("claude", derived), time.Now().Add(-3*time.Hour),
		remotePoolDelegationTTLFor("claude"), "b-spent", pool.name())
	rows := e2eSessionRows(t, laptop.server)
	if sub := e2eSessionRowsFor(rows, "claude", derived); len(sub) != 0 {
		t.Fatalf("subagent rows %v after its hold lapsed; want none", sub)
	}
	if parent := e2eSessionRowsFor(rows, "claude", subagentParent); len(parent) != 1 || parent[0]["served_account"] != "b-fable" {
		t.Fatalf("parent rows %v; want one, b-fable", parent)
	}

	before := len(box.seen())
	if got := subagentE2ETurn(t, front.URL, subagentParent, e2eModelTurn, subagentAgentA, nil); got.ServedBy != "b-spent" {
		t.Fatalf("the subagent's next turn %+v; want b-spent", got)
	}
	if turns := box.seen()[before:]; len(turns) != 1 || turns[0].Session != derived || turns[0].Target != "b-spent" {
		t.Fatalf("the box saw %+v; want one targeted turn under the subagent's key", turns)
	}
	if lines := awaitLogLines(t, laptop.logs, subagentMessage, 2); len(lines) != 2 {
		t.Fatalf("%d placed lines; want 2, the second for the new placement", len(lines))
	}
	var ranked bool
	for _, line := range laptop.decisions() {
		ranked = ranked || line["session"] == derived
	}
	if !ranked {
		t.Fatal("no ranking was logged for the subagent's session")
	}
	if _, held := e2eHold(pool, derived); !held {
		t.Fatal("the subagent is not held again")
	}
}

// A fan-out of twenty Opus subagents of one Fable session, all in flight at
// once on the box: each is a new session there, so the box's taper decides.
// The account in its burndown window takes its published allowed_sessions;
// the rest go to the steady accounts in drain order, and every turn is
// served. Each subagent starts once the one before it is live on the box.
// The laptop counts its own placements on top of the box's body (PATCHES
// §117), so it stops targeting burn at its allowance and the box refuses
// nothing; twenty started in the same instant are live_placement_test.go's.
func TestAFanOutOfSubagentsIsPlacedWithinTheBoxsTaper(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	now := time.Now()
	accountsByDrain := []string{"burn", "s1", "s2", "s3"}
	box := newE2EBox(t, map[string]string{
		"burn": e2eUsage(now, 5, 3*time.Hour, 70, 12*time.Hour),
		"s1":   e2eUsage(now, 5, 3*time.Hour, 20, 100*time.Hour),
		"s2":   e2eUsage(now, 5, 3*time.Hour, 30, 140*time.Hour),
		"s3":   e2eUsage(now, 5, 3*time.Hour, 40, 160*time.Hour),
	})
	laptop := newE2ELaptop(t, map[string]string{}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	box.calibrate(t, map[string]string{"burn": selectacct.VerdictBurndown, "s1": selectacct.VerdictEligible,
		"s2": selectacct.VerdictEligible, "s3": selectacct.VerdictEligible})
	allowed := box.verdict("burn").AllowedSessions
	if allowed != 4 {
		t.Fatalf("calibration: burn allows %d sessions, want 4", allowed)
	}
	if _, err := laptop.store.NoteMainModel("claude", subagentParent, agentclaude.FableFeature); err != nil {
		t.Fatal(err)
	}
	front := newProxyTestServer(t, laptop.server.Handler())
	release := make(chan struct{})
	box.upstream.setAnswer(func(string, http.ResponseWriter) bool { <-release; return false })
	opened := false
	open := func() {
		if !opened {
			opened = true
			close(release)
		}
	}
	t.Cleanup(open)
	live := func() map[string]int {
		out := map[string]int{}
		for _, account := range accountsByDrain {
			out[account] = liveOn(box.server, account)
		}
		return out
	}

	const fanOut = 20
	results := make([]e2eResult, fanOut)
	errs := make([]error, fanOut)
	var wg sync.WaitGroup
	for i := range fanOut {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = subagentE2EDo(context.Background(), front.URL, subagentParent, e2eModelTurn, "fan-"+strconv.Itoa(i), nil)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for total := 0; total < i+1; {
			total = 0
			for _, n := range live() {
				total += n
			}
			if time.Now().After(deadline) {
				open()
				t.Fatalf("subagent %d never went live on the box: live %v", i, live())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	inFlight := live()
	burn := box.verdict("burn")
	open()
	wg.Wait()

	if inFlight["burn"] != allowed || !burn.AtCap || !inRankOrder(inFlight) {
		t.Fatalf("in flight on the box: %v, burn %+v; want burn at its %d and the other %d on s1, s2 and s3 in drain order", inFlight, burn, allowed, fanOut-allowed)
	}
	served := map[string]int{}
	for i, got := range results {
		if errs[i] != nil || got.Status != http.StatusOK || got.Peer != "box" {
			t.Fatalf("subagent %d: %+v %v; want served on the box", i, got, errs[i])
		}
		served[got.ServedBy]++
	}
	if served["burn"] != allowed || !inRankOrder(served) {
		t.Fatalf("served %v; want %d on burn and the rest on s1, s2 and s3 in drain order", served, allowed)
	}
	refused := 0
	for _, turn := range box.seen() {
		if turn.Refused != "" {
			refused++
		}
		if turn.Status == http.StatusServiceUnavailable {
			t.Fatalf("the box answered 503: %+v", turn)
		}
	}
	if refused != 0 {
		t.Fatalf("the box refused %d targeted turns; want none", refused)
	}
}

package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §116: a Fable turn this daemon may send to a peer is ranked on the
// Fable pool across its own accounts and every peer before §11 rewrites it to
// Opus. The laptop here is the owner's of 2026-11-29: its one account, own,
// has its Fable meter spent and a third of its week left. On the box, b-spent
// has its Fable meter spent and loses its week first, so it leads for Opus;
// b-fable has Fable left.

const fableRankSubstitution = "substituting claude opus for exhausted fable pool"

type fableRankRig struct {
	laptop *e2eLaptop
	box    *e2eBox
	pool   *RemotePool
	front  string
}

// newFableRankRig builds the laptop with own and a box with the accounts
// given (name -> week used, Fable used, both in percent, and hours to the roll).
func newFableRankRig(t *testing.T, box map[string][3]float64) fableRankRig {
	t.Helper()
	now := time.Now()
	usage := map[string]string{}
	for name, used := range box {
		usage[name] = fableRankUsage(now, used)
	}
	b := newE2EBox(t, usage)
	laptop := newE2ELaptop(t, map[string]string{"own": fableRankUsage(now, [3]float64{66, 100, 160})}, b.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	return fableRankRig{laptop: laptop, box: b, pool: laptop.server.RemotePool, front: newProxyTestServer(t, laptop.server.Handler()).URL}
}

func fableRankUsage(now time.Time, used [3]float64) string {
	rolls := time.Duration(used[2]) * time.Hour
	return claudeUsageJSON(now, 5, 3*time.Hour, used[0], rolls, claudeFableBucket(now, used[1], rolls))
}

func fableRankDefaultBox() map[string][3]float64 {
	return map[string][3]float64{"b-spent": {10, 100, 50}, "b-fable": {50, 20, 70}}
}

// requireOpusLeadsOnTheBox is the rig's calibration: a new Opus session goes
// to b-spent, ahead of own and b-fable.
func (r fableRankRig) requireOpusLeadsOnTheBox(t *testing.T, sessionID string) {
	t.Helper()
	if got := subagentE2ETurn(t, r.front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "b-spent" || got.Peer != "box" {
		t.Fatalf("calibration: a new Opus session %+v; want b-spent on box", got)
	}
}

// requireBoxGot checks the last turn the box saw: its session key, its
// target and the model its body named.
func (r fableRankRig) requireBoxGot(t *testing.T, what, sessionID, target, model string) {
	t.Helper()
	turn := lastBoxTurn(t, r.box)
	if turn.Session != sessionID || turn.Target != target || !strings.Contains(turn.Body, `"model":"`+model) || turn.Refused != "" {
		t.Fatalf("%s reached the box as %+v; want %s targeted at %s with %s in the body, not refused", what, turn, sessionID, target, model)
	}
}

func (r fableRankRig) requireNoSubstitution(t *testing.T) {
	t.Helper()
	if lines := e2eLogLines(r.laptop.logs, fableRankSubstitution); len(lines) != 0 {
		t.Fatalf("the laptop substituted Opus with Fable left on the box: %v", lines)
	}
	if hits := r.laptop.upstream.accounts(); len(hits) != 0 {
		t.Fatalf("own served %d turns; the box has Fable left", len(hits))
	}
}

func (r fableRankRig) requireNoRefusal(t *testing.T) {
	t.Helper()
	for _, turn := range r.box.seen() {
		if turn.Refused != "" {
			t.Fatalf("the box refused %+v; box turns %+v", turn, r.box.seen())
		}
	}
}

// A new main-thread Fable session goes to the box account with Fable left, as
// Fable, and stays there. Before §116 the laptop rewrote it to Opus, because
// own can serve Opus, and the Opus ranking sent it to b-spent.
func TestANewFableSessionIsRankedOnFableAcrossThePeersBeforeOpus(t *testing.T) {
	r := newFableRankRig(t, fableRankDefaultBox())
	r.requireOpusLeadsOnTheBox(t, "calibration")

	const sessionID = "fable-main"
	for turn := 1; turn <= 3; turn++ {
		if got := subagentE2ETurn(t, r.front, sessionID, subagentFableTurn, "", nil); got.ServedBy != "b-fable" || got.Peer != "box" {
			t.Fatalf("Fable turn %d %+v; want b-fable on box", turn, got)
		}
		r.requireBoxGot(t, "the Fable turn", sessionID, "b-fable", subagentFable)
		if account, held := e2eHold(r.pool, sessionID); !held || account != "b-fable" {
			t.Fatalf("after turn %d the hold is %q (%v); want b-fable", turn, account, held)
		}
	}
	r.requireNoSubstitution(t)
	r.requireNoRefusal(t)
	var placed []map[string]any
	for _, line := range r.laptop.decisions() {
		if line["session"] == sessionID {
			placed = append(placed, line)
		}
	}
	if len(placed) != 1 || placed[0]["target_account"] != "b-fable" || placed[0]["target_peer"] != "box" ||
		!strings.Contains(fmt.Sprint(placed[0]["reason"]), "Fable pool") {
		t.Fatalf("decision lines for %s: %v; want one, targeting b-fable on the Fable pool", sessionID, placed)
	}
}

// A Fable subagent of an Opus session, placed on its own (§115), gets real
// Fable on the box account with Fable left, and keeps it. Before §116 the
// laptop rewrote its first turn to Opus and placed it on b-spent.
func TestAFableSubagentPlacedOnItsOwnIsRankedOnFableBeforeOpus(t *testing.T) {
	r := newFableRankRig(t, fableRankDefaultBox())
	r.requireOpusLeadsOnTheBox(t, subagentParent)
	derived := subagentSessionID(subagentParent, subagentAgentA)

	for turn := 1; turn <= 2; turn++ {
		if got := subagentE2ETurn(t, r.front, subagentParent, subagentFableTurn, subagentAgentA, nil); got.ServedBy != "b-fable" {
			t.Fatalf("the Fable subagent's turn %d %+v; want b-fable", turn, got)
		}
		r.requireBoxGot(t, "the Fable subagent's turn", derived, "b-fable", subagentFable)
	}
	if account, held := e2eHold(r.pool, derived); !held || account != "b-fable" {
		t.Fatalf("the subagent's hold is %q (%v); want b-fable", account, held)
	}
	if account, held := e2eHold(r.pool, subagentParent); !held || account != "b-spent" {
		t.Fatalf("the parent's hold is %q (%v); want b-spent", account, held)
	}
	awaitLogLines(t, r.laptop.logs, subagentMessage, 1)
	requireSubagentPlacedLine(t, r.laptop.logs.String(), subagentAgentA, agentclaude.OpusFeature, agentclaude.FableFeature, "b-fable", "box")
	r.requireNoSubstitution(t)
	r.requireNoRefusal(t)
}

// A session held on a box account that then refuses its Fable turn as spent
// (a forced switch, P8) goes to the account with Fable left, as Fable. Before
// §116 the re-rank rewrote it to Opus and own, which the Opus ranking put
// above b-fable, served it there for the rest of the session. b-held loses its
// week first, so it leads both rankings at the start.
func TestAForcedSwitchOffASpentFableAccountGoesWhereFableIsLeft(t *testing.T) {
	r := newFableRankRig(t, map[string][3]float64{"b-held": {0, 50, 50}, "b-fable": {50, 80, 70}})
	const sessionID = "forced"
	if got := subagentE2ETurn(t, r.front, sessionID, subagentFableTurn, "", nil); got.ServedBy != "b-held" {
		t.Fatalf("calibration: the first Fable turn %+v; want b-held", got)
	}
	r.box.upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		if account == "b-held" {
			e2eRejected(w)
			return true
		}
		return false
	})

	if got := subagentE2ETurn(t, r.front, sessionID, subagentFableTurn, "", nil); got.ServedBy != "b-fable" || got.Peer != "box" {
		t.Fatalf("the turn after b-held refused %+v; want b-fable on box", got)
	}
	turns := r.box.seen()
	if len(turns) != 3 || turns[1].Target != "b-held" || turns[1].Refused != selectacct.VerdictExhausted {
		t.Fatalf("box turns %+v; want the second targeted at b-held and refused exhausted, then one more", turns)
	}
	r.requireBoxGot(t, "the forced switch", sessionID, "b-fable", subagentFable)
	if got := subagentE2ETurn(t, r.front, sessionID, subagentFableTurn, "", nil); got.ServedBy != "b-fable" {
		t.Fatalf("the next turn %+v; want b-fable", got)
	}
	r.requireBoxGot(t, "the next turn", sessionID, "b-fable", subagentFable)
	r.requireNoSubstitution(t)
}

// A Fable turn own takes on its published Fable meter, but which Anthropic
// refuses as spent, gives up local failover with no other local account; the
// transport stage then sends it to the box account with Fable left, as Fable,
// before its Opus substitution. Before §116 that substitution ranked own
// against b-spent on the Opus pool and served the turn on b-spent as Opus.
// own, which counts double as the laptop's, comes before b-fable on the Fable pool and
// after b-spent on the Opus pool.
func TestAFableTurnALocalAccountRefusesGoesToAPeerWithFableBeforeOpus(t *testing.T) {
	now := time.Now()
	box := newE2EBox(t, map[string]string{"b-spent": fableRankUsage(now, [3]float64{10, 100, 50}), "b-fable": fableRankUsage(now, [3]float64{50, 20, 100})})
	laptop := newE2ELaptop(t, map[string]string{"own": fableRankUsage(now, [3]float64{50, 50, 150})}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	r := fableRankRig{laptop: laptop, box: box, pool: laptop.server.RemotePool, front: newProxyTestServer(t, laptop.server.Handler()).URL}
	r.requireOpusLeadsOnTheBox(t, "calibration")
	laptop.upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		e2eRejected(w)
		return true
	})

	// The transport stage answers with this daemon's own stamps (§31, left
	// open), so the first turn names no peer; the held second turn does.
	const sessionID = "refused-locally"
	for turn := 1; turn <= 2; turn++ {
		if got := subagentE2ETurn(t, r.front, sessionID, subagentFableTurn, "", nil); got.ServedBy != "b-fable" || (turn == 2 && got.Peer != "box") {
			t.Fatalf("Fable turn %d %+v; want b-fable on box", turn, got)
		}
		r.requireBoxGot(t, "the Fable turn", sessionID, "b-fable", subagentFable)
	}
	if hits := laptop.upstream.accounts(); len(hits) != 1 || hits[0] != "own" {
		t.Fatalf("the laptop's upstream saw %v; want own's one refused Fable attempt", hits)
	}
	if lines := e2eLogLines(laptop.logs, fableRankSubstitution); len(lines) != 0 {
		t.Fatalf("the laptop substituted Opus with Fable left on the box: %v", lines)
	}
	lines := e2eLogLines(laptop.logs, "local pool gave up; forwarded to remote pool")
	if len(lines) != 1 || lines[0]["stage"] != "remote_fable" {
		t.Fatalf("give-up lines %v; want one, at the remote_fable stage", lines)
	}
}

// The same refusal with no Fable left on the box: the Fable stage declines,
// since no peer account has Fable left and it never forwards untargeted, and
// the Opus substitution ranks own against the box on the Opus pool, as before
// §116, so b-spent serves the turn as Opus.
func TestWithNoFableAnywhereAFableTurnALocalAccountRefusesIsServedAsOpus(t *testing.T) {
	now := time.Now()
	box := newE2EBox(t, map[string]string{"b-spent": fableRankUsage(now, [3]float64{10, 100, 50}), "b-spent-2": fableRankUsage(now, [3]float64{50, 100, 60})})
	laptop := newE2ELaptop(t, map[string]string{"own": fableRankUsage(now, [3]float64{50, 50, 150})}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	r := fableRankRig{laptop: laptop, box: box, pool: laptop.server.RemotePool, front: newProxyTestServer(t, laptop.server.Handler()).URL}
	laptop.upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		e2eRejected(w)
		return true
	})

	if got := subagentE2ETurn(t, r.front, "refused-no-fable", subagentFableTurn, "", nil); got.ServedBy != "b-spent" {
		t.Fatalf("the Fable turn %+v; want b-spent", got)
	}
	r.requireBoxGot(t, "the Fable turn", "refused-no-fable", "b-spent", subagentOpus)
	if turns := box.seen(); len(turns) != 1 {
		t.Fatalf("box turns %+v; want only the Opus one", turns)
	}
	lines := e2eLogLines(laptop.logs, fableRankSubstitution)
	if len(lines) != 1 || lines[0]["stage"] != "transport" || lines[0]["served_by"] != "peer" {
		t.Fatalf("substitution lines %v; want one, at the transport stage, served by the peer", lines)
	}
}

// A held session whose box account refuses its Fable turn as spent, with Fable
// left only on a local account, moves there as Fable: the box is never sent
// the turn as Opus, since an account has Fable left.
func TestARefusedFableTurnWithFableLeftLocallyIsNotSentAsOpus(t *testing.T) {
	now := time.Now()
	box := newE2EBox(t, map[string]string{"b-held": fableRankUsage(now, [3]float64{0, 50, 40})})
	laptop := newE2ELaptop(t, map[string]string{"own": subagentUsage(now, 66, 100), "loc-fable": subagentUsage(now, 50, 80)},
		box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	front := newProxyTestServer(t, laptop.server.Handler()).URL
	const sessionID = "refused-local-fable"
	if got := subagentE2ETurn(t, front, sessionID, subagentFableTurn, "", nil); got.ServedBy != "b-held" {
		t.Fatalf("calibration: the first Fable turn %+v; want b-held", got)
	}
	box.upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		e2eRejected(w)
		return true
	})

	if got := subagentE2ETurn(t, front, sessionID, subagentFableTurn, "", nil); got.ServedBy != "loc-fable" || got.Pool != "local" {
		t.Fatalf("the turn after b-held refused %+v; want loc-fable", got)
	}
	for _, turn := range box.seen() {
		if !strings.Contains(turn.Body, `"model":"`+subagentFable) {
			t.Fatalf("the box was sent %+v; want only Fable turns", box.seen())
		}
	}
	if lines := e2eLogLines(laptop.logs, claudeFableAsOpusOnHeldMessage); len(lines) != 0 {
		t.Fatalf("logged %v with Fable left on loc-fable", lines)
	}
}

// With no Fable left on own or on the box, a Fable turn is rewritten to Opus
// and ranked on the Opus pool, as before §116: b-spent leads. Its next turns,
// which the client still sends as Fable, go to b-spent as Opus: the box is
// never sent a Fable turn it would refuse, and the session does not move.
func TestWithNoFableAnywhereAFableSessionIsServedAsOpusAndStays(t *testing.T) {
	r := newFableRankRig(t, map[string][3]float64{"b-spent": {10, 100, 50}, "b-spent-2": {50, 100, 60}})
	const sessionID = "no-fable"
	for turn := 1; turn <= 3; turn++ {
		if got := subagentE2ETurn(t, r.front, sessionID, subagentFableTurn, "", nil); got.ServedBy != "b-spent" || got.Peer != "box" {
			t.Fatalf("Fable turn %d %+v; want b-spent on box", turn, got)
		}
		r.requireBoxGot(t, "the Fable turn", sessionID, "b-spent", subagentOpus)
		if account, held := e2eHold(r.pool, sessionID); !held || account != "b-spent" {
			t.Fatalf("after turn %d the hold is %q (%v); want b-spent", turn, account, held)
		}
	}
	r.requireNoRefusal(t)
	if turns := r.box.seen(); len(turns) != 3 {
		t.Fatalf("box turns %+v; want one per client turn", turns)
	}
	lines := e2eLogLines(r.laptop.logs, fableRankSubstitution)
	if len(lines) == 0 || lines[0]["stage"] != "pool_selection" || lines[0]["to_model"] != subagentOpus || lines[0]["session"] != sessionID {
		t.Fatalf("substitution lines %v; want the first turn's, at pool_selection, to %s", lines, subagentOpus)
	}
	held := e2eLogLines(r.laptop.logs, claudeFableAsOpusOnHeldMessage)
	if len(held) != 2 {
		t.Fatalf("%d %q lines, want one for each held turn: %v", len(held), claudeFableAsOpusOnHeldMessage, held)
	}
	for _, line := range held {
		if line["session"] != sessionID || line["account"] != "b-spent" || line["remote"] != "box" || line["path"] != "pre_send" || line["to_model"] != subagentOpus {
			t.Fatalf("held-turn line %v; want b-spent on box, pre_send, to %s", line, subagentOpus)
		}
	}
}

// A daemon with no peers substitutes Opus on its own account, as before.
func TestAFableTurnOnADaemonWithNoPeersIsServedAsOpusLocally(t *testing.T) {
	laptop := newE2ELaptop(t, map[string]string{"own": subagentUsage(time.Now(), 66, 100)}, nil)
	front := newProxyTestServer(t, laptop.server.Handler())
	for turn := 1; turn <= 2; turn++ {
		if got := subagentE2ETurn(t, front.URL, "alone", subagentFableTurn, "", nil); got.ServedBy != "own" || got.Pool == "remote" {
			t.Fatalf("Fable turn %d %+v; want own", turn, got)
		}
	}
	lines := e2eLogLines(laptop.logs, fableRankSubstitution)
	if len(lines) != 2 || lines[0]["stage"] != "pool_selection" || lines[0]["account"] != "own" || lines[0]["to_model"] != subagentOpus {
		t.Fatalf("substitution lines %v; want one per turn, at pool_selection on own", lines)
	}
}

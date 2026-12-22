package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §118 on real Servers: the daemons' own usage sweeps measure the
// accounts, their own selection places each turn, and a box publishes its own
// verdicts. An account with its Fable meter read and unspent holds back
// (1 - used) x half its week, and an Opus or Sonnet turn goes to an account
// at or under that line only when every account that can take it is.

func setFableWeekHoldOnForTest(t *testing.T, on bool) {
	t.Helper()
	prev := selectacct.FableWeekHoldOn()
	selectacct.SetFableWeekHold(on)
	t.Cleanup(func() { selectacct.SetFableWeekHold(prev) })
}

// holdUsage is a daemon's usage endpoint as a guarded table, so a test can
// move an account's meters between turns: install it, change a reading, and
// remeasure.
type holdUsage struct {
	mu     sync.Mutex
	bodies map[string]string
}

func installHoldUsage(server Server, bodies map[string]string) *holdUsage {
	usage := &holdUsage{bodies: bodies}
	server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		name := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer tok-")
		usage.mu.Lock()
		body, ok := usage.bodies[name]
		usage.mu.Unlock()
		if !ok || strings.Contains(req.URL.Path, "/oauth/token") {
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	return usage
}

func (u *holdUsage) set(name, body string) {
	u.mu.Lock()
	u.bodies[name] = body
	u.mu.Unlock()
}

// remeasure makes the daemon's next sweep read every account live, and runs
// it: the cached readings are aged past their TTL first.
func (u *holdUsage) remeasure(t *testing.T, server Server) {
	t.Helper()
	ref := server.AccountRef
	ref.usageWindowsMu.Lock()
	for key, entry := range ref.usageWindows {
		entry.at = time.Now().Add(-usageWindowsTTL - time.Second)
		ref.usageWindows[key] = entry
	}
	ref.usageWindowsMu.Unlock()
	ref.InvalidateUsageStatusCache()
	e2eMeasure(t, server)
}

// newHoldLaptop is a daemon with the local accounts given (name -> week used,
// Fable used, in percent; both roll in 100 hours) and the peer given, or none.
func newHoldLaptop(t *testing.T, local map[string][2]float64, peer *RemotePool) (*e2eLaptop, *holdUsage, string) {
	t.Helper()
	now := time.Now()
	bodies := map[string]string{}
	for name, used := range local {
		bodies[name] = subagentUsage(now, used[0], used[1])
	}
	laptop := newE2ELaptop(t, bodies, peer)
	usage := installHoldUsage(laptop.server, bodies)
	usage.remeasure(t, laptop.server)
	return laptop, usage, newProxyTestServer(t, laptop.server.Handler()).URL
}

func newHoldBox(t *testing.T, accounts map[string][2]float64) (*e2eBox, *holdUsage) {
	t.Helper()
	now := time.Now()
	bodies := map[string]string{}
	for name, used := range accounts {
		bodies[name] = subagentUsage(now, used[0], used[1])
	}
	box := newE2EBox(t, bodies)
	usage := installHoldUsage(box.server, bodies)
	usage.remeasure(t, box.server)
	return box, usage
}

// The rule's smallest case. fable-left has 48% of its week left and its Fable
// meter untouched, so it holds back half its week and is under its line.
// fable-out has 20% left and 70% of its Fable meter used: it holds back 15%
// and has room. Ranked as before §118, an Opus turn goes to fable-left (0.48
// of its week against 0.20 x §65's 1.7).
func holdLocalPair() map[string][2]float64 {
	return map[string][2]float64{"fable-left": {52, 0}, "fable-out": {80, 70}}
}

// Rule 2: a new Opus or Sonnet session is not placed on an account at or
// under its line while another account can take it, and one log line says
// which account the hold kept it off. Red before §118: fable-left served it.
func TestANewOpusSessionIsKeptOffAnAccountAtItsFableLine(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	laptop, _, front := newHoldLaptop(t, holdLocalPair(), nil)
	for _, sessionID := range []string{"opus-new-1", "opus-new-2"} {
		if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "fable-out" {
			t.Fatalf("a new Opus session %s was served by %q; want fable-out, above its Fable line", sessionID, got.ServedBy)
		}
	}
	lines := e2eLogLines(laptop.logs, fableHoldKeptOffMessage)
	if len(lines) != 2 || lines[0]["kept_off"] != "fable-left" || lines[0]["to_account"] != "fable-out" {
		t.Fatalf("kept-off lines %v; want one per session, naming fable-left and fable-out", lines)
	}
}

// Rule 2's other half: the line never refuses. With the only other account
// spent, the held account takes the new session.
func TestANewOpusSessionTakesAHeldAccountWhenNoOtherCan(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	laptop, _, front := newHoldLaptop(t, map[string][2]float64{"fable-left": {52, 0}, "spent": {100, 70}}, nil)
	if got := subagentE2ETurn(t, front, "opus-alone", e2eModelTurn, "", nil); got.ServedBy != "fable-left" {
		t.Fatalf("a new Opus session was served by %q; want fable-left, the only account that can take it", got.ServedBy)
	}
	if lines := e2eLogLines(laptop.logs, fableHoldKeptOffMessage); len(lines) != 0 {
		t.Fatalf("kept-off lines %v for a turn the held account took", lines)
	}
}

// Rule 3, the measured case of 2026-11-30: one warm Opus session on an
// account whose Fable meter is untouched spends its week down to the line.
// Its next turn moves, once, to an account with room above its line, and
// stays there. Red before §118: the session stayed on fresh.
func TestAWarmOpusSessionLeavesAnAccountThatReachesItsFableLine(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	// fresh: 28% of its week used and 1% of its Fable meter, so it holds back
	// 49.5% and leads an Opus ranking. out: its Fable meter spent and a
	// quarter of its week left (0.25 x §65's 2 = 0.5 against fresh's 0.72).
	laptop, usage, front := newHoldLaptop(t, map[string][2]float64{"fresh": {28, 1}, "out": {75, 100}}, nil)
	const sessionID = "warm-opus"
	if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "fresh" {
		t.Fatalf("calibration: the session's first turn was served by %q; want fresh", got.ServedBy)
	}
	usage.set("fresh", subagentUsage(time.Now(), 51, 1))
	usage.remeasure(t, laptop.server)
	for turn := 2; turn <= 3; turn++ {
		if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "out" {
			t.Fatalf("turn %d of the warm session was served by %q; want out, once fresh reached its Fable line", turn, got.ServedBy)
		}
	}
	leaves := e2eLogLines(laptop.logs, fableHeldLeaveMessage)
	if len(leaves) != 1 || leaves[0]["account"] != "fresh" || leaves[0]["to_account"] != "out" {
		t.Fatalf("leave lines %v; want one, fresh to out", leaves)
	}
	moved := false
	for _, line := range e2eLogLines(laptop.logs, "session moved to another account; upstream prompt cache is cold") {
		moved = moved || (line["session"] == sessionID && line["move_reason"] == string(accountMoveFableHeld))
	}
	if !moved {
		t.Fatal("no move line with move_reason fable_held")
	}
}

// Rule 3 when no other account can take the turn: the warm session stays,
// is served, and nothing is logged at Info.
func TestAWarmOpusSessionStaysWhenNoOtherAccountCanTakeIt(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	laptop, usage, front := newHoldLaptop(t, map[string][2]float64{"fresh": {28, 1}, "spent": {100, 100}}, nil)
	const sessionID = "warm-alone"
	if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "fresh" {
		t.Fatalf("calibration: first turn served by %q; want fresh", got.ServedBy)
	}
	usage.set("fresh", subagentUsage(time.Now(), 51, 1))
	usage.remeasure(t, laptop.server)
	if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "fresh" {
		t.Fatalf("the warm session moved to %q with no other account to take it; want fresh", got.ServedBy)
	}
	if leaves := e2eLogLines(laptop.logs, fableHeldLeaveMessage); len(leaves) != 0 {
		t.Fatalf("leave lines %v; the session stayed", leaves)
	}
	if stays := e2eLogLines(laptop.logs, fableHeldStayMessage); len(stays) != 1 || stays[0]["level"] != "DEBUG" {
		t.Fatalf("stay lines %v; want one at Debug", stays)
	}
}

// Rule 7: a Haiku turn, a side request and a Fable turn of a warm session on
// a held account stay on it.
func TestTheFableLineMovesNoHaikuSideRequestOrFableTurn(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	laptop, usage, front := newHoldLaptop(t, map[string][2]float64{"fresh": {28, 1}, "out": {75, 100}}, nil)
	turns := map[string]string{
		"haiku": `{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"hi"}]}`,
		"fable": subagentFableTurn,
	}
	for name, body := range turns {
		if got := subagentE2ETurn(t, front, "warm-"+name, body, "", nil); got.ServedBy != "fresh" {
			t.Fatalf("calibration: the %s session's first turn was served by %q; want fresh", name, got.ServedBy)
		}
	}
	if got := subagentE2ETurn(t, front, "warm-side", e2eModelTurn, "", nil); got.ServedBy != "fresh" {
		t.Fatalf("calibration: the side request's session was placed on %q; want fresh", got.ServedBy)
	}
	usage.set("fresh", subagentUsage(time.Now(), 51, 1))
	usage.remeasure(t, laptop.server)
	for name, body := range turns {
		if got := subagentE2ETurn(t, front, "warm-"+name, body, "", nil); got.ServedBy != "fresh" {
			t.Fatalf("the warm %s session moved to %q; the line binds Opus and Sonnet turns only", name, got.ServedBy)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, front+"/v1/messages/count_tokens", strings.NewReader(e2eModelTurn))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", "warm-side")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(string(body), `"served_by":"fresh"`) {
		t.Fatalf("the side request was served %s; want fresh, its session's account", body)
	}
	if pinned := laptop.pinnedTo("warm-side"); pinned != "fresh" {
		t.Fatalf("the side request moved its session's pin to %q", pinned)
	}
}

// Rule 8: off, nothing is held: a new Opus session goes where it went before
// §118, a warm one stays, and usage-status publishes no hold.
func TestWithTheFableWeekHoldOffNothingIsHeld(t *testing.T) {
	setFableWeekHoldOnForTest(t, false)
	laptop, usage, front := newHoldLaptop(t, holdLocalPair(), nil)
	if got := subagentE2ETurn(t, front, "off-new", e2eModelTurn, "", nil); got.ServedBy != "fable-left" {
		t.Fatalf("switch off: a new Opus session was served by %q; want fable-left, as before §118", got.ServedBy)
	}
	usage.set("fable-left", subagentUsage(time.Now(), 60, 0))
	usage.remeasure(t, laptop.server)
	if got := subagentE2ETurn(t, front, "off-new", e2eModelTurn, "", nil); got.ServedBy != "fable-left" {
		t.Fatalf("switch off: the warm session moved to %q", got.ServedBy)
	}
	row := holdUsageRow(t, laptop.server, "fable-left")
	if row.Normalized.FableWeekHold != 0 || row.Normalized.NewSession == nil || row.Normalized.NewSession.FableHeld {
		t.Fatalf("switch off: usage-status published %+v; want no hold", row.Normalized)
	}
	if lines := e2eLogLines(laptop.logs, fableHoldKeptOffMessage); len(lines) != 0 {
		t.Fatalf("switch off: kept-off lines %v", lines)
	}
}

type holdStatusRow struct {
	ID         string `json:"id"`
	Normalized struct {
		FableWeekHold float64                       `json:"fable_week_hold"`
		NewSession    *selectacct.NewSessionVerdict `json:"new_session"`
	} `json:"normalized"`
}

func holdUsageRow(t *testing.T, server Server, id string) holdStatusRow {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, remotePoolUsagePath, nil)
	req.Header.Set("Authorization", "Bearer admin")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, req)
	var rows []holdStatusRow
	if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
		t.Fatalf("usage-status: %v: %s", err, recorder.Body.String())
	}
	for _, row := range rows {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("usage-status has no row %s: %s", id, recorder.Body.String())
	return holdStatusRow{}
}

// Rule 9: the usage-status row and the pool board say an account is held for
// Fable and by how much, and say nothing for one that is not.
func TestUsageStatusAndTheBoardSayAnAccountIsHeldForFable(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	laptop, _, _ := newHoldLaptop(t, holdLocalPair(), nil)
	held, free := holdUsageRow(t, laptop.server, "fable-left"), holdUsageRow(t, laptop.server, "fable-out")
	if held.Normalized.FableWeekHold != 0.5 || held.Normalized.NewSession == nil || !held.Normalized.NewSession.FableHeld ||
		!held.Normalized.NewSession.Eligible {
		t.Fatalf("fable-left's row %+v; want fable_week_hold 0.5, fable_held and eligible", held.Normalized)
	}
	if hold := free.Normalized.FableWeekHold; hold < 0.149 || hold > 0.151 || free.Normalized.NewSession == nil || free.Normalized.NewSession.FableHeld {
		t.Fatalf("fable-out's row %+v; want fable_week_hold 0.15, not held", free.Normalized)
	}
	rec := httptest.NewRecorder()
	laptop.server.handlePoolData(rec, loopbackRequest(http.MethodGet, "/_subrouter/pool.json", ""))
	var board poolBoard
	if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, row := range board.Rows {
		switch row.ID {
		case "fable-left":
			seen++
			if !row.FableHeld || row.FableWeekHold != 0.5 || !strings.Contains(row.StateNote, "held for Fable: 50% of its week") {
				t.Fatalf("board row fable-left %+v; want held for Fable at 50%%", row)
			}
		case "fable-out":
			seen++
			if row.FableHeld || strings.Contains(row.StateNote, "held for Fable") {
				t.Fatalf("board row fable-out %+v; want it not held", row)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("the board has %d of the two rows: %s", seen, rec.Body.String())
	}
}

// --- a box's accounts (rule 5) -------------------------------------------------

// holdBoxRig is a laptop whose one account cannot take an Opus turn (its week
// is spent), in front of a box with b-left, under its line and leading an
// Opus ranking as before §118, and b-out, with room above its line.
func newHoldBoxRig(t *testing.T, boxAccounts map[string][2]float64) (*e2eLaptop, *e2eBox, *holdUsage, string) {
	t.Helper()
	box, boxUsage := newHoldBox(t, boxAccounts)
	laptop, _, front := newHoldLaptop(t, map[string][2]float64{"own": {100, 100}}, box.newPool().WithName("box"))
	e2ePrime(t, laptop.server.RemotePool)
	return laptop, box, boxUsage, front
}

func holdBoxPair() map[string][2]float64 {
	return map[string][2]float64{"b-left": {52, 0}, "b-out": {80, 70}}
}

// Rule 5: the box computes the line for its own accounts and publishes
// fable_held, and the laptop ranks b-left below b-out for a new Opus session.
// Red before §118: the laptop sent it to b-left.
func TestABoxAccountAtItsFableLineIsKeptOffANewOpusSession(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	laptop, box, _, front := newHoldBoxRig(t, holdBoxPair())
	if verdict := box.verdict("b-left"); !verdict.FableHeld || !verdict.Eligible {
		t.Fatalf("calibration: the box's verdict on b-left %+v; want eligible and fable_held", verdict)
	}
	if got := subagentE2ETurn(t, front, "box-new", e2eModelTurn, "", nil); got.ServedBy != "b-out" || got.Peer != "box" {
		t.Fatalf("a new Opus session %+v; want b-out on box", got)
	}
	if turn := lastBoxTurn(t, box); turn.Target != "b-out" {
		t.Fatalf("the box got %+v; want a turn targeted at b-out", turn)
	}
	lines := e2eLogLines(laptop.logs, fableHoldKeptOffMessage)
	if len(lines) != 1 || lines[0]["kept_off"] != "box/b-left" || lines[0]["to_peer"] != "box" || lines[0]["to_account"] != "b-out" {
		t.Fatalf("kept-off lines %v; want one, box/b-left to b-out on box", lines)
	}
}

// Rule 5 with rule 2: when b-out is spent too, the laptop still targets the
// held b-left, and the box serves it: fable_held is not a refusal.
func TestABoxAccountAtItsFableLineTakesTheTurnWhenNoOtherCan(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	_, box, _, front := newHoldBoxRig(t, map[string][2]float64{"b-left": {52, 0}, "b-out": {100, 70}})
	if got := subagentE2ETurn(t, front, "box-alone", e2eModelTurn, "", nil); got.ServedBy != "b-left" || got.Peer != "box" {
		t.Fatalf("a new Opus session %+v; want b-left on box, the only account that can take it", got)
	}
	if turn := lastBoxTurn(t, box); turn.Target != "b-left" || turn.Refused != "" {
		t.Fatalf("the box got %+v; want b-left targeted and served", turn)
	}
}

// Rule 3 on a box: a warm Opus session held on b-fresh, whose week reaches
// its line, leaves for b-out once; the hold moves with it. Red before §118:
// it stayed held on b-fresh.
func TestAWarmSessionHeldOnABoxAccountLeavesWhenItReachesItsFableLine(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	laptop, box, boxUsage, front := newHoldBoxRig(t, map[string][2]float64{"b-fresh": {28, 1}, "b-out": {75, 100}})
	const sessionID = "box-warm"
	if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "b-fresh" {
		t.Fatalf("calibration: first turn %+v; want b-fresh", got)
	}
	boxUsage.set("b-fresh", subagentUsage(time.Now(), 51, 1))
	boxUsage.remeasure(t, box.server)
	e2eRefetch(t, laptop.server.RemotePool)
	for turn := 2; turn <= 3; turn++ {
		if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "b-out" {
			t.Fatalf("turn %d %+v; want b-out once b-fresh reached its Fable line", turn, got)
		}
	}
	if account, held := e2eHold(laptop.server.RemotePool, sessionID); !held || account != "b-out" {
		t.Fatalf("the hold is %q (%v); want b-out", account, held)
	}
	ended := 0
	for _, line := range e2eLogLines(laptop.logs, "remote pool hold ended") {
		if line["reason"] == sessionStateFableHeld && line["account"] == "b-fresh" {
			ended++
		}
	}
	if ended != 1 {
		t.Fatalf("%d hold-ended lines for b-fresh with reason fable_held; want 1", ended)
	}
	for _, turn := range box.seen() {
		if turn.Refused != "" {
			t.Fatalf("the box refused %+v", turn)
		}
	}
}

// Rule 3 on a box when nothing else can take the turn: the hold stays.
func TestAWarmSessionHeldOnABoxAccountStaysWhenNoOtherCanTakeIt(t *testing.T) {
	setFableWeekHoldOnForTest(t, true)
	laptop, box, boxUsage, front := newHoldBoxRig(t, map[string][2]float64{"b-fresh": {28, 1}, "b-spent": {100, 100}})
	const sessionID = "box-warm-alone"
	if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "b-fresh" {
		t.Fatalf("calibration: first turn %+v; want b-fresh", got)
	}
	boxUsage.set("b-fresh", subagentUsage(time.Now(), 51, 1))
	boxUsage.remeasure(t, box.server)
	e2eRefetch(t, laptop.server.RemotePool)
	if got := subagentE2ETurn(t, front, sessionID, e2eModelTurn, "", nil); got.ServedBy != "b-fresh" {
		t.Fatalf("the warm session moved %+v with no other account to take it; want b-fresh", got)
	}
	if account, held := e2eHold(laptop.server.RemotePool, sessionID); !held || account != "b-fresh" {
		t.Fatalf("the hold is %q (%v); want b-fresh", account, held)
	}
	if turn := lastBoxTurn(t, box); turn.Target != "b-fresh" {
		t.Fatalf("the box got %+v; want the held turn targeted at b-fresh", turn)
	}
	for _, line := range e2eLogLines(laptop.logs, "remote pool hold ended") {
		t.Fatalf("the hold on b-fresh ended (%v) with no other account to take the turn", line)
	}
}

// Rule 5's mixed builds. A box from before §118 publishes no fable_held, so
// the laptop ranks its accounts as before. A laptop that does not hold (from
// before §118, or with the switch off) targets the held b-left, and the box
// serves it, since fable_held is not part of eligible.
func TestADaemonOnEitherSideOfTheFableHoldKeepsWorking(t *testing.T) {
	t.Run("an old box", func(t *testing.T) {
		setFableWeekHoldOnForTest(t, true)
		box, _ := newHoldBox(t, holdBoxPair())
		old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != remotePoolUsagePath {
				box.serve(w, r)
				return
			}
			recorder := httptest.NewRecorder()
			plain := r.Clone(r.Context())
			plain.Header.Del("Accept-Encoding")
			box.serve(recorder, plain)
			var rows []map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
				t.Errorf("usage-status: %v", err)
				return
			}
			for _, row := range rows {
				normalized, _ := row["normalized"].(map[string]any)
				delete(normalized, "fable_week_hold")
				blocks := []any{normalized["new_session"]}
				if pools, ok := normalized["pools"].(map[string]any); ok {
					for _, pool := range pools {
						if entry, ok := pool.(map[string]any); ok {
							blocks = append(blocks, entry["new_session"])
						}
					}
				}
				for _, block := range blocks {
					if verdict, ok := block.(map[string]any); ok {
						delete(verdict, "fable_held")
					}
				}
			}
			body, _ := json.Marshal(rows)
			_, _ = w.Write(body)
		}))
		t.Cleanup(old.Close)
		_, _, front := newHoldLaptop(t, map[string][2]float64{"own": {100, 100}}, NewRemotePool(old.URL, "", "").WithName("box"))
		if got := subagentE2ETurn(t, front, "old-box", e2eModelTurn, "", nil); got.ServedBy != "b-left" {
			t.Fatalf("an old box: a new Opus session %+v; want b-left, ranked as before §118", got)
		}
	})
	t.Run("a decider that does not hold", func(t *testing.T) {
		// What a laptop from before §118, or with the switch off, sends: a
		// turn targeted at the held b-left while b-out has room.
		setFableWeekHoldOnForTest(t, true)
		box, _ := newHoldBox(t, holdBoxPair())
		got, err := e2eDoBody(t.Context(), box.srv.URL, "old-decider", e2eModelTurn, http.Header{
			remotePoolTargetAccountHeader: {"b-left"}, remotePoolHopHeader: {"1"},
		})
		if err != nil || got.Status != http.StatusOK || got.ServedBy != "b-left" {
			t.Fatalf("a turn targeted at the held b-left: %+v %v; want it served there", got, err)
		}
		if turn := lastBoxTurn(t, box); turn.Refused != "" {
			t.Fatalf("the box refused %+v", turn)
		}
	})
}

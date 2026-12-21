package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// PATCHES §115, §141: a Claude Code subagent is placed on its own, under "<session>:agent-<agent id>", and
// the main thread does not move. Owner, 2026-11-28: "yeah I would really like
// to have subagents placed separately!"

const (
	subagentParent  = "subagent-parent-session"
	subagentAgentA  = "a7f3e9c2b1d04e5f"
	subagentAgentB  = "b81d4c0e9a2f7736"
	subagentFable   = "claude-fable-5"
	subagentOpus    = claudeSubstituteOpusModel
	subagentHaiku   = "claude-haiku-4-5"
	subagentMessage = "claude subagent placed on its own"
)

// setSubagentOwnPlacementForTest sets §115's switch for one test and puts the
// previous value back after it.
func setSubagentOwnPlacementForTest(t *testing.T, on bool) {
	t.Helper()
	prev := SubagentOwnPlacement()
	SetSubagentOwnPlacement(on)
	t.Cleanup(func() { SetSubagentOwnPlacement(prev) })
}

// subagentScore is one local Claude account: its Fable and Opus pools and its
// account-wide windows (which Haiku and Sonnet rank on) at the given headroom.
func subagentScore(id string, fable, opus, wide float64) selectacct.Score {
	pool := func(headroom float64) selectacct.Score {
		return selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Headroom: headroom, ShortHeadroom: headroom}
	}
	return selectacct.Score{
		AccountID: id, Provider: accounts.ProviderClaude, Fresh: true, Headroom: wide, ShortHeadroom: wide,
		ModelScores: map[string]selectacct.Score{
			selectacct.ModelKey(agentclaude.FableFeature): pool(fable),
			selectacct.ModelKey(agentclaude.OpusFeature):  pool(opus),
		},
	}
}

// subagentLaptop is a daemon with local Claude accounts and no peer. Its
// upstream records each turn as "account:model" and answers naming the
// account.
type subagentLaptop struct {
	server Server
	store  *session.Store
	path   string
	logs   *syncBuffer
	mu     sync.Mutex
	served []string
}

func newSubagentLaptop(t *testing.T, scores ...selectacct.Score) *subagentLaptop {
	t.Helper()
	laptop := &subagentLaptop{logs: &syncBuffer{}, path: filepath.Join(t.TempDir(), "sessions.json")}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &payload)
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		laptop.mu.Lock()
		laptop.served = append(laptop.served, account+":"+payload.Model)
		laptop.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg","served_by":"`+account+`"}`)
	}))
	t.Cleanup(upstream.Close)
	store, err := session.NewStore(laptop.path)
	if err != nil {
		t.Fatal(err)
	}
	var list []accounts.Account
	for _, score := range scores {
		list = append(list, accounts.Account{ID: score.AccountID, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + score.AccountID})
	}
	active := NewActiveSessions()
	active.startedAt = time.Now().Add(-3 * time.Hour)
	laptop.store = store
	laptop.server = Server{
		ClaudeUpstream: mustURL(t, upstream.URL),
		Accounts:       list,
		Sessions:       store,
		ActiveSessions: active,
		SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			return account, nil
		},
		AdminToken:   "admin",
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.NewJSONHandler(laptop.logs, nil)),
	}
	return laptop
}

func (l *subagentLaptop) upstreamTurns() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.served...)
}

// subagentTurn posts one turn of the parent session to url and returns the
// account that served it; a non-empty agentID makes it a subagent's.
func subagentTurn(t *testing.T, url, sessionID, model, agentID string) string {
	t.Helper()
	got := fablePinTurnAt(url, sessionID, model, agentID)
	if got.err != nil || got.status != http.StatusOK {
		t.Fatalf("%s turn (agent %q): %+v", model, agentID, got)
	}
	return got.servedBy
}

// pinOf is the account a session is pinned to in store, "" for none.
func pinOf(store *session.Store, sessionID string) string {
	assignment, _ := store.Get("claude", sessionID)
	return assignment.AccountID
}

func requireNoSubagentRecord(t *testing.T, store *session.Store, agentID string) {
	t.Helper()
	if assignment, ok := store.Get("claude", subagentSessionID(subagentParent, agentID)); ok {
		t.Fatalf("the subagent has a record of its own: %+v", assignment)
	}
}

// requireSubagentPlacedLine checks the one "placed on its own" line of agentID.
func requireSubagentPlacedLine(t *testing.T, logs, agentID, mainModel, model, account, remote string) {
	t.Helper()
	var mine []map[string]any
	for _, line := range fablePinLogLines(logs, subagentMessage) {
		if line["agent_id"] == agentID {
			mine = append(mine, line)
		}
	}
	if len(mine) != 1 {
		t.Fatalf("%d %q lines for %s, want 1:\n%s", len(mine), subagentMessage, agentID, logs)
	}
	line := mine[0]
	var wantRemote any = remote
	if remote == "" {
		wantRemote = nil
	}
	if line["level"] != "INFO" || line["agent"] != "claude" || line["session"] != subagentParent ||
		line["agent_type"] != "workflow-subagent" || line["main_model"] != mainModel || line["model"] != model ||
		line["subagent_session"] != subagentSessionID(subagentParent, agentID) ||
		line["account"] != account || line["remote"] != wantRemote {
		t.Fatalf("log line %v; want INFO for %s, main model %s, model %s, account %s, remote %q", line, agentID, mainModel, model, account, remote)
	}
}

func requireNoSubagentPlacedLine(t *testing.T, logs string) {
	t.Helper()
	if lines := fablePinLogLines(logs, subagentMessage); len(lines) != 0 {
		t.Fatalf("logged %q: %v", subagentMessage, lines)
	}
}

// fableOpusLaptop: one has Fable left and little Opus, two the reverse. A
// Fable ranking prefers one, an Opus ranking two.
func fableOpusLaptop(t *testing.T) *subagentLaptop {
	return newSubagentLaptop(t, subagentScore("one", 0.9, 0.2, 1), subagentScore("two", 0.2, 0.9, 1))
}

// A Fable session pinned locally: its Opus subagent is served on the account
// the Opus ranking prefers, keeps it, and the main thread stays on its own.
// When the main model later changes to Opus, the placed subagent stays put.
func TestAnOpusSubagentOfAFableSessionIsPlacedOnItsOwnLocally(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	laptop := fableOpusLaptop(t)
	front := newProxyTestServer(t, laptop.server.Handler())

	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
		t.Fatalf("calibration: the main thread's Fable turn was served by %q, want one", got)
	}
	steps := []struct{ name, model, agent, want string }{
		{"subagent's first opus turn", subagentOpus, subagentAgentA, "two"},
		{"main thread's next turn", subagentFable, "", "one"},
		{"subagent's second turn", subagentOpus, subagentAgentA, "two"},
	}
	for _, step := range steps {
		if got := subagentTurn(t, front.URL, subagentParent, step.model, step.agent); got != step.want {
			t.Fatalf("%s served by %q, want %s; upstream saw %v", step.name, got, step.want, laptop.upstreamTurns())
		}
	}
	want := []string{"one:" + subagentFable, "two:" + subagentOpus, "one:" + subagentFable, "two:" + subagentOpus}
	if got := laptop.upstreamTurns(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("upstream saw %v, want %v", got, want)
	}
	derived := subagentSessionID(subagentParent, subagentAgentA)
	if parent, subagent := pinOf(laptop.store, subagentParent), pinOf(laptop.store, derived); parent != "one" || subagent != "two" {
		t.Fatalf("pins: parent %q, subagent %q; want one and two", parent, subagent)
	}
	requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentA, agentclaude.FableFeature, agentclaude.OpusFeature, "two", "")

	// /_subrouter/sessions: the subagent's own row, and the parent's filter
	// still answers with the parent's row alone.
	rows := e2eSessionRows(t, laptop.server)
	sub := e2eSessionRowsFor(rows, "claude", derived)
	if len(sub) != 1 || sub[0]["account_id"] != "two" || sub[0]["served_by"] != "local" ||
		sub[0]["parent_session_id"] != subagentParent || sub[0]["agent_id"] != subagentAgentA {
		t.Fatalf("subagent rows %v; want one on two, naming its parent and agent id", sub)
	}
	filtered := subagentSessionRows(t, laptop.server, subagentParent)
	if len(filtered) != 1 || filtered[0]["session_id"] != subagentParent || filtered[0]["account_id"] != "one" ||
		filtered[0]["parent_session_id"] != nil || filtered[0]["agent_id"] != nil {
		t.Fatalf("?session_id=%s rows %v; want exactly the parent's, on one", subagentParent, filtered)
	}

	// The main model changes to the subagent's model: the subagent was placed
	// on its own and stays there. §114's release is off here, so the main
	// thread keeps one, and a subagent that rode with its session again would
	// be served there.
	withReleaseOnModelChange(t, false)
	if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, ""); got != "one" {
		t.Fatalf("calibration: with the release off, the main thread's Opus turn was served by %q, want one", got)
	}
	if model, _ := laptop.server.sessionMainModel("claude", subagentParent); model != agentclaude.OpusFeature {
		t.Fatalf("calibration: main model %q, want %s", model, agentclaude.OpusFeature)
	}
	if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, subagentAgentA); got != "two" {
		t.Fatalf("after the main model became Opus, the placed subagent was served by %q, want two", got)
	}
}

// subagentSessionRows reads /_subrouter/sessions?session_id=id.
func subagentSessionRows(t *testing.T, server Server, sessionID string) []map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/_subrouter/sessions?session_id="+sessionID, nil)
	req.Header.Set("Authorization", "Bearer admin")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, req)
	var rows []map[string]any
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &rows) != nil {
		t.Fatalf("GET /_subrouter/sessions?session_id=%s = %d: %s", sessionID, recorder.Code, recorder.Body.String())
	}
	return rows
}

// Two subagents of one session are placed independently: each is ranked when
// it starts, and each keeps its own account on its next turn. When the first
// one's pin goes cold, its next turn is ranked again like any cold session.
func TestTwoSubagentsOfOneSessionArePlacedIndependently(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	laptop := newSubagentLaptop(t, subagentScore("one", 0.9, 0.2, 1), subagentScore("two", 0.2, 0.9, 1), subagentScore("three", 0.2, 0.1, 1))
	front := newProxyTestServer(t, laptop.server.Handler())
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
		t.Fatalf("calibration: main thread served by %q, want one", got)
	}
	if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, subagentAgentA); got != "two" {
		t.Fatalf("subagent A served by %q, want two", got)
	}
	// Three now has the most Opus left.
	laptop.server.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{
		subagentScore("one", 0.9, 0.2, 1), subagentScore("two", 0.2, 0.3, 1), subagentScore("three", 0.2, 0.9, 1),
	}))
	for _, step := range []struct{ agent, want string }{
		{subagentAgentB, "three"}, {subagentAgentA, "two"}, {subagentAgentB, "three"},
	} {
		if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, step.agent); got != step.want {
			t.Fatalf("subagent %s served by %q, want %s; upstream saw %v", step.agent, got, step.want, laptop.upstreamTurns())
		}
	}
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
		t.Fatalf("main thread served by %q, want one", got)
	}
	requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentA, agentclaude.FableFeature, agentclaude.OpusFeature, "two", "")
	requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentB, agentclaude.FableFeature, agentclaude.OpusFeature, "three", "")

	// A's pin goes cold: its next turn is ranked again, onto three, and it
	// was placed before, so nothing more is logged.
	markIdle(laptop.server.ActiveSessions, subagentSessionID(subagentParent, subagentAgentA), warmSessionIdleTTL+time.Minute)
	if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, subagentAgentA); got != "three" {
		t.Fatalf("subagent A, cold, served by %q, want three", got)
	}
	requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentA, agentclaude.FableFeature, agentclaude.OpusFeature, "two", "")
}

// A subagent on its session's main model is placed on its own too: it has a
// conversation of its own, so the session's account holds nothing for it. When
// every session and subagent moved to one model, a session's whole fan-out
// rode on one account (PATCHES §141).
func TestASameModelSubagentIsPlacedOnItsOwn(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	laptop := fableOpusLaptop(t)
	front := newProxyTestServer(t, laptop.server.Handler())
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
		t.Fatalf("calibration: main thread served by %q, want one", got)
	}
	// Two has the most Fable now, so that is where a new session goes.
	laptop.server.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{
		subagentScore("one", 0.3, 0.2, 1), subagentScore("two", 0.9, 0.9, 1),
	}))
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, subagentAgentA); got != "two" {
		t.Fatalf("a Fable subagent of a Fable session was served by %q, want two", got)
	}
	requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentA, agentclaude.FableFeature, agentclaude.FableFeature, "two", "")
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
		t.Fatalf("the main thread's next turn was served by %q, want one", got)
	}
}

// A fork starts from its session's own prompt, which is cached on the
// session's account, so it rides on the session.
func TestAForkRidesOnItsSession(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	laptop := fableOpusLaptop(t)
	front := newProxyTestServer(t, laptop.server.Handler())
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
		t.Fatalf("calibration: main thread served by %q, want one", got)
	}
	laptop.server.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{
		subagentScore("one", 0.3, 0.2, 1), subagentScore("two", 0.9, 0.9, 1),
	}))
	got := subagentKindTurnAt(front.URL, subagentParent, subagentFable, subagentAgentA, "fork")
	if got.err != nil || got.status != http.StatusOK || got.servedBy != "one" {
		t.Fatalf("a fork was answered %d by %q (%v), want one", got.status, got.servedBy, got.err)
	}
	requireNoSubagentRecord(t, laptop.store, subagentAgentA)
	requireNoSubagentPlacedLine(t, laptop.logs.String())
}

// fableSpentPinnedLaptop is fablePinLocalLaptop with an admin token: the
// session pinned, warm, to one (Fable spent, Opus healthy); two has Fable.
func fableSpentPinnedLaptop(t *testing.T) (Server, *[]string, *syncBuffer) {
	t.Helper()
	server, served, logs := fablePinLocalLaptop(t, nil, true)
	server.AdminToken = "admin"
	return server, served, logs
}

// A session with no main model recorded: the subagent rides on it, and §71
// still serves its Fable turn as Opus on the Fable-spent pinned account.
func TestASubagentOfASessionWithNoMainModelRidesOnIt(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	server, served, logs := fableSpentPinnedLaptop(t)
	if _, recorded := server.sessionMainModel("claude", fablePinSession); recorded {
		t.Fatal("calibration: the session has a main model")
	}
	status, servedBy := postFablePinTurn(t, server.Handler(), fablePinSession, subagentFable, fablePinAgentID)
	if status != http.StatusOK || servedBy != "one" || len(*served) != 1 || (*served)[0] != "one:"+subagentOpus {
		t.Fatalf("status %d served by %q (upstream saw %v); want one serving %s", status, servedBy, *served, subagentOpus)
	}
	if _, ok := server.Sessions.Get("claude", subagentSessionID(fablePinSession, fablePinAgentID)); ok {
		t.Fatal("the subagent has a record of its own")
	}
	requireFablePinLog(t, logs.String(), "local_pin", "", "one")
	requireNoSubagentPlacedLine(t, logs.String())
}

// A Fable subagent of an Opus session pinned to a Fable-spent account gets
// real Fable on the account with Fable left; the main thread stays.
func TestAFableSubagentOfAnOpusSessionGetsRealFableLocally(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	server, served, logs := fableSpentPinnedLaptop(t)
	front := newProxyTestServer(t, server.Handler())
	if got := subagentTurn(t, front.URL, fablePinSession, subagentOpus, ""); got != "one" {
		t.Fatalf("calibration: the main thread's Opus turn was served by %q, want one", got)
	}
	if got := subagentTurn(t, front.URL, fablePinSession, subagentFable, fablePinAgentID); got != "two" {
		t.Fatalf("the Fable subagent was served by %q (upstream saw %v), want two", got, *served)
	}
	if got := subagentTurn(t, front.URL, fablePinSession, subagentOpus, ""); got != "one" {
		t.Fatalf("the main thread's next turn was served by %q, want one", got)
	}
	want := "one:" + subagentOpus + " two:" + subagentFable + " one:" + subagentOpus
	if got := strings.Join(*served, " "); got != want {
		t.Fatalf("upstream saw %s, want %s", got, want)
	}
	if lines := fablePinLogLines(logs.String(), fablePinLogMessage); len(lines) != 0 {
		t.Fatalf("§71 rewrote a subagent placed on its own: %v", lines)
	}
	if pin, _ := server.Sessions.Get("claude", subagentSessionID(fablePinSession, fablePinAgentID)); pin.AccountID != "two" {
		t.Fatalf("subagent pinned to %q, want two", pin.AccountID)
	}
	if pin, _ := server.Sessions.Get("claude", fablePinSession); pin.AccountID != "one" {
		t.Fatalf("parent pinned to %q, want one", pin.AccountID)
	}
	lines := fablePinLogLines(logs.String(), subagentMessage)
	if len(lines) != 1 || lines[0]["session"] != fablePinSession || lines[0]["main_model"] != agentclaude.OpusFeature ||
		lines[0]["model"] != agentclaude.FableFeature || lines[0]["account"] != "two" {
		t.Fatalf("placed lines %v; want one naming two", lines)
	}
}

// A Fable subagent placed on its own is its own session: when its account's
// Fable meter is spent, its next turn moves to Fable elsewhere, as any
// session's would; §71's rewrite, which keeps a session on its account as
// Opus, is for a subagent riding on its session.
func TestAPlacedFableSubagentWhoseFableIsSpentMovesAsFable(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	laptop := newSubagentLaptop(t, subagentScore("one", 0, 0.9, 1), subagentScore("two", 0.9, 0.9, 1), subagentScore("three", 0.5, 0.9, 1))
	if _, err := laptop.store.Put("claude", subagentParent, "one", ""); err != nil {
		t.Fatal(err)
	}
	markIdle(laptop.server.ActiveSessions, subagentParent, 2*time.Minute)
	front := newProxyTestServer(t, laptop.server.Handler())
	if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, ""); got != "one" {
		t.Fatalf("calibration: the main thread's Opus turn was served by %q, want one", got)
	}
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, subagentAgentA); got != "two" {
		t.Fatalf("calibration: the Fable subagent was served by %q, want two", got)
	}
	laptop.server.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{
		subagentScore("one", 0, 0.9, 1), subagentScore("two", 0, 0.9, 1), subagentScore("three", 0.5, 0.9, 1),
	}))
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, subagentAgentA); got != "three" {
		t.Fatalf("the placed subagent, its Fable spent, was served by %q (upstream saw %v), want three as Fable", got, laptop.upstreamTurns())
	}
	if turns := laptop.upstreamTurns(); turns[len(turns)-1] != "three:"+subagentFable {
		t.Fatalf("upstream saw %v; want real Fable on three", turns)
	}
	if lines := fablePinLogLines(laptop.logs.String(), fablePinLogMessage); len(lines) != 0 {
		t.Fatalf("§71 rewrote a subagent placed on its own: %v", lines)
	}
}

// Switched off, both cases above behave as before §115: the subagent rides on
// its session, §71 rewrites, and nothing of the subagent's own is recorded.
func TestSubagentOwnPlacementSwitchedOffRidesOnTheSession(t *testing.T) {
	setSubagentOwnPlacementForTest(t, false)
	t.Run("opus subagent of a fable session", func(t *testing.T) {
		laptop := fableOpusLaptop(t)
		front := newProxyTestServer(t, laptop.server.Handler())
		if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
			t.Fatalf("calibration: main thread served by %q, want one", got)
		}
		if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, subagentAgentA); got != "one" {
			t.Fatalf("switched off, the Opus subagent was served by %q, want one", got)
		}
		requireNoSubagentRecord(t, laptop.store, subagentAgentA)
		requireNoSubagentPlacedLine(t, laptop.logs.String())
	})
	t.Run("fable subagent of an opus session", func(t *testing.T) {
		server, served, logs := fableSpentPinnedLaptop(t)
		front := newProxyTestServer(t, server.Handler())
		if got := subagentTurn(t, front.URL, fablePinSession, subagentOpus, ""); got != "one" {
			t.Fatalf("calibration: main thread served by %q, want one", got)
		}
		if got := subagentTurn(t, front.URL, fablePinSession, subagentFable, fablePinAgentID); got != "one" || (*served)[1] != "one:"+subagentOpus {
			t.Fatalf("switched off, the Fable subagent was served by %q (upstream saw %v), want one as Opus", got, *served)
		}
		if _, ok := server.Sessions.Get("claude", subagentSessionID(fablePinSession, fablePinAgentID)); ok {
			t.Fatal("the subagent has a record of its own")
		}
		requireFablePinLog(t, logs.String(), "local_pin", "", "one")
		requireNoSubagentPlacedLine(t, logs.String())
	})
}

// A Haiku subagent: no session's main model is Haiku, so it is placed on its
// own, ranked on the other pool: the account-wide windows (PATCHES §130). The
// placement line names the pool.
func TestAHaikuSubagentIsPlacedOnTheAccountWideWindows(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	laptop := newSubagentLaptop(t, subagentScore("one", 0.9, 0.9, 0.3), subagentScore("two", 0.2, 0.2, 0.9))
	front := newProxyTestServer(t, laptop.server.Handler())
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
		t.Fatalf("calibration: main thread served by %q, want one", got)
	}
	if got := subagentTurn(t, front.URL, subagentParent, subagentHaiku, subagentAgentA); got != "two" {
		t.Fatalf("the Haiku subagent was served by %q, want two", got)
	}
	if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
		t.Fatalf("the main thread's next turn was served by %q, want one", got)
	}
	requireSubagentPlacedLine(t, laptop.logs.String(), subagentAgentA, agentclaude.FableFeature, agentclaude.OtherFeature, "two", "")
}

// The derived key reaches a peer intact through X-Subrouter-Session, an
// all-digit agent id included; an agent id that cannot be part of a key rides
// on its session.
func TestSubagentSessionIDSurvivesTheWireAndOnlyPlaceableIDsArePlaced(t *testing.T) {
	for _, agentID := range []string{subagentAgentA, "12345", "a.b_c-D"} {
		derived := subagentSessionID(subagentParent, agentID)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
		req.Header.Set("X-Subrouter-Session", derived)
		if got := session.ExtractID(req, 1<<20); got != derived {
			t.Fatalf("ExtractID(%q) = %q", derived, got)
		}
		if parent, id, ok := subagentOfSession(derived); !ok || parent != subagentParent || id != agentID {
			t.Fatalf("subagentOfSession(%q) = %q, %q, %v", derived, parent, id, ok)
		}
	}
	// Calibration: a bare ":digits" suffix is cut, which is why the id has a prefix.
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("X-Subrouter-Session", subagentParent+":12345")
	if got := session.ExtractID(req, 1<<20); got != subagentParent {
		t.Fatalf("calibration: ExtractID kept %q", got)
	}
	for _, id := range []string{subagentParent, subagentParent + ":agent-", ":agent-x", subagentParent + ":agent-a:b", subagentParent + ":agent-a b"} {
		if _, _, ok := subagentOfSession(id); ok {
			t.Fatalf("subagentOfSession(%q) parsed", id)
		}
	}

	setSubagentOwnPlacementForTest(t, true)
	for _, agentID := range []string{"a:b", "a b", strings.Repeat("x", 129)} {
		laptop := fableOpusLaptop(t)
		front := newProxyTestServer(t, laptop.server.Handler())
		if got := subagentTurn(t, front.URL, subagentParent, subagentFable, ""); got != "one" {
			t.Fatalf("calibration: main thread served by %q, want one", got)
		}
		if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, agentID); got != "one" {
			t.Fatalf("agent id %q: served by %q, want one, riding on the session", agentID, got)
		}
		for _, assignment := range laptop.store.All() {
			if assignment.SessionID != subagentParent {
				t.Fatalf("agent id %q left a record %+v", agentID, assignment)
			}
		}
		requireNoSubagentPlacedLine(t, laptop.logs.String())
	}
	// Calibration: 128 characters is placed.
	laptop := fableOpusLaptop(t)
	front := newProxyTestServer(t, laptop.server.Handler())
	subagentTurn(t, front.URL, subagentParent, subagentFable, "")
	if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, strings.Repeat("x", 128)); got != "two" {
		t.Fatalf("calibration: a 128-character agent id was served by %q, want two", got)
	}
}

// A subagent's record is pruned like any cold session's when the store is
// over its cap.
func TestASubagentRecordIsPrunedLikeAnyColdSession(t *testing.T) {
	setSubagentOwnPlacementForTest(t, true)
	laptop := fableOpusLaptop(t)
	front := newProxyTestServer(t, laptop.server.Handler())
	subagentTurn(t, front.URL, subagentParent, subagentFable, "")
	if got := subagentTurn(t, front.URL, subagentParent, subagentOpus, subagentAgentA); got != "two" {
		t.Fatalf("calibration: subagent served by %q, want two", got)
	}
	derived := subagentSessionID(subagentParent, subagentAgentA)

	// The file as a later process finds it: the subagent and a plain session
	// last used two hours ago, and a cap's worth of sessions used since.
	body, err := os.ReadFile(laptop.path)
	if err != nil {
		t.Fatal(err)
	}
	records := map[string]session.Assignment{}
	if err := json.Unmarshal(body, &records); err != nil {
		t.Fatal(err)
	}
	cold := time.Now().UTC().Add(-2 * time.Hour)
	subagent, ok := records[session.ScopedSessionKey("claude", derived)]
	if !ok || subagent.AccountID != "two" {
		t.Fatalf("calibration: the file holds no subagent record: %s", body)
	}
	subagent.CreatedAt, subagent.UpdatedAt = cold, cold
	records[session.ScopedSessionKey("claude", derived)] = subagent
	records[session.ScopedSessionKey("claude", "cold-plain")] = session.Assignment{AgentType: "claude", SessionID: "cold-plain", AccountID: "one", CreatedAt: cold, UpdatedAt: cold}
	recent := time.Now().UTC().Add(-time.Minute)
	for i := 0; i < session.MaxRetainedAssignments; i++ {
		id := "recent-" + strconv.Itoa(i)
		records[session.ScopedSessionKey("claude", id)] = session.Assignment{AgentType: "claude", SessionID: id, AccountID: "one", CreatedAt: recent, UpdatedAt: recent}
	}
	body, err = json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(laptop.path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	restarted, err := session.NewStore(laptop.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := restarted.Get("claude", "cold-plain"); ok {
		t.Fatal("calibration: the cold plain session was kept")
	}
	if assignment, ok := restarted.Get("claude", derived); ok {
		t.Fatalf("the cold subagent record was kept: %+v", assignment)
	}
	if _, ok := restarted.Get("claude", "recent-0"); !ok {
		t.Fatal("calibration: a recent session was pruned")
	}
}

package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// The choice between machines (PATCHES §31, owner rules P1-P9), through Server.Handler()
// against a made-up box. Its offers come from the real scheduler over its own scores and
// counts, never from booleans written by hand.

// --- the peer: a box that publishes verdicts and honours targets ----------

type boxAccount struct {
	Score selectacct.Score
	// Live is the box's own live-session count for the account: exactly what
	// the laptop cannot see, and what 2026-09-27 turned on.
	Live int
}

type boxTurn struct {
	Target  string
	Session string
	Body    string
	Status  int
	Served  string
}

type contractBox struct {
	mu       sync.Mutex
	accounts []boxAccount
	// substitute is where it serves a turn that names no account.
	substitute string
	// refuse: accounts this box refuses on a targeted turn whatever its
	// published verdict said (it changed between the publish and the request).
	refuse map[string]string
	// declineUntargeted answers an untargeted turn with a 503, as a box
	// whose own pool is spent does.
	declineUntargeted bool
	// turnStatus answers every turn with this status (transient adds
	// X-Subrouter-Transient).
	turnStatus    int
	turnTransient bool
	// usageDelay stalls the usage endpoint (a slow or blackholed peer).
	usageDelay time.Duration
	// pins: the box's own session -> account pins, for "continuing".
	pins   map[string]string
	turns  []boxTurn
	placed placedTurns
	// checks counts the health checks the box answered; they are not turns.
	checks atomic.Int64
	pool   *RemotePool
	srv    *httptest.Server
	// provider is the box's accounts' provider; empty is Claude.
	provider accounts.Provider
}

func (b *contractBox) accountProvider() accounts.Provider {
	if b.provider == "" {
		return accounts.ProviderClaude
	}
	return b.provider
}

func newContractBox(t *testing.T, accounts ...boxAccount) *contractBox {
	t.Helper()
	box := &contractBox{accounts: accounts, refuse: map[string]string{}, pins: map[string]string{}}
	box.srv = httptest.NewServer(http.HandlerFunc(box.serve))
	t.Cleanup(box.srv.Close)
	box.pool = boxOf(config.Box{Address: box.srv.URL})
	return box
}

// scheduler is the box's own selection view: its scores and its live counts.
func (b *contractBox) scheduler() selectacct.Scheduler {
	scores := make([]selectacct.Score, 0, len(b.accounts))
	live := map[string]int{}
	for _, a := range b.accounts {
		score := a.Score
		score.Provider = b.accountProvider()
		scores = append(scores, score)
		live[selectacct.ScoreKey(score.Provider, score.AccountID)] = a.Live
	}
	return selectacct.NewScheduler(scores).WithBudgets(budgetsOf(scores, time.Now())).WithLiveSessionCounts(live)
}

func (b *contractBox) known(id string) bool {
	for _, a := range b.accounts {
		if a.Score.AccountID == id {
			return true
		}
	}
	return false
}

func (b *contractBox) usageBody() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	scheduler := b.scheduler()
	rows := make([]map[string]any, 0, len(b.accounts))
	for _, a := range b.accounts {
		s := a.Score
		normalized := map[string]any{
			"headroom": s.Headroom, "short_headroom": s.ShortHeadroom, "fresh": true,
			"weekly_headroom": s.WeeklyHeadroom, "seconds_to_weekly_reset": s.WeeklyResetAt.Sub(now).Seconds(),
		}
		if s.ShortWindowSeconds > 0 {
			normalized["short_window_seconds"] = s.ShortWindowSeconds
			normalized["seconds_to_short_reset"] = s.ShortResetAfterSeconds
		}
		if s.WeeklyUnstarted {
			normalized["weekly_unstarted"] = true
		}
		normalized["new_session"] = scheduler.NewSessionVerdict(b.accountProvider(), s.AccountID, now)
		rows = append(rows, map[string]any{
			"id": s.AccountID, "provider": string(b.accountProvider()), "auth_mode": "oauth",
			"auth_checked": true, "auth_valid": true, "normalized": normalized,
			"windows": windowsOf(s, now), "usage_fetched_at": now,
		})
	}
	body, _ := json.Marshal(rows)
	return body
}

func (b *contractBox) serve(w http.ResponseWriter, r *http.Request) {
	if answeredOffers(w, r, b.usageBody) {
		return
	}
	if answeredHealth(w, r) {
		b.checks.Add(1)
		return
	}
	if r.URL.Path == remotePoolUsagePath {
		b.mu.Lock()
		delay := b.usageDelay
		b.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		_, _ = w.Write(b.usageBody())
		return
	}
	if !b.placed.asked(w, r, func(w http.ResponseWriter, r *http.Request) { b.turn(w, r, true) }) {
		b.turn(w, r, false)
	}
}

// turn is what the box does with a turn, and says to the question whether it takes one.
func (b *contractBox) turn(w http.ResponseWriter, r *http.Request, asked bool) {
	body, _ := io.ReadAll(r.Body)
	target := b.placed.of(r)
	sessionID := turnsChat(r)
	b.mu.Lock()
	defer b.mu.Unlock()
	turn := boxTurn{Target: target, Session: sessionID, Body: string(body)}
	record := func(status int, served string) {
		if turn.Status, turn.Served = status, served; !asked || status != http.StatusOK {
			b.turns = append(b.turns, turn)
		}
	}
	if b.turnStatus != 0 {
		if b.turnTransient {
			w.Header().Set(remotePoolTransientHeader, "1")
		}
		record(b.turnStatus, "")
		http.Error(w, "box says no", b.turnStatus)
		return
	}
	account := b.substitute
	if target != "" {
		// The contract (§3 B2): a targeted turn is served on exactly that
		// account or refused before upstream; a continuing session only for
		// eviction, a new placement on the full verdict.
		if !b.known(target) {
			record(http.StatusConflict, "")
			writeTargetRefusal(w, target, "unknown_account", false, nil)
			return
		}
		verdict := b.scheduler().NewSessionVerdict(b.accountProvider(), target, time.Now())
		continuing := b.pins[sessionID] == target
		if reason, refused := b.refuse[target]; refused {
			record(http.StatusConflict, "")
			writeTargetRefusal(w, target, reason, continuing, &verdict)
			return
		}
		if (continuing && verdict.Evicted) || (!continuing && !verdict.Eligible) {
			record(http.StatusConflict, "")
			writeTargetRefusal(w, target, verdict.Reason, continuing, &verdict)
			return
		}
		account = target
	}
	if target == "" && b.declineUntargeted {
		record(http.StatusServiceUnavailable, "")
		w.Header().Set(relay.ReasonHeader, relay.ReasonExhausted)
		http.Error(w, "no non-exhausted claude accounts available", http.StatusServiceUnavailable)
		return
	}
	if account == "" && len(b.accounts) > 0 {
		account = b.accounts[0].Score.AccountID
	}
	b.pins[sessionID] = account
	record(http.StatusOK, account)
	w.Header().Set(subrouterAccountHeader, account)
	_, _ = io.WriteString(w, `{"id":"msg_box","served_by":"`+account+`"}`)
}

func (b *contractBox) seen() []boxTurn {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]boxTurn(nil), b.turns...)
}

// --- the deciding daemon: local accounts, a local upstream, the box -------

type localUpstream struct {
	mu     sync.Mutex
	served []string
	// answer, when set, may answer a request for an account itself.
	answer func(account string, w http.ResponseWriter) bool
}

type crossPoolLaptop struct {
	server   Server
	store    *session.Store
	active   *ActiveSessions
	upstream *localUpstream
	logs     *syncBuffer
}

func newCrossPoolLaptop(t *testing.T, local []selectacct.Score, peer *RemotePool) *crossPoolLaptop {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	up := &localUpstream{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		up.mu.Lock()
		up.served = append(up.served, account)
		answer := up.answer
		up.mu.Unlock()
		if answer != nil && answer(account, w) {
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_local","served_by":"`+account+`"}`)
	}))
	t.Cleanup(upstream.Close)
	var list []accounts.Account
	scores := make([]selectacct.Score, 0, len(local))
	for _, score := range local {
		score.Provider, score.Fresh = accounts.ProviderClaude, true
		scores = append(scores, score)
		list = append(list, accounts.Account{ID: score.AccountID, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + score.AccountID})
	}
	active := NewActiveSessions()
	// Up for longer than the idle bound, so a session this process never saw
	// is COLD, not possibly-warm; tests that want a warm one mark it.
	active.startedAt = time.Now().Add(-3 * time.Hour)
	logs := &syncBuffer{}
	laptop := &crossPoolLaptop{
		server: Server{
			ClaudeUpstream: mustURL(t, upstream.URL),
			Accounts:       list,
			Sessions:       store,
			ActiveSessions: active,
			SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
			RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
				return account, nil
			},
			PeerSet:      boxes(peer),
			MaxBodyBytes: 1 << 20,
			// Debug: see e2eMeasuredServer.
			Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		},
		store:    store,
		active:   active,
		upstream: up,
		logs:     logs,
	}
	readAs(t, &laptop.server, scores)
	return laptop
}

// turn posts one Claude turn and returns the status and who served it.
func (l *crossPoolLaptop) turn(t *testing.T, sessionID string) (int, string) {
	t.Helper()
	response := postClaudeTurn(t, l.server.Handler(), sessionID)
	body, _ := io.ReadAll(response.Body)
	var payload struct {
		ServedBy string `json:"served_by"`
	}
	_ = json.Unmarshal(body, &payload)
	return response.StatusCode, payload.ServedBy
}

func (l *crossPoolLaptop) logLines(message string) []map[string]any {
	var out []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(l.logs.String()))
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		var line map[string]any
		if json.Unmarshal(scanner.Bytes(), &line) == nil && line["msg"] == message {
			out = append(out, line)
		}
	}
	return out
}

func crossPoolClaudeScore(id string, weekly float64, roll time.Duration) selectacct.Score {
	return selectacct.Score{
		AccountID: id, Provider: accounts.ProviderClaude, Fresh: true,
		Headroom: weekly, ShortHeadroom: 0.95,
		WeeklyHeadroom: weekly, WeeklyRemaining: weekly, WeeklyResetAt: time.Now().Add(roll),
	}
}

const heldSession = "held-session"

func holdOn(t *testing.T, pool *RemotePool, sessionID, account string) {
	t.Helper()
	pool.delegations.set(session.ScopedSessionKey("claude", sessionID), time.Now(), warmSessionIdleTTL(), account, pool.name())
}

func holdAccount(pool *RemotePool, sessionID string) (string, bool) {
	hold, ok := pool.delegations.lookup(session.ScopedSessionKey("claude", sessionID), time.Now())
	return hold.Account, ok
}

func targetsOf(turns []boxTurn) []string {
	out := make([]string, len(turns))
	for i, turn := range turns {
		out[i] = turn.Target
	}
	return out
}

// --- the box of 2026-09-27 ----------------------------------------------------

// incidentBox is the box as the laptop should have seen it on 2026-09-27: its
// best-looking account chip-5 is in burndown (~4% of the week left, 16h to the
// roll) and already carries the ONE session its taper allows; every other box
// account is spent, below the 5h floor, or burning its 5h window too fast.
func incidentBox(t *testing.T, chip5Live int) *contractBox {
	t.Helper()
	now := time.Now()
	chip5 := crossPoolClaudeScore("chip-5", 0.04, 16*time.Hour)
	chip5.ShortHeadroom = 0.9
	spent := crossPoolClaudeScore("chip-1", 0.5, 100*time.Hour)
	spent.Headroom, spent.ShortHeadroom = 0, 0
	floor := crossPoolClaudeScore("chip-2", 0.6, 90*time.Hour)
	floor.Headroom, floor.ShortHeadroom = 0.02, 0.02
	burning := crossPoolClaudeScore("chip-3", 0.76, 120*time.Hour)
	burning.Headroom, burning.ShortHeadroom = 0.2, 0.2
	burning.ShortWindowSeconds, burning.ShortResetAfterSeconds = 5*60*60, 4*60*60
	box := newContractBox(t,
		boxAccount{Score: chip5, Live: chip5Live},
		boxAccount{Score: spent}, boxAccount{Score: floor}, boxAccount{Score: burning})
	box.substitute = "chip-2" // where the incident's sessions actually landed
	// Calibration: the box's OWN verdicts, from the shared function.
	s := box.scheduler()
	for id, want := range map[string]string{"chip-1": "exhausted", "chip-2": "short_floor", "chip-3": "burn_projection"} {
		if got := s.NewSessionVerdict(accounts.ProviderClaude, id, now); got.Eligible || got.Reason != want {
			t.Fatalf("calibration: box %s verdict = %+v, want ineligible %s", id, got, want)
		}
	}
	chip5Verdict := s.NewSessionVerdict(accounts.ProviderClaude, "chip-5", now)
	if chip5Live >= 1 && (chip5Verdict.Eligible || !chip5Verdict.AtCap) {
		t.Fatalf("calibration: chip-5 with %d live must be at its taper cap: %+v", chip5Live, chip5Verdict)
	}
	if chip5Live == 0 && !chip5Verdict.Eligible {
		t.Fatalf("calibration: idle chip-5 must be eligible: %+v", chip5Verdict)
	}
	return box
}

// incidentLocal is the laptop's roomy local pool that night.
func incidentLocal() []selectacct.Score {
	return []selectacct.Score{
		crossPoolClaudeScore("fourteen", 0.88, 152*time.Hour),
		crossPoolClaudeScore("fifteen", 0.98, 159*time.Hour),
	}
}

// Owner follow-up F2: the laptop's own account is ranked on what the laptop would
// start a session on, less what its owner keeps of the week (AccountReserves), and
// not on what the meter says is left. Without the reserve loc comes before p1.
func TestCrossPoolRanksLocalLessWhatItsOwnerKeeps(t *testing.T) {
	for reserve, want := range map[float64]string{0: "loc", 0.6: "p1"} {
		box := newContractBox(t, boxAccount{Score: crossPoolClaudeScore("p1", 0.5, 100*time.Hour)})
		laptop := newCrossPoolLaptop(t, []selectacct.Score{crossPoolClaudeScore("loc", 0.5, 100*time.Hour)}, box.pool)
		laptop.server.AccountReserves = keeping(map[string]float64{"loc": reserve})
		if status, servedBy := laptop.turn(t, "s1"); status != http.StatusOK || servedBy != want {
			t.Errorf("with %v of loc's week kept: status %d served by %q, want %s", reserve, status, servedBy, want)
		}
	}
}

// Owner follow-up F4 and P9: the decision line and the pool board report what
// the ONE ranking decided, never the "warm" answer a missing score used to
// produce. A cold session whose own account still outranks every eligible peer
// account says cold, names the peer runner-up, and stays; the board's spill,
// asked where a new session would go, names the peer account it would target.
// Only this and TestAPeersOwnStartIsShownAndRanksNothing hear it when the board asks no other box who gets the next new chat.
func TestCrossPoolDecisionReportsTheRealRanking(t *testing.T) {
	t.Run("cold session, local wins: the line says cold and names the runner-up", func(t *testing.T) {
		weak := crossPoolClaudeScore("p1", 0.2, 165*time.Hour)
		weak.ShortHeadroom = 1
		box := newContractBox(t, boxAccount{Score: weak})
		laptop := newCrossPoolLaptop(t, []selectacct.Score{crossPoolClaudeScore("fifteen", 0.98, 159*time.Hour)}, box.pool)
		if _, err := laptop.store.Put("claude", "s1", "fifteen", ""); err != nil {
			t.Fatal(err)
		}
		markIdle(laptop.active, "s1", 2*time.Hour)

		if _, servedBy := laptop.turn(t, "s1"); servedBy != "fifteen" {
			t.Fatalf("served by %q; local outranks the weak peer account", servedBy)
		}
		decisions := laptop.logLines("remote pool decision")
		if len(decisions) != 1 {
			t.Fatalf("decision lines %v; want one", decisions)
		}
		d := decisions[0]
		if d["reason"] == "session is warm on its account; staying local" || d["session_state"] != "cold" ||
			d["prefer_peer"] != false || d["peer_known"] != true || d["account"] != "fifteen" {
			t.Fatalf("decision %v; want a cold, ranked decision: local fifteen won, the peer account measured as runner-up", d)
		}
	})
	t.Run("the board names who gets the next new chat, and on which side", func(t *testing.T) {
		for want, box := range map[string]*contractBox{
			"PEER chip-5":    incidentBox(t, 0),
			"LOCAL fourteen": newContractBox(t, boxAccount{Score: crossPoolClaudeScore("p1", 0.2, 165*time.Hour)}),
		} {
			laptop := newCrossPoolLaptop(t, incidentLocal(), box.pool)
			// Through JSON, whose names the page reads.
			raw, err := json.Marshal(laptop.server.poolBoard(t.Context(), "", "").Spill)
			if err != nil {
				t.Fatal(err)
			}
			var spills []map[string]any
			if err := json.Unmarshal(raw, &spills); err != nil || len(spills) != 1 {
				t.Fatalf("spills %s, %v; want one, for Claude", raw, err)
			}
			side := map[any]string{true: "PEER", false: "LOCAL"}[spills[0]["prefer_peer"]]
			if got := fmt.Sprint(side, " ", spills[0]["account"]); got != want {
				t.Errorf("the board says %s, want %s: %s", got, want, raw)
			}
		}
	})
}

// P8: a refusal of the held account is a FORCED switch, so the session's local
// pin -- a placeholder, however recently written -- is not treated as warm:
// the next account is ranked across both pools.
func TestHeldTurnRefusedRecomputesAcrossBothPools(t *testing.T) {
	a := crossPoolClaudeScore("acct-a", 0.9, 30*time.Hour)
	b := crossPoolClaudeScore("acct-b", 1, 30*time.Hour)
	b.ShortHeadroom = 1
	box := newContractBox(t, boxAccount{Score: a}, boxAccount{Score: b})
	box.refuse["acct-a"] = "exhausted"
	laptop := newCrossPoolLaptop(t, []selectacct.Score{crossPoolClaudeScore("loc", 0.2, 150*time.Hour)}, box.pool)
	holdOn(t, box.pool, heldSession, "acct-a")
	if _, err := laptop.store.Put("claude", heldSession, "loc", ""); err != nil {
		t.Fatal(err)
	}
	markIdle(laptop.active, heldSession, 2*time.Minute) // the placeholder pin reads warm

	status, servedBy := laptop.turn(t, heldSession)
	if status != http.StatusOK || servedBy != "acct-b" {
		t.Fatalf("status %d served by %q; want acct-b, the best account left across both pools", status, servedBy)
	}
	if got := targetsOf(box.seen()); len(got) != 2 || got[0] != "acct-a" || got[1] != "acct-b" {
		t.Fatalf("box targets %v, want [acct-a acct-b]", got)
	}
	if account, _ := holdAccount(box.pool, heldSession); account != "acct-b" {
		t.Fatalf("hold = %q, want acct-b", account)
	}
	// D6: the refusal is logged, and the decision after it is a recompute
	// that names what failed and what it chose.
	decisions := laptop.logLines("remote pool decision")
	if len(laptop.logLines("remote pool target refused")) != 1 || len(decisions) != 1 ||
		decisions[0]["recompute"] != true || decisions[0]["refused_account"] != "acct-a" ||
		decisions[0]["target_account"] != "acct-b" || decisions[0]["session_state"] != "forced" {
		t.Fatalf("decision lines %v; want one forced recompute from acct-a to acct-b\n%s", decisions, laptop.logs.String())
	}
}

// --- P8 inside local failover (L11) ------------------------------------------

func rejectTransiently(account string) func(string, http.ResponseWriter) bool {
	return func(served string, w http.ResponseWriter) bool {
		if served != account {
			return false
		}
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed_warning")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
		return true
	}
}

// CHARACTERIZATION (passes on origin/main by design): a 429 that is not a
// spent window is transient; local failover runs exactly as before and no peer
// is consulted.
func TestTransientLocalFailoverNeverConsultsPeers(t *testing.T) {
	t.Parallel()
	peer := crossPoolClaudeScore("acct-a", 1, 30*time.Hour)
	peer.ShortHeadroom = 1
	box := newContractBox(t, boxAccount{Score: peer})
	laptop := newCrossPoolLaptop(t, []selectacct.Score{
		crossPoolClaudeScore("warm", 0.3, 150*time.Hour), crossPoolClaudeScore("spare", 0.2, 150*time.Hour),
	}, box.pool)
	laptop.upstream.answer = rejectTransiently("warm")
	if _, err := laptop.store.Put("claude", "s1", "warm", ""); err != nil {
		t.Fatal(err)
	}
	markIdle(laptop.active, "s1", 2*time.Minute)

	status, servedBy := laptop.turn(t, "s1")
	if status != http.StatusOK || servedBy != "spare" {
		t.Fatalf("status %d served by %q; want local failover onto spare", status, servedBy)
	}
	if turns := box.seen(); len(turns) != 0 {
		t.Fatalf("box turns %+v; a transient 429 must not consult the peers", turns)
	}
}

// --- P9: a stale (cold) session re-ranks across everything ------------------

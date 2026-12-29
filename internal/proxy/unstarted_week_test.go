package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §86.2: an account whose weekly window has not started, through the
// proxy -- the wire, the peer path and the status surfaces.
// selectacct/unstarted_week_test.go proves the fact, the clause and the mark;
// these prove the daemon publishes the fact, reads a peer's, and sets a mark
// wherever it places a new session.

// reasonWeekNotStarted is the clause's decision text, as the operator reads it.
const reasonWeekNotStarted = "its week has not started, and this session starts the clock"

// codexWeek is a Codex account's weekly window as its usage reading gives it.
func codexWeek(used float64, reset int64) []accounts.UsageWindow {
	return []accounts.UsageWindow{{Name: "primary", UsedPercent: used, LimitWindowSeconds: 604800, ResetAfterSeconds: reset}}
}

// codexWeekScore is the score selection builds from that reading.
func codexWeekScore(id string, used float64, reset int64) selectacct.Score {
	score := scoreFromUsageWindows(accounts.ProviderCodex, id, codexWeek(used, reset))
	score.Fresh = true
	return score
}

// jsonLogLines is every JSON log line with message msg.
func jsonLogLines(logs *syncBuffer, message string) []map[string]any {
	var out []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(logs.String()))
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		var line map[string]any
		if json.Unmarshal(scanner.Bytes(), &line) == nil && line["msg"] == message {
			out = append(out, line)
		}
	}
	return out
}

// --- the wire -------------------------------------------------------------

// usage-status says, per account and per quota pool, whether the week has
// started, as one boolean that is left out when false. It is the reading,
// published whatever the start marks say.
func TestUsageStatusPublishesWhetherTheWeekHasStarted(t *testing.T) {
	spark := append(codexWeek(30, 400000), accounts.UsageWindow{
		Name: "primary", Feature: "GPT-5.3-Codex-Spark", LimitWindowSeconds: 604800, ResetAfterSeconds: 604800,
	})
	sparkScore := scoreFromUsageWindows(accounts.ProviderCodex, "spark-unstarted", spark)
	sparkScore.Fresh = true
	noWeek := scoreFromUsageWindows(accounts.ProviderClaude, "five-hour-only", []accounts.UsageWindow{shortWindow(10, 9000)})
	noWeek.Fresh = true
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		codexWeekScore("fresh", 0, 604800), codexWeekScore("midweek", 20, 300000), sparkScore, noWeek,
	}))
	server := Server{SchedulerRef: ref}
	statuses := []AccountUsageStatus{
		{AccountStatus: AccountStatus{ID: "fresh", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}},
		{AccountStatus: AccountStatus{ID: "midweek", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}},
		{AccountStatus: AccountStatus{ID: "spark-unstarted", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}},
		{AccountStatus: AccountStatus{ID: "five-hour-only", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}},
	}
	published := func(t *testing.T) map[string]map[string]any {
		t.Helper()
		body, err := json.Marshal(server.withNormalizedUsage(statuses))
		if err != nil {
			t.Fatal(err)
		}
		var rows []struct {
			ID         string         `json:"id"`
			Normalized map[string]any `json:"normalized"`
		}
		if err := json.Unmarshal(body, &rows); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, row := range rows {
			out[row.ID] = row.Normalized
		}
		return out
	}
	check := func(t *testing.T) {
		t.Helper()
		rows := published(t)
		if got := rows["fresh"]["weekly_unstarted"]; got != true {
			t.Fatalf("fresh: weekly_unstarted = %v, want true: %v", got, rows["fresh"])
		}
		for _, id := range []string{"midweek", "five-hour-only", "spark-unstarted"} {
			if got, present := rows[id]["weekly_unstarted"]; present {
				t.Fatalf("%s: weekly_unstarted = %v, want it left out", id, got)
			}
		}
		pools, _ := rows["spark-unstarted"]["pools"].(map[string]any)
		pool, _ := pools[selectacct.ModelKey("GPT-5.3-Codex-Spark")].(map[string]any)
		if got := pool["weekly_unstarted"]; got != true {
			t.Fatalf("the Spark pool: weekly_unstarted = %v, want true: its own week has not started (%v)", got, pools)
		}
	}
	check(t)

	t.Run("a start mark here does not hide it", func(t *testing.T) {
		if !ref.NoteNewSession(ref.Get(), accounts.Account{ID: "fresh", Provider: accounts.ProviderCodex}) {
			t.Fatal("calibration: no start mark set")
		}
		check(t)
	})
}

// --- a Codex daemon measured through its usage read -------------------------

// unstartedCodexDaemon is a Codex daemon over stored accounts, measured
// through its real usage read: the fake usage endpoint answers each account
// with the weekly reading set for it, and the fake upstream names the account
// each turn spent.
type unstartedCodexDaemon struct {
	server   Server
	proxy    *httptest.Server
	upstream *httptest.Server
	logs     *syncBuffer

	mu       sync.Mutex
	readings map[string][2]float64 // account -> used percent, reset seconds
	byAuth   map[string]string     // Authorization header -> account
	served   []string
	// requests is every request the fake upstream received, in order.
	requests []upstreamRequest
	// answer, when set, answers the upstream's requests in place of a
	// completed turn.
	answer http.HandlerFunc
}

// upstreamRequest is one request as the fake upstream received it.
type upstreamRequest struct {
	account string
	path    string
	header  http.Header
	body    []byte
}

func newUnstartedCodexDaemon(t *testing.T, readings map[string][2]float64) *unstartedCodexDaemon {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	for id := range readings {
		if err := store.SaveStored(proxyStoredOAuthAccount(id, strings.Split(id, "@")[0], time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	d := &unstartedCodexDaemon{readings: readings, byAuth: map[string]string{}, logs: &syncBuffer{}}
	stored := storedPoolAccounts(t, store)
	for _, account := range stored {
		d.byAuth[account.AuthorizationHeader()] = account.ID
	}
	usage := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		header := http.Header{"Content-Type": {"application/json"}}
		if req.URL.Path != "/backend-api/wham/usage" {
			return &http.Response{StatusCode: http.StatusNotFound, Header: header, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}
		d.mu.Lock()
		reading, ok := d.readings[d.byAuth[req.Header.Get("Authorization")]]
		d.mu.Unlock()
		if !ok {
			t.Errorf("usage read for an unknown credential")
		}
		body, _ := json.Marshal(map[string]any{
			"plan_type": "pro",
			"rate_limit": map[string]any{
				"limit_reached": false,
				"primary_window": map[string]any{
					"used_percent": reading[0], "limit_window_seconds": 604800, "reset_after_seconds": int64(reading[1]),
				},
			},
		})
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
	})}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		account := d.byAuth[r.Header.Get("Authorization")]
		d.served = append(d.served, account)
		d.requests = append(d.requests, upstreamRequest{account: account, path: r.URL.Path, header: r.Header.Clone(), body: body})
		answer := d.answer
		d.mu.Unlock()
		if answer != nil {
			answer(w, r)
			return
		}
		codexEgressWriteCompleted(w, account)
	}))
	t.Cleanup(upstream.Close)
	d.upstream = upstream
	upstreamURL, _ := url.Parse(upstream.URL)
	d.server = Server{
		AccountRef:    NewAccountRef(store, stored, usage),
		CodexUpstream: upstreamURL,
		Sessions:      newTestSessionStore(t),
		SchedulerRef:  selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		// Scores change only when the test reads usage again (read).
		UsageScoreTTL:         time.Hour,
		MaxBodyBytes:          1 << 20,
		CodexOverloadFailover: withoutCapacityRetry(),
		Logger:                slog.New(slog.NewJSONHandler(d.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}.normalized()
	d.proxy = httptest.NewServer(d.server.Handler())
	t.Cleanup(d.proxy.Close)
	d.read(t)
	return d
}

// read makes the daemon read every account's usage again now, as its sweep
// does once the 2-minute window cache has expired.
func (d *unstartedCodexDaemon) read(t *testing.T) {
	t.Helper()
	d.server.AccountRef.InvalidateUsageWindowsCache()
	d.server.AccountRef.InvalidateUsageStatusCache()
	ctx := context.Background()
	d.server.updateSchedulerFromUsageStatusesContext(ctx, d.server.AccountRef.UsageStatuses(ctx))
}

func (d *unstartedCodexDaemon) setReading(account string, used float64, reset int64) {
	d.mu.Lock()
	d.readings[account] = [2]float64{used, float64(reset)}
	d.mu.Unlock()
}

// newSession sends a new session's first turn and returns the account that
// served it.
func (d *unstartedCodexDaemon) newSession(t *testing.T, sessionID string) string {
	t.Helper()
	d.mu.Lock()
	before := len(d.served)
	d.mu.Unlock()
	status, body := codexEgressPost(t, d.proxy.URL, sessionID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if status != http.StatusOK || len(d.served) != before+1 {
		t.Fatalf("session %s: status %d, upstream hits %v, body %.200q", sessionID, status, d.served[before:], body)
	}
	return d.served[before]
}

func (d *unstartedCodexDaemon) board(t *testing.T) map[string]poolRow {
	t.Helper()
	rows := map[string]poolRow{}
	for _, row := range d.poolBoard(t).Rows {
		rows[row.ID] = row
	}
	return rows
}

// poolBoard is the whole pool.json document.
func (d *unstartedCodexDaemon) poolBoard(t *testing.T) poolBoard {
	t.Helper()
	var board poolBoard
	if err := json.Unmarshal(d.poolJSON(t), &board); err != nil {
		t.Fatal(err)
	}
	return board
}

// poolJSON is pool.json as the daemon serves it.
func (d *unstartedCodexDaemon) poolJSON(t *testing.T) []byte {
	t.Helper()
	rec := httptest.NewRecorder()
	d.server.handlePoolData(rec, loopbackRequest(http.MethodGet, "/_subrouter/pool.json", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("pool.json = %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

func (d *unstartedCodexDaemon) usageStatus(t *testing.T) map[string]map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	d.server.handleUsageStatus(rec, loopbackRequest(http.MethodGet, "/_subrouter/usage-status", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("usage-status = %d: %s", rec.Code, rec.Body.String())
	}
	var rows []struct {
		ID         string         `json:"id"`
		Normalized map[string]any `json:"normalized"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, row := range rows {
		out[row.ID] = row.Normalized
	}
	return out
}

const (
	freshAccount   = "fresh@example.com"
	midweekAccount = "midweek@example.com"
)

// The goal end to end on one daemon: the usage endpoint reports a whole week
// left for one account (reset equal to the window's length), and the first new
// session goes there and marks it, so that the daemon sends no turn of its own.
// usage-status and pool.json say so.
func TestAnUnstartedCodexWeekTakesOneNewSession(t *testing.T) {
	d := newUnstartedCodexDaemon(t, map[string][2]float64{
		freshAccount:   {0, 604800},
		midweekAccount: {20, 300000},
	})

	rows := d.board(t)
	fresh, midweek := rows[freshAccount], rows[midweekAccount]
	if !fresh.WeeklyUnstarted || fresh.State != poolStatePristine || fresh.Fuse == nil || fresh.Fuse.State != poolFusePristine ||
		!strings.Contains(fresh.StateNote, "the next new session goes here first") || fresh.Rank != 1 {
		t.Fatalf("pool.json row before any session: %+v; want weekly_unstarted, pristine, rank 1", fresh)
	}
	if midweek.WeeklyUnstarted || midweek.State == poolStatePristine {
		t.Fatalf("pool.json row for a running week: %+v", midweek)
	}
	if got := d.usageStatus(t)[freshAccount]["weekly_unstarted"]; got != true {
		t.Fatalf("usage-status weekly_unstarted = %v, want true", got)
	}

	if got := d.newSession(t, "session-one"); got != freshAccount {
		t.Fatalf("the first new session went to %q, want the unstarted week %q", got, freshAccount)
	}
	marks := jsonLogLines(d.logs, startMarkSetMessage)
	if len(marks) != 1 || marks[0]["account"] != freshAccount {
		t.Fatalf("start mark log lines %v, want one for %s", marks, freshAccount)
	}
	d.selfStartPass(newSelfStarts(), time.Now())
	if got := len(d.upstreamRequests()); got != 1 {
		t.Fatalf("the provider got %d requests, want the session's alone", got)
	}

	d.setReading(freshAccount, 1, 604000)
	d.read(t)
	if row := d.board(t)[freshAccount]; row.WeeklyUnstarted || row.State == poolStatePristine || row.Fuse.State != poolFuseRunning {
		t.Fatalf("pool.json row once the clock runs: %+v", row)
	}
	if got, present := d.usageStatus(t)[freshAccount]["weekly_unstarted"]; present {
		t.Fatalf("usage-status weekly_unstarted = %v once the clock runs, want it left out", got)
	}
}

// --- a Codex daemon with a peer ---------------------------------------------

// codexLaptop is a deciding daemon whose local Codex accounts are scored as
// given and whose peer is a contract box speaking for Codex.
type codexLaptop struct {
	server Server
	proxy  *httptest.Server
	logs   *syncBuffer
	mu     sync.Mutex
	served []string
}

func newCodexLaptop(t *testing.T, local []selectacct.Score, peer *RemotePool) *codexLaptop {
	t.Helper()
	l := &codexLaptop{logs: &syncBuffer{}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		if websocket.IsWebSocketUpgrade(r) {
			serveOneWebSocketTurn(w, r, account)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		l.mu.Lock()
		l.served = append(l.served, account)
		l.mu.Unlock()
		codexEgressWriteCompleted(w, account)
	}))
	t.Cleanup(upstream.Close)
	store := newTestSessionStore(t)
	var list []accounts.Account
	for _, score := range local {
		list = append(list, accounts.Account{ID: score.AccountID, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + score.AccountID})
	}
	active := NewActiveSessions()
	active.startedAt = time.Now().Add(-3 * time.Hour)
	l.server = Server{
		CodexUpstream:  mustURL(t, upstream.URL),
		Accounts:       list,
		Sessions:       store,
		ActiveSessions: active,
		SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(local)),
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			return account, nil
		},
		PeerSet:               boxes(peer),
		MaxBodyBytes:          1 << 20,
		CodexOverloadFailover: withoutCapacityRetry(),
		Logger:                slog.New(slog.NewJSONHandler(l.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	readAs(t, &l.server, local)
	l.proxy = httptest.NewServer(l.server.Handler())
	t.Cleanup(l.proxy.Close)
	return l
}

// newSession sends a new session's first turn and returns the local account
// that served it, "" when the box did.
func (l *codexLaptop) newSession(t *testing.T, sessionID string) string {
	t.Helper()
	l.mu.Lock()
	before := len(l.served)
	l.mu.Unlock()
	status, body := codexEgressPost(t, l.proxy.URL, sessionID)
	if status != http.StatusOK {
		t.Fatalf("session %s: status %d body %.200q", sessionID, status, body)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.served) == before {
		return ""
	}
	return l.served[before]
}

// serveOneWebSocketTurn takes a Codex upgrade on account and answers its first
// turn naming the account, then holds the socket until the client closes it.
func serveOneWebSocketTurn(w http.ResponseWriter, r *http.Request, account string) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	if _, _, err := conn.ReadMessage(); err != nil {
		return
	}
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","served_by":"`+account+`"}`))
	_, _, _ = conn.ReadMessage()
}

// newWebSocketSession opens a new session's socket, as Codex opens its model
// turns, sends its first turn and returns the account that answered it, local
// or the box's. The socket stays open until the test ends, as a conversation's
// does.
func (l *codexLaptop) newWebSocketSession(t *testing.T, sessionID string) string {
	t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(l.proxy.URL, "http")+"/backend-api/codex/responses",
		http.Header{"Session-Id": []string{sessionID}})
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("session %s: dial: %v (status %d); logs:\n%s", sessionID, err, status, l.logs.String())
	}
	response.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatalf("session %s: write: %v", sessionID, err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, body, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("session %s: read: %v", sessionID, err)
	}
	return servedByOf(body)
}

func codexBox(t *testing.T, scores ...selectacct.Score) *contractBox {
	t.Helper()
	var held []boxAccount
	for _, score := range scores {
		held = append(held, boxAccount{Score: score})
	}
	box := newContractBox(t, held...)
	box.provider = accounts.ProviderCodex
	return box
}

// weekStarted is whether the daemon takes the week of its Codex account for started, and so would send it no turn of its own.
// It asks as of long ago, which leaves no mark that counts.
func weekStarted(server Server, id string) bool {
	_, free := server.SchedulerRef.ClaimStartMark(accounts.ProviderCodex, id, time.Now().Add(-24*time.Hour))
	return !free
}

// Selection's pick only holds the pin while a peer's account is tried: a
// session the box serves leaves the pick unmarked, and one that comes back to
// the pick after a refusal is a new session there after all, so it marks it.
func TestOnlyATurnBackFromAPeerMarksTheLocalUnstartedWeek(t *testing.T) {
	box := codexBox(t, codexWeekScore("box-other", 50, 400000))
	laptop := newCodexLaptop(t, []selectacct.Score{codexWeekScore("lap-fresh", 0, 604800)}, box.pool)
	// A capacity mark ranks the local account behind the box's above the
	// unstarted week, so the box's account wins first.
	laptop.server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, "lap-fresh", "gpt-6-astra", "", "", time.Now().Add(time.Hour))
	localMarked := func() bool {
		return weekStarted(laptop.server, "lap-fresh")
	}

	if got := laptop.newSession(t, "session-one"); got != "" {
		t.Fatalf("served locally on %q, box turns %+v; want box-other", got, box.seen())
	}
	if localMarked() {
		t.Fatal("lap-fresh is marked for a session the box served")
	}

	box.mu.Lock()
	box.refuse["box-other"] = "at_cap"
	box.mu.Unlock()
	if got := laptop.newSession(t, "session-two"); got != "lap-fresh" {
		t.Fatalf("served on %q, box turns %+v; want the refusal to hand the turn to lap-fresh", got, box.seen())
	}
	if turns := box.seen(); len(turns) != 2 || turns[1].Target != "box-other" || turns[1].Status != http.StatusConflict {
		t.Fatalf("box turns %+v, want box-other targeted and refused", turns)
	}
	if !localMarked() {
		t.Fatal("lap-fresh served a new session on its unstarted week and carries no start mark")
	}
}

// The peer half: a daemon that accepts a targeted placement on its own
// unstarted account marks it, so it sends no turn of its own there.
func TestAPeerMarksItsUnstartedWeekWhenItAcceptsATarget(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seen = append(seen, token)
		mu.Unlock()
		codexEgressWriteCompleted(w, token)
	}))
	t.Cleanup(pool.Close)
	server := codexOverloadServer(t, mustURL(t, pool.URL), 2, true)
	logs := &syncBuffer{}
	server.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	scores := []selectacct.Score{codexWeekScore("codex-account-0", 0, 604800), codexWeekScore("codex-account-1", 20, 300000)}
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
	readAs(t, &server, scores)

	response := codexTargetedPost(t, server, "codex-account-0")
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "served-from-oauth-token-0") {
		t.Fatalf("targeted turn: status %d body %.200q", response.StatusCode, body)
	}
	if marks := jsonLogLines(logs, startMarkSetMessage); len(marks) != 1 || marks[0]["account"] != "codex-account-0" {
		t.Fatalf("start mark log lines %v, want one for codex-account-0", marks)
	}
	statuses := []AccountUsageStatus{{AccountStatus: AccountStatus{ID: "codex-account-0", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}}}
	if normalized := server.withNormalizedUsage(statuses)[0].Normalized; normalized == nil || !normalized.WeeklyUnstarted {
		t.Fatalf("published %+v while marked, want the reading still published unstarted", normalized)
	}
}

// A warm session keeps its account; a cold one is ranked again anyway, so it can
// be placed on an unstarted week, which marks it.
func TestOnlyAColdSessionMovesToAnUnstartedWeek(t *testing.T) {
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		codexEgressWriteCompleted(w, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}))
	t.Cleanup(pool.Close)
	server := codexOverloadServer(t, mustURL(t, pool.URL), 2, true)
	scores := []selectacct.Score{codexWeekScore("codex-account-0", 0, 604800), codexWeekScore("codex-account-1", 20, 300000)}
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
	readAs(t, &server, scores)
	active := NewActiveSessions()
	active.startedAt = time.Now().Add(-3 * time.Hour)
	server.ActiveSessions = active
	for _, sessionID := range []string{"warm", "cold"} {
		if _, err := server.Sessions.Put("codex", sessionID, "codex-account-1", ""); err != nil {
			t.Fatal(err)
		}
	}
	active.Begin("codex", "warm")()
	proxy := httptest.NewServer(server.Handler())
	t.Cleanup(proxy.Close)

	if status, body := codexEgressPost(t, proxy.URL, "warm"); status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("warm session: status %d body %.200q, want it kept on codex-account-1", status, body)
	}
	if weekStarted(server, "codex-account-0") {
		t.Fatal("a warm turn marked the unstarted week")
	}
	if status, body := codexEgressPost(t, proxy.URL, "cold"); status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-0") {
		t.Fatalf("cold session: status %d body %.200q, want it ranked onto the unstarted week", status, body)
	}
	if !weekStarted(server, "codex-account-0") {
		t.Fatal("the cold session's move onto the unstarted week set no start mark")
	}
}

// codexTargetedPost is a Codex turn that another daemon sends for one certain account here.
func codexTargetedPost(t *testing.T, server Server, target string) *http.Response {
	t.Helper()
	r, client := requestFromHere(http.MethodPost, "/responses", strings.NewReader(`{"model":"gpt-6-astra","session_id":"s1","input":[]}`)), httptest.NewRecorder()
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(remotePoolTargetAccountHeader, target)
	server.Handler().ServeHTTP(client, r)
	return client.Result()
}

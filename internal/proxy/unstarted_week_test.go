package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// The week of a Codex account begins with its first request. It gets the next new chat, or the
// daemon begins it itself with one tiny request (the owner, 2026-11-22: "Daemon sending a tiny
// request by itself to start a Codex clock seems based."). The story
// a-week-that-waits-for-its-first-turn plays both.

// startsWeek is the model that the daemon asks.
var startsWeek = models.Versions(models.ForWeek)[0].ID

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

// unstartedCodexDaemon is a Codex daemon by what is used of each account's week, and how many seconds that still lasts.
type unstartedCodexDaemon struct{ *codexClaimFake }

func newUnstartedCodexDaemon(t *testing.T, readings map[string][2]float64) *unstartedCodexDaemon {
	t.Helper()
	held := map[string]*codexClaimAccount{}
	for id, reading := range readings {
		held[id] = &codexClaimAccount{used: reading[0], resetAfter: int64(reading[1])}
	}
	return &unstartedCodexDaemon{newCodexClaimFake(t, held)}
}

// reads has OpenAI say so of the account from now on, and the daemon read it.
func (d *unstartedCodexDaemon) reads(account string, used float64, reset int64) {
	d.set(account, func(a *codexClaimAccount) { a.used, a.resetAfter = used, reset })
	d.measure()
}

// newSession sends a new session's first turn and returns the account that
// served it.
func (d *unstartedCodexDaemon) newSession(t *testing.T, sessionID string) string {
	t.Helper()
	d.mu.Lock()
	before := len(d.requests)
	d.mu.Unlock()
	status, body := codexEgressPost(t, d.proxy.URL, sessionID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if status != http.StatusOK || len(d.requests) != before+1 {
		t.Fatalf("session %s: status %d, %d requests, body %.200q", sessionID, status, len(d.requests)-before, body)
	}
	return d.requests[before].account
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

const (
	freshAccount   = "fresh@example.com"
	midweekAccount = "midweek@example.com"
)

// unbegun is a daemon with an account whose week has not begun and one in the middle of its week.
func unbegun(t *testing.T) *unstartedCodexDaemon {
	return newUnstartedCodexDaemon(t, map[string][2]float64{freshAccount: {0, 604800}, midweekAccount: {20, 300000}})
}

// asksItself runs one pass of the daemon at now, and says how many requests of its own have gone out for the account.
func (d *unstartedCodexDaemon) asksItself(starts *selfStarts, now time.Time) (sent int) {
	d.server.selfStartWeeks(context.Background(), starts, now)
	starts.sends.Wait()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, request := range d.requests {
		if bytes.Contains(request.body, []byte("Reply with one word")) {
			sent++
		}
	}
	return sent
}

// says that a usage reading of at has the fresh account at used, with reset seconds to go.
func (d *unstartedCodexDaemon) says(t *testing.T, used float64, reset int64, at time.Time) {
	t.Helper()
	score := codexWeekScore(freshAccount, used, reset)
	score.MeasuredAt = at
	_, generation := d.server.AccountRef.Snapshot()
	if _, published := d.server.SchedulerRef.MergeScoresForAccountGeneration([]selectacct.Score{score}, generation); !published {
		t.Fatal("the reading was not published")
	}
}

// OpenAI takes the request as Codex itself would send it, once, and the pages say when it went, here and on a laptop that
// knows this machine. It is no chat: none is listed, and the next new one still goes to that account.
func TestTheDaemonBeginsAWeekWithOneRequest(t *testing.T) {
	d := unbegun(t)
	chats := func() string {
		rec := httptest.NewRecorder()
		d.server.handleSessions(rec, loopbackRequest(http.MethodGet, "/_subrouter/sessions", ""))
		return rec.Body.String()
	}
	none := chats()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); d.server.RunSelfStartWeek(ctx, 5*time.Millisecond) }()
	waitFor(t, "the daemon's own request", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return len(d.requests) > 0 })
	time.Sleep(50 * time.Millisecond) // some ten more passes
	stop()
	<-done

	if len(d.requests) != 1 || d.requests[0].account != freshAccount || d.requests[0].path != "/responses" {
		t.Fatalf("OpenAI got %+v, want one request for %s", d.requests, freshAccount)
	}
	var asked struct {
		Model         string
		Stream, Store bool
		Input         []struct{ Type, Role string }
	}
	sent := d.requests[0]
	if err := json.Unmarshal(sent.body, &asked); err != nil || asked.Model != startsWeek || !asked.Stream || asked.Store || len(asked.Input) != 1 || asked.Input[0].Role != "user" {
		t.Errorf("OpenAI got %s (%v)", sent.body, err)
	}
	if sent.header.Get("Originator") != "codex_exec" || sent.header.Get("Content-Type") != "application/json" || sent.header.Get("Accept") != "text/event-stream" || sent.header.Get("Chatgpt-Account-Id") != "workspace:"+freshAccount ||
		sent.header.Get("Session-Id") == "" || sent.header.Get("Session-Id") != sent.header.Get("Thread-Id") {
		t.Errorf("OpenAI got the headers %v", sent.header)
	}

	laptop := newUnstartedCodexDaemon(t, map[string][2]float64{midweekAccount: {20, 300000}})
	laptop.server.PeerSet = boxes(boxOf(config.Box{Address: d.proxy.URL}))
	start, _ := d.usageStatus(t)[freshAccount]["self_start"].(map[string]any)
	for where, row := range map[string]poolRow{"here": poolRowsOf(t, d.server)[freshAccount], "on the laptop": poolRowsOf(t, laptop.server)[freshAccount]} {
		if row.SelfStart == nil || row.SelfStart.Sends != 1 || start["sent_at"] != row.SelfStart.SentAt.Format(time.RFC3339) || time.Since(row.SelfStart.SentAt) > time.Minute || !strings.Contains(row.StateNote, "sent one request") {
			t.Errorf("%s the pool page says %+v (%s), and the usage page %v", where, row.SelfStart, row.StateNote, start)
		}
	}
	if now := chats(); now != none {
		t.Errorf("the daemon's own request is listed as a chat: %s", now)
	}
	if by := d.newSession(t, "new"); by != freshAccount {
		t.Errorf("a new chat goes to %s", by)
	}
	d.reads(freshAccount, 1, 604000)
	if row := poolRowsOf(t, d.server)[freshAccount]; row.SelfStart != nil || d.usageStatus(t)[freshAccount]["self_start"] != nil {
		t.Errorf("once the week runs the page still says %+v", row.SelfStart)
	}
}

// Whatever becomes of its request, the daemon does not press OpenAI: it asks again after ten minutes, later and later, and
// at the latest after six hours, for as long as readings newer than the request say that the week has not begun. A week that
// has run and ends begins anew at once. A request that fails says nothing of the account, and nobody else is asked for it.
func TestHowOftenTheDaemonAsksForAWeekThatDoesNotBegin(t *testing.T) {
	gone := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, body, http.StatusBadRequest) }
	}
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		models int
	}{
		"it says yes": {nil, 1},
		"it fails":    {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", http.StatusInternalServerError) }, 1},
		"it is silent": {func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("the daemon waits for an answer that does not come")
			}
		}, 1},
		"it says no":    {gone(`{"detail":"Bad request"}`), 1},
		"no such model": {gone(`{"error":{"message":"The model is not supported when using Codex with a ChatGPT account."}}`), len(models.Versions(models.ForWeek))},
		"nor this way":  {gone(`{"detail":"The model is not supported when using Codex with a ChatGPT account."}`), len(models.Versions(models.ForWeek))},
	} {
		t.Run(name, func(t *testing.T) {
			d, box := unbegun(t), codexBox(t, codexWeekScore("elsewhere", 50, 400000))
			d.server.PeerSet, d.answer = boxes(box.pool), c.answer
			starts, begins := newSelfStarts(), time.Now()
			if name == "it is silent" {
				starts.timeout = 20 * time.Millisecond
			}
			var gaps []time.Duration
			last, sent := time.Duration(0), d.asksItself(starts, begins)
			if d.asksItself(starts, begins.Add(12*time.Hour)); sent != c.models || d.asksItself(starts, begins.Add(24*time.Hour)) != sent {
				t.Fatalf("%d requests at first, want %d, and none by a reading from before them", sent, c.models)
			}
			for at := 5 * time.Minute; at <= 48*time.Hour; at += 5 * time.Minute {
				d.says(t, 0, 604800, begins.Add(at-time.Second))
				if n := d.asksItself(starts, begins.Add(at)); n > sent {
					gaps, last, sent = append(gaps, at-last), at, n
				}
			}
			if len(gaps) < 6 || gaps[0] != 10*time.Minute || gaps[1] <= gaps[0] || !slices.IsSorted(gaps) || gaps[len(gaps)-1] != 6*time.Hour || sent != c.models*(1+len(gaps)) {
				t.Errorf("%d requests, with waits of %v", sent, gaps)
			}
			if well := len(jsonLogLines(d.logs, selfStartSentMessage)); (well > 0) != (c.answer == nil) {
				t.Errorf("the log has %d of these requests as sent", well)
			}
			d.says(t, 1, 604000, begins.Add(49*time.Hour))
			d.asksItself(starts, begins.Add(49*time.Hour))
			d.says(t, 0, 604800, begins.Add(50*time.Hour))
			if now := d.asksItself(starts, begins.Add(50*time.Hour)); now != sent+c.models {
				t.Errorf("%d requests for the next week, want %d", now-sent, c.models)
			}
			if len(box.seen()) != 0 {
				t.Errorf("a box got %+v", box.seen())
			}
			d.mu.Lock()
			d.answer = nil
			d.mu.Unlock()
			if by := d.newSession(t, "new"); by != freshAccount {
				t.Errorf("a new chat goes to %s", by)
			}
		})
	}
}

// A chat that begins the week, whichever way it comes to the account, leaves the daemon nothing to send. One that another
// account serves does not, and neither does the daemon ask for an account that takes no turns or that is not its own.
func TestForWhichWeekTheDaemonAsks(t *testing.T) {
	model := "gpt-6-astra"
	rest := func(d *unstartedCodexDaemon) {
		d.server.SchedulerRef.MarkCapacityReasonUntil(accounts.ProviderCodex, freshAccount, model, "", "", time.Now().Add(time.Hour))
	}
	works := func(d *unstartedCodexDaemon) {
		d.server.SchedulerRef.ClearCapacity(accounts.ProviderCodex, freshAccount, model)
	}
	boxFirst := func(t *testing.T, d *unstartedCodexDaemon, box *contractBox) {
		d.server.PeerSet = boxes(box.pool)
		d.reads(midweekAccount, 100, 300000)
		rest(d)
	}
	chat := func(t *testing.T, d *unstartedCodexDaemon, id string) (by string) {
		t.Helper()
		front := httptest.NewServer(d.server.Handler())
		defer front.Close()
		before := len(d.requests)
		if status, body := codexEgressPost(t, front.URL, id); status != http.StatusOK {
			t.Fatalf("a chat got %d %.200s", status, body)
		}
		if len(d.requests) > before {
			return d.requests[before].account
		}
		return "the box"
	}
	livesMidweek := func(t *testing.T, d *unstartedCodexDaemon) {
		d.server.ActiveSessions = NewActiveSessions()
		d.server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
		if _, err := d.server.Sessions.Put("codex", "chat", midweekAccount, ""); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		before func(*testing.T, *unstartedCodexDaemon, *contractBox) (servedBy string)
		by     string
		asks   int
	}{
		"nothing happened": {asks: 1},
		"a new chat":       {by: freshAccount, before: func(t *testing.T, d *unstartedCodexDaemon, _ *contractBox) string { return chat(t, d, "new") }},
		"a chat of another machine": {by: freshAccount, before: func(t *testing.T, d *unstartedCodexDaemon, _ *contractBox) string {
			codexTargetedPost(t, d.server, freshAccount)
			return d.requests[0].account
		}},
		"an old chat that has gone cold": {by: freshAccount, before: func(t *testing.T, d *unstartedCodexDaemon, _ *contractBox) string {
			livesMidweek(t, d)
			return chat(t, d, "chat")
		}},
		"a chat on another account": {by: midweekAccount, asks: 1, before: func(t *testing.T, d *unstartedCodexDaemon, _ *contractBox) string {
			livesMidweek(t, d)
			d.server.ActiveSessions.Begin("codex", "chat")()
			return chat(t, d, "chat")
		}},
		"a chat that a box takes": {by: "the box", asks: 1, before: func(t *testing.T, d *unstartedCodexDaemon, box *contractBox) string {
			boxFirst(t, d, box)
			defer works(d)
			return chat(t, d, "new")
		}},
		"a chat that a box refuses": {by: freshAccount, before: func(t *testing.T, d *unstartedCodexDaemon, box *contractBox) string {
			boxFirst(t, d, box)
			defer works(d)
			box.refuse["elsewhere"] = "at_cap"
			return chat(t, d, "new")
		}},
		"a login that OpenAI refused": {before: func(t *testing.T, d *unstartedCodexDaemon, _ *contractBox) string {
			d.server.markAccountExhaustedCredentialForAccount(d.account(t))
			return ""
		}},
		"a login that cannot be renewed": {before: func(t *testing.T, d *unstartedCodexDaemon, _ *contractBox) string {
			d.server.AccountRef.noteCredResult(d.account(t), &accounts.CodexStoredRefreshFailureError{})
			return ""
		}},
		"no room at OpenAI": {before: func(_ *testing.T, d *unstartedCodexDaemon, _ *contractBox) string { rest(d); return "" }},
		"a pause": {before: func(_ *testing.T, d *unstartedCodexDaemon, _ *contractBox) string {
			d.server.admissionGate().pause(admissionKeyFor(accounts.ProviderCodex, freshAccount, startsWeek), time.Now().Add(time.Minute))
			return ""
		}},
		"the week runs, and one on a box does not": {before: func(t *testing.T, d *unstartedCodexDaemon, _ *contractBox) string {
			box := codexBox(t, codexWeekScore("elsewhere", 0, 604800))
			d.server.PeerSet = boxes(box.pool)
			d.reads(freshAccount, 10, 300000)
			box.pool.usageForDecision(time.Now().Add(5 * time.Second))
			return ""
		}},
	} {
		t.Run(name, func(t *testing.T) {
			d, box := unbegun(t), codexBox(t, codexWeekScore("elsewhere", 50, 400000))
			by := ""
			if c.before != nil {
				by = c.before(t, d, box)
			}
			if asks := d.asksItself(newSelfStarts(), time.Now()); by != c.by || asks != c.asks {
				t.Errorf("%q served the chat, want %q, and then the daemon sent %d requests, want %d", by, c.by, asks, c.asks)
			}
		})
	}
}

func (d *unstartedCodexDaemon) account(t *testing.T) accounts.Account {
	t.Helper()
	account, ok := d.server.autoResetOwnAccount(accounts.ProviderCodex, freshAccount)
	if !ok {
		t.Fatal("no fresh account")
	}
	return account
}

// Another machine ranks by what the usage page says of a week that has not begun, for the account and for a model with a week
// of its own, whoever has just sent a chat there. The pool page says it in words until a reading shows the week running.
func TestThePagesSayWhichWeekHasNotBegun(t *testing.T) {
	d := unbegun(t)
	d.newSession(t, "new")
	for _, week := range []struct {
		used    float64
		left    int64
		unbegun bool
		fuse    string
	}{{0, 604800, true, poolFusePristine}, {1, 604000, false, poolFuseRunning}} {
		d.reads(freshAccount, week.used, week.left)
		row, usage := poolRowsOf(t, d.server)[freshAccount], d.usageStatus(t)
		if got := usage[freshAccount]["weekly_unstarted"] == true; got != week.unbegun || row.WeeklyUnstarted != got || (row.State == poolStatePristine) != got || got && row.Rank != 1 || row.Fuse == nil || row.Fuse.State != week.fuse {
			t.Errorf("a week of which %v%% is used: the usage page says %v, the pool page %+v", week.used, usage[freshAccount], row)
		}
		if _, says := usage[midweekAccount]["weekly_unstarted"]; says {
			t.Error("a week that runs is said not to have begun")
		}
	}
	const spark = "GPT-5.3-Codex-Spark"
	score := scoreFromUsageWindows(accounts.ProviderCodex, "a", append(codexWeek(30, 400000),
		accounts.UsageWindow{Name: "primary", Feature: spark, LimitWindowSeconds: 604800, ResetAfterSeconds: 604800}))
	if page := normalizedFromScore(score, time.Now()); page.WeeklyUnstarted || !normalizedFromScore(score.ModelScores[selectacct.ModelKey(spark)], time.Now()).WeeklyUnstarted {
		t.Errorf("a week of Spark that has not begun beside one that runs: %+v", page)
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

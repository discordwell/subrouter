package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/gorilla/websocket"
)

// PATCHES §93.2: the claim in place, and never twice. The fakes here spend as
// the providers do: a turn meets the usage-limit refusal while its meter is
// spent, and a claim of the next reset gives the meter back. No test sends a
// request to a real provider.

func setAutoResetWaitForTest(t *testing.T, claude, codex time.Duration) {
	t.Helper()
	prevClaude, prevCodex := autoResetClaudeWait, autoResetCodexWait
	autoResetClaudeWait, autoResetCodexWait = claude, codex
	t.Cleanup(func() { autoResetClaudeWait, autoResetCodexWait = prevClaude, prevCodex })
}

// setAutoResetClock moves the daemon's decision clock.
func setAutoResetClock(server Server, now func() time.Time) {
	memory := server.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	memory.now = now
	memory.mu.Unlock()
}

func later(d time.Duration) func() time.Time {
	return func() time.Time { return time.Now().Add(d) }
}

// noResetWaits has claims wait out a 429 in no time, and returns the waits.
func noResetWaits(t *testing.T) *[]time.Duration {
	var waits []time.Duration
	sleep := claudeResetSleep
	claudeResetSleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	t.Cleanup(func() { claudeResetSleep = sleep })
	return &waits
}

// claudeClaimProfile is one Claude account as the fake Anthropic counts it.
type claudeClaimProfile struct {
	week, fable float64 // percent used
	// grants are its saved resets, next first; true is a Fable reset.
	grants []bool
	// stuck refuses every turn with the weekly limit, whatever the meters.
	stuck bool
	// reorderAtLimit lists the grants last first while at a limit.
	reorderAtLimit bool
	// usableEarly lists the grants usable now before any limit is reached.
	usableEarly bool
	// roll is how far ahead both meters roll; 0 is three days.
	roll time.Duration
	// ends is when its week reset expires; zero is 17 days ahead.
	ends time.Time
	// block, when set, changes the reset block a read gets.
	block func(map[string]any)
	// used is how many of its resets were used, and shown what the usage page
	// still shows instead (claudeClaimFake.behind).
	used  int
	shown *claudeClaimProfile
	// silent leaves the resets out of its usage page.
	silent bool
}

// claudeClaimFake is a fake Anthropic shared by every daemon that holds its
// profiles. It counts the claims; hold, when set, keeps each claim waiting
// until it is closed; answer, when set, answers a claim instead of using the
// reset.
type claudeClaimFake struct {
	t        *testing.T
	mu       sync.Mutex
	profiles map[string]*claudeClaimProfile
	claims   int
	// reads counts the usage reads, the reset block's among them.
	reads    int
	served   []string
	hold     chan struct{}
	answer   func() (int, string)
	claiming chan struct{}
	// lost loses the answer to a claim that is carried out, and behind has the
	// usage page show what it showed before such a claim.
	lost, behind bool
	// requests are the request ids that came, in order. The same request again is
	// the same claim.
	requests []string
	// gateFirst, when set, holds the first turn until it is closed.
	gateFirst chan struct{}
	gated     bool
}

func newClaudeClaimFake(t *testing.T, profiles map[string]*claudeClaimProfile) *claudeClaimFake {
	return &claudeClaimFake{t: t, profiles: profiles, claiming: make(chan struct{}, 16)}
}

func (f *claudeClaimFake) set(name string, change func(*claudeClaimProfile)) {
	f.mu.Lock()
	change(f.profiles[name])
	f.mu.Unlock()
}

func (f *claudeClaimFake) counts() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.claims, append([]string(nil), f.served...)
}

func (f *claudeClaimFake) grantJSON(p *claudeClaimProfile, i int) map[string]any {
	atLimit := p.week >= 100 || p.fable >= 100
	grant := map[string]any{"id": fmt.Sprintf("week_reset_%d", p.used+i), "resets_total": 1, "resets_left": 1, "usable_now": atLimit || p.usableEarly,
		"use_requires_limit": true, "ends_at": time.Now().Add(17 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"clears": []string{"seven_day", "seven_day_overage_included"}}
	if !p.ends.IsZero() {
		grant["ends_at"] = p.ends.UTC().Format(time.RFC3339)
	}
	if p.grants[i] {
		grant["id"] = fmt.Sprintf("fable_reset_%d", p.used+i)
		grant["clears"] = []string{"seven_day_overage_included"}
		grant["ends_at"] = time.Now().Add(100 * 24 * time.Hour).UTC().Format(time.RFC3339)
	}
	return grant
}

// anthropic answers the daemon's own calls: usage reads, the profile, claims.
func (f *claudeClaimFake) anthropic(req *http.Request) (*http.Response, error) {
	respond := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	name := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer tok-")
	f.mu.Lock()
	p := f.profiles[name]
	f.mu.Unlock()
	if p == nil {
		f.t.Errorf("the fake Anthropic got %s %s for no profile", req.Method, req.URL.Path)
		return respond(http.StatusNotFound, `{}`)
	}
	switch {
	case req.URL.Path == "/api/oauth/usage":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reads++
		if p.shown != nil {
			p = p.shown
		}
		grants := []any{}
		for i := range p.grants {
			grants = append(grants, f.grantJSON(p, i))
		}
		atLimit := p.week >= 100 || p.fable >= 100
		if atLimit && p.reorderAtLimit {
			for i, j := 0, len(grants)-1; i < j; i, j = i+1, j-1 {
				grants[i], grants[j] = grants[j], grants[i]
			}
		}
		block := map[string]any{"eligible": true, "at_limit": atLimit, "grants": grants}
		if len(grants) > 0 {
			block["next_grant_id"] = grants[0].(map[string]any)["id"]
		}
		if p.block != nil {
			p.block(block)
		}
		if p.silent {
			block = nil
		}
		roll := 3 * 24 * time.Hour
		if p.roll > 0 {
			roll = p.roll
		}
		week := time.Now().Add(roll).UTC().Format(time.RFC3339)
		body, _ := json.Marshal(map[string]any{"seven_day": map[string]any{"utilization": p.week, "resets_at": week},
			"seven_day_oauth_apps": map[string]any{"utilization": p.fable, "resets_at": week}, "cedar_ember": block})
		return respond(http.StatusOK, string(body))
	case req.URL.Path == "/api/oauth/profile":
		return respond(http.StatusOK, `{"account":{"uuid":"acct-`+name+`-0001","email_address":"`+name+`@example.com"},"organization":{"uuid":"org-`+name+`-0001"}}`)
	case req.Method == http.MethodPost && req.URL.Path == "/api/organizations/org-"+name+"-0001/reset_rate_limits":
		var asked struct {
			Grant   string `json:"grant_id"`
			Request string `json:"request_id"`
		}
		_ = json.NewDecoder(req.Body).Decode(&asked)
		f.mu.Lock()
		f.claims++
		again := slices.Contains(f.requests, asked.Request) && p.used > 0
		f.requests = append(f.requests, asked.Request)
		hold, answer := f.hold, f.answer
		f.mu.Unlock()
		f.claiming <- struct{}{}
		if hold != nil {
			select {
			case <-hold:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		if answer != nil {
			status, body := answer()
			return respond(status, body)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if again {
			return respond(http.StatusOK, fmt.Sprintf(`{"result":"reset","resets_left":%d}`, len(p.grants)))
		}
		if len(p.grants) == 0 || f.grantJSON(p, 0)["id"] != asked.Grant {
			return respond(http.StatusOK, `{"result":"already_used","resets_left":0}`)
		}
		if f.behind {
			before := *p
			p.shown = &before
		}
		fable := p.grants[0]
		p.grants, p.used = p.grants[1:], p.used+1
		cleared := `["seven_day","seven_day_overage_included"]`
		if fable {
			p.fable, cleared = 0, `["seven_day_overage_included"]`
		} else {
			p.week, p.fable = 0, 0
		}
		if f.lost {
			return nil, io.ErrUnexpectedEOF
		}
		return respond(http.StatusOK, fmt.Sprintf(`{"result":"reset","resets_left":%d,"cleared":%s}`, len(p.grants), cleared))
	}
	f.t.Errorf("the fake Anthropic got %s %s; only usage and profile reads and claims are expected", req.Method, req.URL.Path)
	return respond(http.StatusNotFound, `{}`)
}

// turn answers a Messages turn: the usage-limit refusal of the meter that is
// spent (the week, or for a Fable turn the Fable meter), else a message.
func (f *claudeClaimFake) turn(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	if gate := f.gateFirst; gate != nil && !f.gated {
		f.gated = true
		f.mu.Unlock()
		<-gate
		f.mu.Lock()
	}
	p := f.profiles[name]
	spent := ""
	switch {
	case p == nil:
	case p.week >= 100 || p.stuck:
		spent = "7d"
	case p.fable >= 100 && strings.Contains(string(body), "claude-fable"):
		spent = "7d_oi"
	}
	status := "200"
	if spent != "" {
		status = "429"
	}
	f.served = append(f.served, name+" "+status)
	f.mu.Unlock()
	if spent != "" {
		claudeWall(spent)(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"msg_`+name+`","type":"message"}`)
}

// claudeClaimDaemon is one daemon (one worker) in front of the fake. Two of
// them with one state directory are the old and the new worker of a swap.
type claudeClaimDaemon struct {
	t      *testing.T
	server Server
	proxy  *httptest.Server
	logs   *syncBuffer
}

func (f *claudeClaimFake) daemon(t *testing.T, stateDir string) *claudeClaimDaemon {
	t.Helper()
	d := &claudeClaimDaemon{t: t, logs: &syncBuffer{}}
	claudeStore := agentclaude.Store{Dir: t.TempDir()}
	for name := range f.profiles {
		if err := claudeStore.ImportProfileCredential(name, agentclaude.CredentialInfo{
			AccessToken: "tok-" + name, RefreshToken: "refresh-" + name, SubscriptionType: "max",
			ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		dir := claudeStore.PreferredInstancePath(claudeStore.InstancePath(name))
		if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"`+name+`@example.com"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	upstream := httptest.NewServer(http.HandlerFunc(f.turn))
	t.Cleanup(upstream.Close)
	d.server = Server{
		AccountRef:        &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: claudeStore, client: &http.Client{Transport: proxyRoundTripFunc(f.anthropic)}},
		ClaudeUpstream:    mustURL(t, upstream.URL),
		SchedulerRef:      selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		Sessions:          newTestSessionStore(t),
		ActiveSessions:    NewActiveSessions(),
		Lifecycle:         NewLifecycle(),
		UsageScoreTTL:     time.Hour,
		MaxBodyBytes:      1 << 20,
		Logger:            slogJSON(d.logs),
		AutoResetStateDir: stateDir,
	}
	d.proxy = httptest.NewServer(d.server.Handler())
	t.Cleanup(d.proxy.Close)
	d.measure()
	return d
}

func (d *claudeClaimDaemon) measure() {
	d.t.Helper()
	d.server.AccountRef.InvalidateUsageWindowsCache()
	d.server.AccountRef.InvalidateUsageStatusCache()
	ctx := context.Background()
	d.server.updateSchedulerFromUsageStatusesContext(ctx, d.server.AccountRef.UsageStatuses(ctx))
}

func (d *claudeClaimDaemon) pinSession(session, account string) {
	d.t.Helper()
	if _, err := d.server.Sessions.Put("claude", session, account, ""); err != nil {
		d.t.Fatal(err)
	}
}

func (d *claudeClaimDaemon) sessionAccount(session string) string {
	assignment, _ := d.server.Sessions.Get("claude", session)
	return assignment.AccountID
}

func (d *claudeClaimDaemon) clearMarks(account string) {
	d.server.SchedulerRef.ClearExhausted(accounts.ProviderClaude, account)
	d.server.admissionGate().clearAccount(schedulerAccountProvider(accounts.ProviderClaude), account)
}

func (d *claudeClaimDaemon) decision(account string) AutoResetDecision {
	decision, _ := d.server.LastAutoResetDecision(accounts.ProviderClaude, account)
	return decision
}

// ask sends one Messages turn and returns what the client got, without
// waiting for the daemon's background work.
func (d *claudeClaimDaemon) ask(session, model string, header http.Header) claudeAnswer {
	req, err := http.NewRequest(http.MethodPost, d.proxy.URL+"/v1/messages",
		strings.NewReader(`{"model":"`+model+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		d.t.Error(err)
		return claudeAnswer{}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", session)
	for name, values := range header {
		req.Header[name] = values
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Error(err)
		return claudeAnswer{}
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return claudeAnswer{status: response.StatusCode, body: string(body)}
}

// turn is ask, then the daemon's background work settled.
func (d *claudeClaimDaemon) turn(session, model string) claudeAnswer {
	d.t.Helper()
	answer := d.ask(session, model, nil)
	settle(d.t, d.server)
	return answer
}

func waitClaiming(t *testing.T, f *claudeClaimFake) {
	t.Helper()
	select {
	case <-f.claiming:
	case <-time.After(20 * time.Second):
		t.Fatal("no claim reached the fake Anthropic")
	}
}

// heldWeek is an account holding a week reset and then a Fable reset, read
// at 95% of its week, and a spare with room.
func heldWeek() map[string]*claudeClaimProfile {
	return map[string]*claudeClaimProfile{
		"held":  {week: 95, fable: 20, grants: []bool{false, true}},
		"spare": {week: 40, fable: 10},
	}
}

// 1 and 10. A session's turn meets the weekly refusal on an account holding
// a week reset. Real mode claims once, reads usage again and sends the same
// turn again on the same account, which serves it: one answer, no error, the
// session stays, no other account sees the turn. Off and shadow make no
// claim and move the turn, as before.
func TestRealClaimsAtTheClaudeWeekWallAndServesTheTurnInPlace(t *testing.T) {
	for _, mode := range []AutoResetMode{AutoResetOff, AutoResetShadow, AutoResetReal} {
		setAutoResetForTest(t, mode, true)
		f := newClaudeClaimFake(t, heldWeek())
		d := f.daemon(t, "")
		d.pinSession("conversation", "held")
		// Anthropic refuses now; the daemon last read the week at 95%.
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		answer := d.turn("conversation", opusModel)
		claims, served := f.counts()
		if mode != AutoResetReal {
			if claims != 0 || !reflect.DeepEqual(served, []string{"held 429", "spare 200"}) ||
				!strings.Contains(answer.body, "msg_spare") || d.sessionAccount("conversation") != "spare" {
				t.Fatalf("mode %s: %d claims, served %v, answer %+v, session on %q; want no claim and the turn moved to spare",
					mode, claims, served, answer, d.sessionAccount("conversation"))
			}
			continue
		}
		if claims != 1 || !reflect.DeepEqual(served, []string{"held 429", "held 200"}) {
			t.Fatalf("real: %d claims and served %v, want one claim and the turn sent again on held", claims, served)
		}
		if answer.status != http.StatusOK || !strings.Contains(answer.body, "msg_held") || d.sessionAccount("conversation") != "held" {
			t.Fatalf("real: the client got %+v and the session is on %q, want held's answer and the session where it was",
				answer, d.sessionAccount("conversation"))
		}
		decision := d.decision("held")
		if decision.Verdict != AutoResetClaimed || decision.Kind != "week" || decision.Reset != "week_reset_0" ||
			decision.Turn != autoResetTurnWaits || !strings.Contains(decision.Reason, "the week back") {
			t.Fatalf("real: last decision %+v, want the week reset claimed and the week read back", decision)
		}
		if lines := jsonLogLines(d.logs, autoResetFinishedMessage); len(lines) != 1 || lines[0]["verdict"] != "claimed" || lines[0]["level"] != "WARN" {
			t.Fatalf("real: finish lines %v", lines)
		}
	}
}

// Somebody with one account meets its weekly limit with a saved reset in hand, after a
// quiet day or on the day that he installed the daemon, and got a 429: the rest of the
// pool can carry the work, said the daemon. The reset is used when there is no such rest,
// and by nobody whose chats go on without it.
func TestAResetIsUsedWhenNobodyHasAnythingLeft(t *testing.T) {
	quiet := map[string]float64{"held": 0.5, "spare": 0.5}
	for name, c := range map[string]struct {
		burns   map[string]float64
		spare   float64 // how used the other account's week is, 0 for none
		model   string  // what the chat runs on
		reading bool    // the daemon reads the limit before a turn meets it
		claims  int
		other   func(*claudeClaimFake, *claudeClaimDaemon) // what else is so of the other account
	}{
		"the other login is over": {burns: quiet, spare: 60, model: opusModel, claims: 1, other: func(_ *claudeClaimFake, d *claudeClaimDaemon) {
			account, _ := d.server.autoResetOwnAccount(accounts.ProviderClaude, "spare")
			d.server.AccountRef.noteCredResult(account, errors.New("Claude OAuth refresh failed: 400 invalid_grant"))
		}},
		"the other met its limit since it was read": {burns: quiet, spare: 60, model: opusModel, claims: 1, other: func(f *claudeClaimFake, d *claudeClaimDaemon) {
			f.set("spare", func(p *claudeClaimProfile) { p.week = 100 })
			d.pinSession("another", "spare")
			d.turn("another", opusModel)
		}},
		"the other week comes back within hours": {burns: quiet, spare: 60, model: opusModel, reading: true, other: func(f *claudeClaimFake, _ *claudeClaimDaemon) {
			f.set("spare", func(p *claudeClaimProfile) { p.week, p.roll = 100, 3*time.Hour })
		}},
		"the next reset gives back Fable, which no chat uses": {burns: quiet, model: opusModel, reading: true, other: func(f *claudeClaimFake, _ *claudeClaimDaemon) {
			f.set("held", func(p *claudeClaimProfile) { p.fable, p.grants = 100, []bool{true} })
		}},
		"a box has room": {burns: quiet, model: opusModel, reading: true, other: func(_ *claudeClaimFake, d *claudeClaimDaemon) {
			box := newClaudeClaimFake(d.t, map[string]*claudeClaimProfile{"elsewhere": {week: 60}}).daemon(d.t, "")
			d.server.PeerSet = boxes(boxOf(config.Box{Address: box.proxy.URL}))
		}},
		"installed today":                      {model: opusModel, claims: 1},
		"a quiet day":                          {burns: quiet, model: opusModel, claims: 1},
		"a quiet day, read before":             {burns: quiet, model: opusModel, reading: true, claims: 1},
		"the other account is spent too":       {burns: quiet, spare: 100, model: opusModel, claims: 1},
		"the other account has room":           {burns: quiet, spare: 60, model: opusModel},
		"the only chat runs on Haiku":          {burns: quiet, model: "claude-haiku-5", reading: true},
		"the other has room, read before that": {burns: quiet, spare: 60, model: opusModel, reading: true},
	} {
		t.Run(name, func(t *testing.T) {
			setAutoResetForTest(t, AutoResetReal, true)
			setAutoResetWorthForTest(t, true)
			profiles := map[string]*claudeClaimProfile{"held": {week: 95, grants: []bool{false}}}
			if c.spare > 0 {
				profiles["spare"] = &claudeClaimProfile{week: c.spare}
			}
			f := newClaudeClaimFake(t, profiles)
			d := f.daemon(t, "")
			if c.burns != nil {
				d.server.AccountRef.SetUsageHistory(claudeWeekBurns(t, c.burns))
			}
			d.pinSession("conversation", "held")
			d.turn("conversation", c.model)
			if c.other != nil {
				c.other(f, d)
			}
			f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
			if c.reading {
				d.measure()
				d.server.autoResetPass(t.Context())
				settle(t, d.server)
			} else if answer := d.turn("conversation", c.model); answer.status != http.StatusOK {
				t.Errorf("the turn got %d %.200s", answer.status, answer.body)
			}
			if claims, _ := f.counts(); claims != c.claims {
				t.Errorf("%d claims, want %d: %s", claims, c.claims, d.decision("held").Reason)
			}
		})
	}
}

// Accounts that run out together each used their reset though one week was enough for all
// their chats. One is used when passes overlap, and by a turn that meets its limit beside
// a pass: it goes on to the account that got its week back. The story
// accounts-that-run-out-in-the-same-second has the turns alone.
func TestOneResetIsUsedForAPoolThatRanOut(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	setAutoResetWorthForTest(t, true)
	profiles := map[string]*claudeClaimProfile{}
	for i := range 4 {
		profiles[fmt.Sprint("a", i)] = &claudeClaimProfile{week: 95, grants: []bool{false}}
	}
	f := newClaudeClaimFake(t, profiles)
	d := f.daemon(t, t.TempDir())
	for i := range 4 {
		d.pinSession(fmt.Sprint("chat", i), fmt.Sprint("a", i))
		d.turn(fmt.Sprint("chat", i), opusModel)
	}
	for name := range profiles {
		f.set(name, func(p *claudeClaimProfile) { p.week = 100 })
	}
	f.hold, f.gateFirst = make(chan struct{}), make(chan struct{})
	before, sent := f.counts()
	var turn, passes sync.WaitGroup
	turn.Go(func() { // sent before the daemon reads the limits, and refused after
		if answer := d.ask("chat0", opusModel, nil); answer.status != http.StatusOK {
			t.Errorf("the turn beside the passes got %d %.200s", answer.status, answer.body)
		}
	})
	waitUntil(t, "the turn is sent", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.gated })
	d.measure()
	for range 3 {
		passes.Go(func() { d.server.autoResetPass(t.Context()) })
	}
	waitClaiming(t, f)
	passes.Wait()
	close(f.gateFirst)
	waitUntil(t, "the turn is refused", func() bool { _, served := f.counts(); return len(served) > len(sent) })
	time.Sleep(200 * time.Millisecond) // a second claim would be out by now
	close(f.hold)
	turn.Wait()
	settle(t, d.server)
	if claims, _ := f.counts(); claims-before != 1 {
		t.Errorf("%d resets used, want 1", claims-before)
	}
}

// The setting is of the whole process, and a saved reset is the tenant's own: a tenant's turn at the wall uses none up.
func TestTheOperatorsSettingClaimsNoResetOfATenant(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	profiles := heldWeek()
	delete(profiles, "spare")
	f := newClaudeClaimFake(t, profiles)
	d := f.daemon(t, "")
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("team")
	if err != nil {
		t.Fatal(err)
	}
	if err := (agentclaude.Store{Dir: filepath.Join(registry.Dir(created.ID), "codex")}).ImportProfileCredential("held", agentclaude.CredentialInfo{
		AccessToken: "tok-held", RefreshToken: "refresh-held", SubscriptionType: "max", ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	base := d.server
	base.Transport = proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/messages" {
			return http.DefaultTransport.RoundTrip(r)
		}
		return f.anthropic(r)
	})
	hosted := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
	d.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/t/" + key + r.URL.Path
		hosted.ServeHTTP(w, r)
	}))
	defer d.proxy.Close()
	read, err := http.Get(d.proxy.URL + "/_subrouter/usage-status")
	if err != nil {
		t.Fatal(err)
	}
	_ = read.Body.Close()
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	// A pinned turn waits for no claim: one that its limit asks for is made after it was answered.
	d.ask("pinned", opusModel, http.Header{"X-Subrouter-Account-Id": {"held"}})
	settle(t, d.server)
	answer := d.turn("conversation", opusModel)
	if claims, served := f.counts(); claims != 0 || !slices.Contains(served, "held 429") {
		t.Fatalf("%d claims for the tenant, whose turn was served %v and got %+v", claims, served, answer)
	}
}

// 2. Three more turns for the account arrive while the claim runs: two
// sessions' and a new session's. Each waits before anything is sent, and all
// four are served on the account after the claim, which is sent once.
func TestTurnsThatArriveWhileTheClaimRunsWaitOnTheSameAccount(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": {week: 95, grants: []bool{false}}})
	f.hold = make(chan struct{})
	d := f.daemon(t, "")
	for _, session := range []string{"one", "two", "three"} {
		d.pinSession(session, "held")
	}
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	answers := make(chan claudeAnswer, 4)
	go func() { answers <- d.ask("one", opusModel, nil) }()
	waitClaiming(t, f)
	for _, session := range []string{"two", "three", "new"} {
		go func() { answers <- d.ask(session, opusModel, nil) }()
	}
	deadline := time.Now().Add(20 * time.Second)
	for d.server.Lifecycle.ActiveProxyRequests() < 4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	if _, served := f.counts(); !reflect.DeepEqual(served, []string{"held 429"}) {
		t.Fatalf("while the claim ran Anthropic served %v, want only the first turn's refusal", served)
	}
	close(f.hold)
	for range 4 {
		select {
		case answer := <-answers:
			if answer.status != http.StatusOK || !strings.Contains(answer.body, "msg_held") {
				t.Fatalf("a turn got %+v, want held's answer", answer)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("a waiting turn was never answered")
		}
	}
	settle(t, d.server)
	claims, served := f.counts()
	if claims != 1 || !reflect.DeepEqual(served, []string{"held 429", "held 200", "held 200", "held 200", "held 200"}) {
		t.Fatalf("%d claims, served %v; want one claim and every turn served on held", claims, served)
	}
	for _, session := range []string{"one", "two", "three", "new"} {
		if got := d.sessionAccount(session); got != "held" {
			t.Fatalf("session %s is on %q, want held", session, got)
		}
	}
}

// codexClaimAccount is one Codex account as the fake ChatGPT counts it.
type codexClaimAccount struct {
	used    float64
	credits []accounts.RateLimitResetCredit
	// resetAfter is the seconds to the week's roll; 0 is six days.
	resetAfter int64
	// window is the length of its long window in seconds; 0 is a week.
	window int64
	// goesOn is whether its page says that it has credits beside the plan.
	goesOn bool
	// shown is the account before its last consume, for pages that are behind.
	shown *codexClaimAccount
}

// codexClaimFake is a fake ChatGPT whose accounts spend: a turn meets the
// usage limit while the week is spent, and a consume gives the week back.
type codexClaimFake struct {
	t        *testing.T
	mu       sync.Mutex
	accounts map[string]*codexClaimAccount
	byAuth   map[string]string
	consumes int
	creates  int
	served   []string
	// consumeStatus, when set, answers a consume with that status and consumeBody
	// instead.
	consumeStatus int
	consumeBody   string
	// rateLimited answers so many consumes with a 429 first, whose Retry-After is
	// retryAfter. redeemIDs are the redeem_request_ids that came.
	rateLimited int
	retryAfter  string
	redeemIDs   []string
	// lost loses the answer to a consume that is carried out.
	lost bool
	// behind is how many usage pages after a consume still show the account as it
	// was before.
	behind int
	// outputFirst makes a socket turn forward output before its refusal.
	outputFirst bool
	// unknownAfterFirstList lists every credit with a reset_type this daemon
	// does not know from the second credit-list read on.
	unknownAfterFirstList bool
	creditLists           int
	// consumeHold, when set, keeps each consume waiting until it is closed;
	// consuming gets a value as each one arrives.
	consumeHold chan struct{}
	consuming   chan struct{}
	server      Server
	proxy       *httptest.Server
	logs        *syncBuffer
}

func newCodexClaimFake(t *testing.T, held map[string]*codexClaimAccount) *codexClaimFake {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")} // whose parent is its state, and each machine has one of its own
	for id := range held {
		if err := store.SaveStored(proxyStoredOAuthAccount(id, strings.Split(id, "@")[0], time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	f := &codexClaimFake{t: t, accounts: held, byAuth: map[string]string{}, logs: &syncBuffer{}, consuming: make(chan struct{}, 16)}
	stored := storedPoolAccounts(t, store)
	for _, account := range stored {
		f.byAuth[account.AuthorizationHeader()] = account.ID
	}
	upstream := httptest.NewServer(http.HandlerFunc(f.turn))
	t.Cleanup(upstream.Close)
	f.server = Server{
		AccountRef:            NewAccountRef(store, stored, &http.Client{Transport: proxyRoundTripFunc(f.chatgpt)}),
		CodexUpstream:         mustURL(t, upstream.URL),
		Sessions:              newTestSessionStore(t),
		ActiveSessions:        NewActiveSessions(),
		Lifecycle:             NewLifecycle(),
		SchedulerRef:          selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		UsageScoreTTL:         time.Hour,
		MaxBodyBytes:          1 << 20,
		CodexOverloadFailover: withoutCapacityRetry(),
		Logger:                slogJSON(f.logs),
	}.normalized()
	f.proxy = newProxyTestServer(t, f.server.Handler())
	f.measure()
	return f
}

func (f *codexClaimFake) measure() {
	f.t.Helper()
	f.server.AccountRef.InvalidateUsageWindowsCache()
	f.server.AccountRef.InvalidateUsageStatusCache()
	ctx := context.Background()
	f.server.updateSchedulerFromUsageStatusesContext(ctx, f.server.AccountRef.UsageStatuses(ctx))
}

// byHand is `sr codex reset` of the held account, whose row he saw as seen.
func (f *codexClaimFake) byHand(seen *SeenReset) RateLimitResetResult {
	return f.server.rateLimitResetOne(f.t.Context(), heldCodex, redeemAsk{anytime: true, patient: true, byHand: true, seen: seen})
}

func (f *codexClaimFake) set(id string, change func(*codexClaimAccount)) {
	f.mu.Lock()
	change(f.accounts[id])
	f.mu.Unlock()
}

func (f *codexClaimFake) counts() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.consumes, append([]string(nil), f.served...)
}

// pinSession has the session live on account, with its cache there.
func (f *codexClaimFake) pinSession(session, account string) {
	f.t.Helper()
	if _, err := f.server.Sessions.Put("codex", session, account, ""); err != nil {
		f.t.Fatal(err)
	}
	if err := f.server.Sessions.NoteAnswered("codex", session, time.Now()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *codexClaimFake) sessionAccount(session string) string {
	assignment, _ := f.server.Sessions.Get("codex", session)
	return assignment.AccountID
}

func (f *codexClaimFake) clearMarks(account string) {
	f.server.SchedulerRef.ClearExhausted(accounts.ProviderCodex, account)
	f.server.admissionGate().clearAccount(schedulerAccountProvider(accounts.ProviderCodex), account)
}

func (f *codexClaimFake) decision(account string) AutoResetDecision {
	decision, _ := f.server.LastAutoResetDecision(accounts.ProviderCodex, account)
	return decision
}

func (f *codexClaimFake) post(session string) (int, string) {
	f.t.Helper()
	status, body := codexEgressPost(f.t, f.proxy.URL, session)
	settle(f.t, f.server)
	return status, body
}

func (f *codexClaimFake) chatgpt(req *http.Request) (*http.Response, error) {
	respond := func(status int, body []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(string(body))), Request: req}, nil
	}
	if req.URL.Path == "/backend-api/wham/rate-limit-reset-credits/consume" {
		f.mu.Lock()
		hold := f.consumeHold
		f.mu.Unlock()
		f.consuming <- struct{}{}
		if hold != nil {
			<-hold
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.byAuth[req.Header.Get("Authorization")]
	account := f.accounts[id]
	if account == nil {
		f.t.Errorf("a request %s %s on an unknown credential", req.Method, req.URL.Path)
		return respond(http.StatusNotFound, nil)
	}
	switch req.URL.Path {
	case "/backend-api/wham/usage":
		if f.behind > 0 && account.shown != nil {
			f.behind--
			account = account.shown
		}
		available := 0
		for _, credit := range account.credits {
			if credit.Status == "available" {
				available++
			}
		}
		resetAfter := cmp.Or(account.resetAfter, 518400)
		body, _ := json.Marshal(map[string]any{"plan_type": "pro", "credits": map[string]any{"has_credits": account.goesOn, "unlimited": account.goesOn},
			"rate_limit": map[string]any{"limit_reached": account.used >= 100, "primary_window": map[string]any{
				"used_percent": account.used, "limit_window_seconds": cmp.Or(account.window, 604800), "reset_after_seconds": resetAfter}},
			"rate_limit_reset_credits": map[string]any{"available_count": available}})
		return respond(http.StatusOK, body)
	case "/backend-api/wham/rate-limit-reset-credits":
		f.creditLists++
		credits := append([]accounts.RateLimitResetCredit(nil), account.credits...)
		if f.unknownAfterFirstList && f.creditLists > 1 {
			for i := range credits {
				credits[i].ResetType = "codex_something_else"
			}
		}
		body, _ := json.Marshal(map[string]any{"credits": credits})
		return respond(http.StatusOK, body)
	case "/backend-api/wham/rate-limit-reset-credits/consume":
		f.consumes++
		var consume struct {
			CreditID string `json:"credit_id"`
			RedeemID string `json:"redeem_request_id"`
		}
		_ = json.NewDecoder(req.Body).Decode(&consume)
		f.redeemIDs = append(f.redeemIDs, consume.RedeemID)
		if f.rateLimited > 0 {
			f.rateLimited--
			response, err := respond(http.StatusTooManyRequests, []byte(`{}`))
			response.Header.Set("Retry-After", f.retryAfter)
			return response, err
		}
		if f.consumeStatus != 0 {
			return respond(f.consumeStatus, []byte(cmp.Or(f.consumeBody, `{"error":"no"}`)))
		}
		for i := range account.credits {
			if account.credits[i].ID == consume.CreditID && account.credits[i].Status == "available" {
				before := *account
				before.credits = slices.Clone(account.credits)
				account.credits[i].Status = "redeemed"
				account.used, account.resetAfter, account.shown = 0, cmp.Or(account.window, 604800), &before
				if f.lost {
					return nil, io.ErrUnexpectedEOF
				}
				body, _ := json.Marshal(map[string]any{"credit": account.credits[i]})
				return respond(http.StatusOK, body)
			}
		}
		return respond(http.StatusBadRequest, []byte(`{"error":"unknown credit"}`))
	}
	f.t.Errorf("the fake ChatGPT got %s %s", req.Method, req.URL.Path)
	return respond(http.StatusNotFound, nil)
}

// turn answers a Codex turn over HTTP or a socket: the usage limit while the
// week is spent, else a completed answer.
func (f *codexClaimFake) turn(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	id := f.byAuth[r.Header.Get("Authorization")]
	account := f.accounts[id]
	f.mu.Unlock()
	spent := func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return account != nil && account.used >= 100
	}
	if websocket.IsWebSocketUpgrade(r) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			f.mu.Lock()
			f.creates++
			outputFirst := f.outputFirst
			f.mu.Unlock()
			if !spent() {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_`+id+`"}}`))
				continue
			}
			if outputFirst {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"partial"}`))
			}
			_ = conn.WriteMessage(websocket.TextMessage,
				[]byte(`{"type":"error","error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":518400}}`))
		}
	}
	status := "200"
	if spent() {
		status = "429"
	}
	f.mu.Lock()
	f.served = append(f.served, id+" "+status)
	f.mu.Unlock()
	if status == "429" {
		codexWall(w, r)
		return
	}
	_, _ = io.Copy(io.Discard, r.Body)
	codexEgressWriteCompleted(w, id)
}

func heldCodexCredits(ids ...string) []accounts.RateLimitResetCredit {
	credits := make([]accounts.RateLimitResetCredit, 0, len(ids))
	for i, id := range ids {
		credits = append(credits, autoResetTestCredit(id, time.Duration(5+i)*24*time.Hour))
	}
	return credits
}

// 3, Codex over HTTP: the usage-limit refusal on an account with a credit.
// The credit is redeemed once and the same turn is served on the account.
func TestRealRedeemsACodexCreditAtTheWallAndServesTheTurnInPlace(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{
		heldCodex:  {used: 90, credits: heldCodexCredits("credit-soon", "credit-late")},
		spareCodex: {used: 30},
	})
	f.pinSession("conversation", heldCodex)
	f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
	status, body := f.post("conversation")
	consumes, served := f.counts()
	if status != http.StatusOK || !strings.Contains(body, "served-from-"+heldCodex) || consumes != 1 ||
		!reflect.DeepEqual(served, []string{heldCodex + " 429", heldCodex + " 200"}) || f.sessionAccount("conversation") != heldCodex {
		t.Fatalf("the turn got %d %.200q; %d consumes, served %v, session on %q; want one redeem and the turn served on held",
			status, body, consumes, served, f.sessionAccount("conversation"))
	}
	if decision := f.decision(heldCodex); decision.Verdict != AutoResetClaimed || decision.Reset != "credit-soon" ||
		!strings.Contains(decision.Reason, "the credit credit-soon was redeemed") {
		t.Fatalf("last decision %+v, want credit-soon claimed", decision)
	}
}

// On a new machine the daemon reads its accounts' limits for the choice, and nobody has
// opened the usage page yet. It knows the Codex resets from those readings all the same,
// and uses one at the limit.
func TestACodexResetIsKnownBeforeAnybodyLooks(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 90, credits: heldCodexCredits("credit")}})
	ref := f.server.AccountRef
	ref.InvalidateUsageStatusCache()
	ref.usageStatusMu.Lock()
	ref.lastGoodUsage = nil // the page that the fake asked for
	ref.usageStatusMu.Unlock()
	ref.sharedHeldResets().counts = map[string]codexCount{}
	ref.InvalidateUsageWindowsCache()
	f.server.ScoreOAuthAccounts(t.Context(), ref.All())
	f.pinSession("conversation", heldCodex)
	f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
	if status, body := f.post("conversation"); status != http.StatusOK {
		t.Errorf("the turn got %d %.200s: %s", status, body, f.decision(heldCodex).Reason)
	}
}

// In four of five redeems of December 2026 OpenAI's page still showed the spent week
// when the daemon read it. The chat that waited for the redeem was moved, and the
// account with the new week was passed over for six days or until a later reading.
func TestACodexChatStaysThoughThePageStillShowsTheOldWeek(t *testing.T) {
	for _, lost := range []bool{false, true} {
		setAutoResetForTest(t, AutoResetReal, true)
		f := newCodexClaimFake(t, map[string]*codexClaimAccount{
			heldCodex:  {used: 90, credits: heldCodexCredits("credit")},
			spareCodex: {used: 30},
		})
		f.pinSession("conversation", heldCodex)
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
		f.behind, f.lost = 2, lost
		for turn := 1; turn <= 2; turn++ {
			if _, body := f.post("conversation"); !strings.Contains(body, "served-from-"+heldCodex) {
				_, served := f.counts()
				t.Errorf("answer lost %v, turn %d got %.200q; OpenAI saw %v, want it served on the account whose reset was used", lost, turn, body, served)
			}
			f.measure() // the second page that is behind
		}
		if consumes, _ := f.counts(); consumes != 1 || f.behind != 0 {
			t.Errorf("answer lost %v: %d redeems and %d late pages left, want one redeem and every late page read", lost, consumes, f.behind)
		}
		// The page of the new week counts at once, also when that is used up already.
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
		f.measure()
		_, before := f.counts()
		f.post("another")
		if _, served := f.counts(); !reflect.DeepEqual(served[len(before):], []string{spareCodex + " 200"}) {
			t.Errorf("answer lost %v: a new chat after the new week was read as spent went to %v, want the spare alone", lost, served[len(before):])
		}
	}
}

// The bug of §170.2: a 429 to the consume ended a claim at the wall, and the
// account stayed shut until a reading showed its week back. The claim waits as long
// as OpenAI says, else 30 and 60 seconds, and sends the same request again. The turn
// is served in place, and a redeem by hand waits too. A wait past the bound is not
// taken, and neither is one by the sweep, which goes on to the next account.
func TestAConsumeThatIsRateLimitedIsSentAgain(t *testing.T) {
	for _, c := range []struct {
		name       string
		times      int
		retryAfter string
		waits      []time.Duration
		redeemed   bool
	}{
		{"once, with a time", 1, "20", []time.Duration{20 * time.Second}, true},
		{"twice, without one", 2, "", []time.Duration{30 * time.Second, 60 * time.Second}, true},
		{"three times", 3, "", []time.Duration{30 * time.Second, 60 * time.Second}, false},
		{"for five minutes", 1, "300", nil, false},
	} {
		start := func(t *testing.T) (*codexClaimFake, *[]time.Duration) {
			waits := noResetWaits(t)
			f := newCodexClaimFake(t, map[string]*codexClaimAccount{
				heldCodex:  {used: 90, credits: heldCodexCredits("credit-soon", "credit-late")},
				spareCodex: {used: 30},
			})
			f.rateLimited, f.retryAfter = c.times, c.retryAfter
			f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
			return f, waits
		}
		check := func(t *testing.T, f *codexClaimFake, waits []time.Duration, want []time.Duration) {
			t.Helper()
			f.wantConsumes("in all", len(want)+1)
			if ids := slices.Compact(slices.Clone(f.redeemIDs)); len(ids) != 1 || ids[0] == "" || !reflect.DeepEqual(waits, want) {
				t.Fatalf("waited %v under the requests %v, want %v and one request sent again", waits, f.redeemIDs, want)
			}
		}
		t.Run(c.name+", at the wall", func(t *testing.T) {
			setAutoResetForTest(t, AutoResetReal, true)
			f, waits := start(t)
			f.pinSession("conversation", heldCodex)
			by, verdict := heldCodex, AutoResetClaimed
			if !c.redeemed {
				by, verdict = spareCodex, AutoResetFailed
			}
			if status, body := f.post("conversation"); status != http.StatusOK || !strings.Contains(body, "served-from-"+by) {
				t.Fatalf("the turn got %d %.200q, want %s to serve it", status, body, by)
			}
			check(t, f, *waits, c.waits)
			if d := f.decision(heldCodex); d.Verdict != verdict {
				t.Fatalf("last decision %+v, want %s", d, verdict)
			}
		})
		t.Run(c.name+", by hand", func(t *testing.T) {
			f, waits := start(t)
			if result := f.byHand(nil); result.Reset != c.redeemed {
				t.Fatalf("the redeem came to %+v", result)
			}
			check(t, f, *waits, c.waits)
		})
		t.Run(c.name+", in a sweep", func(t *testing.T) {
			f, waits := start(t)
			f.server.rateLimitResetAllAccounts(t.Context(), false, 0)
			check(t, f, *waits, nil)
		})
	}
}

// 3, the socket and the peer. A Codex socket turn at the wall does not wait: the
// socket is closed for a reconnect onto another account. A turn that another daemon
// forwarded waits a little, since that daemon soon takes a silent box for a dead one
// (§171.5): it stays when the claim is quick, and is moved when it is not. The claim
// runs once either way.
func TestTurnsThatCannotWaitLongGetTodaysAnswerAndTheClaimStillRuns(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	t.Run("a codex socket turn", func(t *testing.T) {
		f := newCodexClaimFake(t, map[string]*codexClaimAccount{
			heldCodex:  {used: 90, credits: heldCodexCredits("credit")},
			spareCodex: {used: 30},
		})
		f.pinSession("socket", heldCodex)
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
		conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.proxy.URL, "http")+"/v1/responses",
			http.Header{"X-Subrouter-Session": []string{"socket"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		response.Body.Close()
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, body, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseTryAgainLater) {
			t.Fatalf("the socket got %q, %v; want today's 1013 for a reconnect", body, err)
		}
		settle(t, f.server)
		if consumes, _ := f.counts(); consumes != 1 {
			t.Fatalf("%d consumes, want the claim to run once", consumes)
		}
		if decision := f.decision(heldCodex); decision.Verdict != AutoResetClaimed {
			t.Fatalf("last decision %+v, want claimed", decision)
		}
		// The relay marked the account at the wall; the redeem clears it.
		f.pinSession("after", heldCodex)
		if _, body := f.post("after"); !strings.Contains(body, "served-from-"+heldCodex) {
			t.Fatalf("a turn after the claim got %.200q, want it served on the revived account", body)
		}
	})
	for _, c := range []struct {
		name   string
		slow   bool
		served []string
	}{
		{"a turn a peer forwarded", false, []string{"held 429", "held 200"}},
		{"a turn a peer forwarded, and the claim is slow", true, []string{"held 429", "spare 200"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, answered := newClaudeClaimFake(t, heldWeek()), func() {}
			if c.slow {
				was := forwardedClaimWait
				forwardedClaimWait = 200 * time.Millisecond
				t.Cleanup(func() { forwardedClaimWait = was })
				f.hold = make(chan struct{})
				answered = sync.OnceFunc(func() { close(f.hold) })
				time.AfterFunc(5*time.Second, answered)
			}
			d := f.daemon(t, "")
			d.pinSession("forwarded", "held")
			f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
			asked := time.Now()
			answer := d.ask("forwarded", opusModel, http.Header{remotePoolHopHeader: {"1"}})
			if took := time.Since(asked); took > 4*time.Second {
				t.Errorf("the forwarded turn was answered after %v, too late for the daemon that sent it", took)
			}
			answered()
			settle(t, d.server)
			if claims, served := f.counts(); answer.status != http.StatusOK || !reflect.DeepEqual(served, c.served) || claims != 1 {
				t.Fatalf("the forwarded turn got %+v; served %v and %d claims; want %v and one claim", answer, served, claims, c.served)
			}
		})
	}
}

// 4. A claim that fails, may have landed, or outlasts the turn's wait leaves
// the turn exactly today's answer (moved to spare), makes no second claim on
// the next wall, and marks no credential dead.
func TestAFailedClaimLeavesTheTurnWithTodaysAnswer(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	setAutoResetWaitForTest(t, 500*time.Millisecond, 500*time.Millisecond)
	for _, c := range []struct {
		name    string
		answer  func() (int, string)
		hold    bool
		verdict AutoResetVerdict
		reason  string
	}{
		{"anthropic refuses the token", func() (int, string) { return http.StatusForbidden, `{}` }, false, AutoResetFailed, "auth_error"},
		{"a 5xx that may have landed", func() (int, string) { return http.StatusInternalServerError, `{}` }, false, AutoResetMayHaveLanded, "may have landed"},
		{"not limited", func() (int, string) { return http.StatusOK, `{"result":"not_limited"}` }, false, AutoResetFailed, "not_limited"},
		{"the wait passes its bound", nil, true, AutoResetClaimed, "Anthropic used the reset"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{
				"held":  {week: 95, fable: 20, grants: []bool{false, false}},
				"spare": {week: 40, fable: 10},
			})
			f.answer = c.answer
			if c.hold {
				f.hold = make(chan struct{})
			}
			d := f.daemon(t, "")
			d.pinSession("conversation", "held")
			f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
			answer := d.ask("conversation", opusModel, nil)
			if c.hold {
				close(f.hold)
			}
			settle(t, d.server)
			claims, served := f.counts()
			if answer.status != http.StatusOK || !strings.Contains(answer.body, "msg_spare") || d.sessionAccount("conversation") != "spare" ||
				!reflect.DeepEqual(served, []string{"held 429", "spare 200"}) || claims != 1 {
				t.Fatalf("the turn got %+v, session on %q; served %v, %d claims; want today's move to spare after one claim",
					answer, d.sessionAccount("conversation"), served, claims)
			}
			if decision := d.decision("held"); decision.Verdict != c.verdict || !strings.Contains(decision.Reason, c.reason) {
				t.Fatalf("last decision %+v, want %s saying %q", decision, c.verdict, c.reason)
			}
			// The next wall on the account, its next reset read again since
			// the claim: no second claim.
			f.set("held", func(p *claudeClaimProfile) { p.week = 99 })
			d.measure()
			f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
			d.clearMarks("held")
			d.pinSession("second", "held")
			second := d.turn("second", opusModel)
			if claims, _ := f.counts(); claims != 1 || !strings.Contains(second.body, "msg_spare") {
				t.Fatalf("a second wall: %d claims and %+v, want no second claim and today's move", claims, second)
			}
			if decision := d.decision("held"); decision.Verdict != AutoResetNoClaim || !strings.Contains(decision.Reason, "never twice") {
				t.Fatalf("the second wall's decision %+v, want never twice", decision)
			}
			account, _ := d.server.autoResetOwnAccount(accounts.ProviderClaude, "held")
			if dead := d.server.autoResetDeadCredential(account); dead != "" {
				t.Fatalf("the account's credential is marked dead: %s", dead)
			}
		})
	}
	t.Run("a codex credit of an unknown kind at the consume", func(t *testing.T) {
		f := newCodexClaimFake(t, map[string]*codexClaimAccount{
			heldCodex:  {used: 90, credits: heldCodexCredits("credit")},
			spareCodex: {used: 30},
		})
		f.unknownAfterFirstList = true
		f.pinSession("conversation", heldCodex)
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
		status, body := f.post("conversation")
		if consumes, _ := f.counts(); consumes != 0 || status != http.StatusOK || !strings.Contains(body, "served-from-"+spareCodex) {
			t.Fatalf("%d consumes and %d %.200q, want nothing redeemed and today's move", consumes, status, body)
		}
		if decision := f.decision(heldCodex); decision.Verdict != AutoResetFailed || !strings.Contains(decision.Reason, "nothing was sent") ||
			!strings.Contains(decision.Reason, "does not know (reset_type codex_something_else)") {
			t.Fatalf("last decision %+v", decision)
		}
	})
	// A consume answered 4xx was refused, so no credit was used: failed. One
	// answered 5xx may have landed.
	for _, c := range []struct {
		name    string
		status  int
		verdict AutoResetVerdict
		reason  string
	}{
		{"a codex consume refused", http.StatusBadRequest, AutoResetFailed, "so no credit was used"},
		{"a codex consume that may have landed", http.StatusBadGateway, AutoResetMayHaveLanded, "it may have landed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCodexClaimFake(t, map[string]*codexClaimAccount{
				heldCodex:  {used: 90, credits: heldCodexCredits("credit")},
				spareCodex: {used: 30},
			})
			f.consumeStatus = c.status
			f.pinSession("conversation", heldCodex)
			f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
			status, body := f.post("conversation")
			consumes, served := f.counts()
			if status != http.StatusOK || !strings.Contains(body, "served-from-"+spareCodex) || consumes != 1 ||
				!reflect.DeepEqual(served, []string{heldCodex + " 429", spareCodex + " 200"}) {
				t.Fatalf("the turn got %d %.200q; %d consumes, served %v; want today's move after one consume", status, body, consumes, served)
			}
			if decision := f.decision(heldCodex); decision.Verdict != c.verdict || !strings.Contains(decision.Reason, c.reason) {
				t.Fatalf("last decision %+v, want %s saying %q", decision, c.verdict, c.reason)
			}
		})
	}
}

// last_claim_test.go leaves "never twice at a limit" to this test: the ten minutes, the claim of which
// nobody knows, and the reading that frees the next one. Others notice it only by the way.
//
// 5. Never twice. After a claim that landed, a wall inside 10 minutes makes
// no claim; past 10 minutes, with the reading after the claim showing the
// week back, the next wall claims. After a claim that may have landed, a
// wall past 10 minutes makes no claim until a reading shows the week back.
func TestNoSecondClaimInsideTenMinutesOrBeforeAReadingShowsTheMeterBack(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	// wall reads the account at 99% (so its session stays on it), then
	// spends it at the provider and sends a turn.
	wall := func(f *codexClaimFake, session string) (int, string) {
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = 99 })
		f.measure()
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
		f.clearMarks(heldCodex)
		f.pinSession(session, heldCodex)
		return f.post(session)
	}
	t.Run("after a claim that landed", func(t *testing.T) {
		f := newCodexClaimFake(t, map[string]*codexClaimAccount{
			heldCodex:  {used: 90, credits: heldCodexCredits("credit-1", "credit-2")},
			spareCodex: {used: 30},
		})
		if _, body := wall(f, "first"); !strings.Contains(body, "served-from-"+heldCodex) {
			t.Fatalf("the first wall: %.200q, want the turn served in place", body)
		}
		setAutoResetClock(f.server, later(5*time.Minute))
		if _, body := wall(f, "second"); !strings.Contains(body, "served-from-"+spareCodex) {
			t.Fatalf("a wall 5 minutes later: %.200q, want today's move", body)
		}
		if consumes, _ := f.counts(); consumes != 1 || !strings.Contains(f.decision(heldCodex).Reason, "no other follows within 10m0s") {
			t.Fatalf("a wall 5 minutes later: %d consumes, decision %+v; want no second claim", consumes, f.decision(heldCodex))
		}
		setAutoResetClock(f.server, later(11*time.Minute))
		if _, body := wall(f, "third"); !strings.Contains(body, "served-from-"+heldCodex) {
			t.Fatalf("a wall 11 minutes later: %.200q, want a claim and the turn served in place", body)
		}
		if consumes, _ := f.counts(); consumes != 2 {
			t.Fatalf("%d consumes, want the second claim past the floor", consumes)
		}
	})
	t.Run("after a claim that may have landed", func(t *testing.T) {
		f := newCodexClaimFake(t, map[string]*codexClaimAccount{
			heldCodex:  {used: 90, credits: heldCodexCredits("credit-1")},
			spareCodex: {used: 30},
		})
		f.consumeStatus = http.StatusBadGateway
		wall(f, "first")
		f.consumeStatus = 0
		setAutoResetClock(f.server, later(11*time.Minute))
		if _, body := wall(f, "second"); !strings.Contains(body, "served-from-"+spareCodex) {
			t.Fatalf("a wall 11 minutes later: %.200q, want today's move", body)
		}
		if consumes, _ := f.counts(); consumes != 1 || !strings.Contains(f.decision(heldCodex).Reason, "only a reading that shows the week back settles it") {
			t.Fatalf("a wall 11 minutes later: %d consumes, decision %+v; want no claim before a reading", consumes, f.decision(heldCodex))
		}
		// The week reads back (the consume had landed after all).
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = 0 })
		f.measure()
		f.server.autoResetReadings(context.Background())
		if _, body := wall(f, "third"); !strings.Contains(body, "served-from-"+heldCodex) {
			t.Fatalf("a wall after the reading: %.200q, want a claim and the turn served in place", body)
		}
		if consumes, _ := f.counts(); consumes != 2 {
			t.Fatalf("%d consumes, want the claim once the reading settled the first", consumes)
		}
	})
}

// 6. A socket turn that has forwarded output when it meets the wall is
// passed its refusal as today and never sent again; the claim runs.
func TestATurnThatHasSentOutputIsNeverHeldOrSentAgain(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{
		heldCodex:  {used: 90, credits: heldCodexCredits("credit")},
		spareCodex: {used: 30},
	})
	f.outputFirst = true
	f.pinSession("socket", heldCodex)
	f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.proxy.URL, "http")+"/v1/responses",
		http.Header{"X-Subrouter-Session": []string{"socket"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	response.Body.Close()
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var got []string
	for len(got) < 2 {
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("after %q the socket ended: %v", got, err)
		}
		got = append(got, string(body))
	}
	if !strings.Contains(got[0], "partial") || !strings.Contains(got[1], "usage_limit_reached") {
		t.Fatalf("the client got %q, want the output and then the refusal", got)
	}
	settle(t, f.server)
	f.mu.Lock()
	creates, consumes := f.creates, f.consumes
	f.mu.Unlock()
	if creates != 1 || consumes != 1 {
		t.Fatalf("the upstream got %d turns and %d consumes, want the turn once and the claim once", creates, consumes)
	}
}

// 7. The owner's condition holds in real mode: a Fable wall whose account's
// next reset is a week reset, with the week read at 98% used, claims nothing,
// and the turn gets what it gets with automatic resets off.
func TestTheOwnersConditionHoldsInRealMode(t *testing.T) {
	type outcome struct {
		answer claudeAnswer
		served []string
	}
	outcomes := map[AutoResetMode]outcome{}
	for _, mode := range []AutoResetMode{AutoResetOff, AutoResetReal} {
		setAutoResetForTest(t, mode, true)
		f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{
			"held":  {week: 98, fable: 95, grants: []bool{false}},
			"spare": {week: 40, fable: 10},
		})
		d := f.daemon(t, "")
		d.pinSession("conversation", "held")
		f.set("held", func(p *claudeClaimProfile) { p.fable = 100 })
		answer := d.turn("conversation", "claude-fable-5-2")
		claims, served := f.counts()
		if claims != 0 {
			t.Fatalf("mode %s: %d claims, want none", mode, claims)
		}
		outcomes[mode] = outcome{answer: answer, served: served}
		if mode == AutoResetReal {
			if decision := d.decision("held"); decision.Verdict != AutoResetRefusedByCondition || !strings.Contains(decision.Reason, "the week has 2.0% left") {
				t.Fatalf("last decision %+v, want refused by the condition", decision)
			}
		}
	}
	if !reflect.DeepEqual(outcomes[AutoResetReal], outcomes[AutoResetOff]) || outcomes[AutoResetOff].served[0] != "held 429" {
		t.Fatalf("real mode: %+v; with automatic resets off: %+v; want the same, after held's refusal", outcomes[AutoResetReal], outcomes[AutoResetOff])
	}
}

// 9. A draining daemon starts no claim. A drain that begins while turns wait
// lets them go with today's answer; the claim already sent goes on.
func TestADrainingDaemonStartsNoClaimAndLetsWaitingTurnsGo(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	t.Run("draining before the wall", func(t *testing.T) {
		f := newClaudeClaimFake(t, heldWeek())
		d := f.daemon(t, "")
		d.pinSession("conversation", "held")
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		d.server.Lifecycle.Drain()
		answer := d.turn("conversation", opusModel)
		if claims, _ := f.counts(); claims != 0 || !strings.Contains(answer.body, "msg_spare") {
			t.Fatalf("%d claims and %+v, want no claim and today's move", claims, answer)
		}
	})
	t.Run("a draining worker's reading leaves nothing for the next", func(t *testing.T) {
		state := t.TempDir()
		f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 99.6, credits: heldCodexCredits("credit")}})
		f.server.AutoResetStateDir = state
		f.pinSession("warm", heldCodex)
		f.server.Lifecycle.Drain()
		f.server.autoResetReadings(context.Background())
		settle(t, f.server)
		entries, _ := os.ReadDir(filepath.Join(state, "auto-reset"))
		if consumes, _ := f.counts(); consumes != 0 || len(entries) != 0 || !strings.Contains(f.decision(heldCodex).Reason, "draining") {
			t.Fatalf("%d consumes, %d records, decision %+v; want no claim and no record", consumes, len(entries), f.decision(heldCodex))
		}
	})
	t.Run("draining while a turn waits", func(t *testing.T) {
		f := newClaudeClaimFake(t, heldWeek())
		f.hold = make(chan struct{})
		d := f.daemon(t, "")
		d.pinSession("conversation", "held")
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		answers := make(chan claudeAnswer, 1)
		go func() { answers <- d.ask("conversation", opusModel, nil) }()
		waitClaiming(t, f)
		d.server.Lifecycle.Drain()
		select {
		case answer := <-answers:
			if !strings.Contains(answer.body, "msg_spare") {
				t.Fatalf("the waiting turn got %+v, want today's move", answer)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the drain did not let the waiting turn go")
		}
		close(f.hold)
		settle(t, d.server)
		if claims, _ := f.counts(); claims != 1 {
			t.Fatalf("%d claims, want the one that was running", claims)
		}
	})
}

// 9, the worker swap. The new worker of a swap shares the old one's state
// directory. A wall on the new worker while the old one's claim runs makes no
// claim, nor one after it if that claim may have landed and no reading since
// shows the week back.
func TestANewWorkerDoesNotRepeatAClaimInFlightWithoutAReading(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	f.hold = make(chan struct{})
	f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
	state := t.TempDir()
	old, fresh, next := f.daemon(t, state), f.daemon(t, state), f.daemon(t, state)
	old.pinSession("conversation", "held")
	fresh.pinSession("other", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	answers := make(chan claudeAnswer, 1)
	go func() { answers <- old.ask("conversation", opusModel, nil) }()
	waitClaiming(t, f)
	if answer := fresh.turn("other", opusModel); !strings.Contains(answer.body, "msg_spare") {
		t.Fatalf("the new worker's turn got %+v, want today's move", answer)
	}
	if claims, _ := f.counts(); claims != 1 || !strings.Contains(fresh.decision("held").Reason, "never twice") {
		t.Fatalf("%d claims, the new worker decided %+v; want no second claim", claims, fresh.decision("held"))
	}
	close(f.hold)
	<-answers
	settle(t, old.server)
	setAutoResetClock(fresh.server, later(11*time.Minute))
	fresh.clearMarks("held")
	fresh.pinSession("third", "held")
	if answer := fresh.turn("third", opusModel); !strings.Contains(answer.body, "msg_spare") {
		t.Fatalf("the new worker's turn after the old claim got %+v, want today's move", answer)
	}
	if claims, _ := f.counts(); claims != 1 || !strings.Contains(fresh.decision("held").Reason, "only a reading") {
		t.Fatalf("%d claims, the new worker decided %+v; want none before a reading", claims, fresh.decision("held"))
	}

	// A worker that knows of the claim by nothing but a torn record.
	records, _ := filepath.Glob(filepath.Join(state, "auto-reset", "*.json"))
	if len(records) != 1 {
		t.Fatalf("records %v, want the one of the claim", records)
	}
	if err := os.Truncate(records[0], 20); err != nil {
		t.Fatal(err)
	}
	setAutoResetClock(next.server, later(11*time.Minute))
	next.pinSession("fourth", "held")
	if answer := next.turn("fourth", opusModel); !strings.Contains(answer.body, "msg_spare") {
		t.Fatalf("the turn beside a torn record got %+v, want today's move", answer)
	}
	if claims, _ := f.counts(); claims != 1 || !strings.Contains(next.decision("held").Reason, "only a reading") {
		t.Fatalf("%d claims beside a torn record, decided %+v; want none before a reading", claims, next.decision("held"))
	}
}

// 2, a turn already sent when the claim starts: it meets the wall during the
// claim and waits on the claim that runs, and both turns are served on the
// account after it.
func TestATurnInFlightWhenTheClaimStartsWaitsOnIt(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": {week: 95, grants: []bool{false}}})
	f.hold, f.gateFirst = make(chan struct{}), make(chan struct{})
	d := f.daemon(t, "")
	d.pinSession("one", "held")
	d.pinSession("two", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	answers := make(chan claudeAnswer, 2)
	go func() { answers <- d.ask("two", opusModel, nil) }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		gated := f.gated
		f.mu.Unlock()
		if gated || time.Now().After(deadline) {
			break
		}
	}
	go func() { answers <- d.ask("one", opusModel, nil) }()
	waitClaiming(t, f)
	close(f.gateFirst)
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, served := f.counts(); len(served) == 2 {
			break
		}
	}
	close(f.hold)
	for range 2 {
		if answer := <-answers; answer.status != http.StatusOK || !strings.Contains(answer.body, "msg_held") {
			t.Fatalf("a turn got %+v, want held's answer", answer)
		}
	}
	settle(t, d.server)
	if claims, served := f.counts(); claims != 1 || !reflect.DeepEqual(served, []string{"held 429", "held 429", "held 200", "held 200"}) {
		t.Fatalf("%d claims, served %v; want one claim and both turns served on held after their refusals", claims, served)
	}
}

// 1, sent again once: a turn sent again after the claim that meets the wall
// again gets today's answer (moved to spare), with no second claim.
func TestATurnSentAgainThatMeetsTheWallAgainGetsTodaysAnswer(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	d := f.daemon(t, "")
	d.pinSession("conversation", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week, p.stuck = 100, true })
	answer := d.turn("conversation", opusModel)
	claims, served := f.counts()
	if claims != 1 || !strings.Contains(answer.body, "msg_spare") || !reflect.DeepEqual(served, []string{"held 429", "held 429", "spare 200"}) {
		t.Fatalf("%d claims, served %v, answer %+v; want one claim, one resend, then today's move", claims, served, answer)
	}
}

// D, through the claim: the claim names the grant the decision judged, so
// when Anthropic offers another next (here a Fable reset) nothing is sent,
// and the turn gets today's answer.
func TestTheClaimSpendsOnlyTheResetTheDecisionJudged(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{
		"held":  {week: 95, fable: 20, grants: []bool{false, true}, reorderAtLimit: true},
		"spare": {week: 40, fable: 10},
	})
	d := f.daemon(t, "")
	d.pinSession("conversation", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	answer := d.turn("conversation", opusModel)
	if claims, _ := f.counts(); claims != 0 || !strings.Contains(answer.body, "msg_spare") {
		t.Fatalf("%d claims and %+v, want nothing sent and today's move", claims, answer)
	}
	if decision := d.decision("held"); decision.Verdict != AutoResetFailed || !strings.Contains(decision.Reason, "only the next grant can be claimed") {
		t.Fatalf("last decision %+v", decision)
	}
}

// B(2) in real mode, Codex: a reading at 99.6% used with a credit and a warm
// session claims, with the cooked rule lifted (the account is not at its
// limit); the live reading before the consume must still have under 1% left.
// With the owner's condition off the live week must still be the moment, at
// least 99.5% used: a week that rolled between the reading and the claim is
// not redeemed.
func TestRealClaimsOnACodexReadingAtTheLimit(t *testing.T) {
	for _, c := range []struct {
		name      string
		nearEmpty bool
		liveUsed  float64
		consumes  int
		verdict   AutoResetVerdict
	}{
		{"the live week has 0.4% left", true, 99.6, 1, AutoResetClaimed},
		{"the live week has 5% left", true, 95, 0, AutoResetFailed},
		{"the condition off, the live week has 0.4% left", false, 99.6, 1, AutoResetClaimed},
		{"the condition off, the live week rolled", false, 0, 0, AutoResetFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			setAutoResetForTest(t, AutoResetReal, c.nearEmpty)
			f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 99.6, credits: heldCodexCredits("credit")}})
			f.pinSession("warm", heldCodex)
			f.set(heldCodex, func(a *codexClaimAccount) { a.used = c.liveUsed })
			f.server.autoResetReadings(context.Background())
			settle(t, f.server)
			decision := f.decision(heldCodex)
			if consumes, _ := f.counts(); consumes != c.consumes || decision.Verdict != c.verdict || decision.Moment != "reading" {
				t.Fatalf("%d consumes, decision %+v; want %d and %s", consumes, decision, c.consumes, c.verdict)
			}
			if c.consumes == 0 && (!strings.Contains(decision.Reason, "nothing was sent") || !strings.Contains(decision.Reason, "live reading")) {
				t.Fatalf("decision %+v, want nothing sent and the live reading named", decision)
			}
		})
	}
}

// 3, the marks other turns left. While a turn waits on a redeem, a socket
// turn on the same account meets the wall and the relay marks the account;
// the redeem clears the mark, so the waiting turn is still served in place.
func TestARedeemClearsTheMarksAnotherTurnLeftWhileItRan(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{
		heldCodex:  {used: 90, credits: heldCodexCredits("credit")},
		spareCodex: {used: 30},
	})
	f.consumeHold = make(chan struct{})
	f.pinSession("conversation", heldCodex)
	f.pinSession("socket", heldCodex)
	f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
	type answer struct {
		status int
		body   string
	}
	answers := make(chan answer, 1)
	go func() {
		status, body := codexEgressPost(t, f.proxy.URL, "conversation")
		answers <- answer{status, body}
	}()
	select {
	case <-f.consuming:
	case <-time.After(20 * time.Second):
		t.Fatal("no consume reached the fake")
	}
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.proxy.URL, "http")+"/v1/responses",
		http.Header{"X-Subrouter-Session": []string{"socket"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	response.Body.Close()
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseTryAgainLater) {
		t.Fatalf("the socket got %v, want today's 1013", err)
	}
	close(f.consumeHold)
	got := <-answers
	settle(t, f.server)
	consumes, served := f.counts()
	if got.status != http.StatusOK || !strings.Contains(got.body, "served-from-"+heldCodex) || consumes != 1 ||
		!reflect.DeepEqual(served, []string{heldCodex + " 429", heldCodex + " 200"}) {
		t.Fatalf("the waiting turn got %d %.200q; %d consumes, served %v; want one redeem and the turn served on held", got.status, got.body, consumes, served)
	}
}

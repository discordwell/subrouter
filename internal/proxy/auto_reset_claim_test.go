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

// The daemon uses a saved reset for a chat that meets its limit, and never twice (PATCHES §93.2). The made-up providers here
// spend as the real ones do: a turn is refused while its limit is used up, and a claim gives that back.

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

func answersJSON(req *http.Request) func(status int, body string) (*http.Response, error) {
	return func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
}

// anthropic answers the daemon's own calls: usage reads, the profile, claims.
func (f *claudeClaimFake) anthropic(req *http.Request) (*http.Response, error) {
	respond := answersJSON(req)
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
			slices.Reverse(grants)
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
		week := time.Now().Add(cmp.Or(p.roll, 3*24*time.Hour)).UTC().Format(time.RFC3339)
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
		cleared := `["five_hour","seven_day","seven_day_overage_included"]` // the page may have no five hours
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
	rested(d.server, accounts.ProviderClaude, account)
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
	served   []string
	// requests are the turns that came, and answer, when set, answers them.
	requests []upstreamRequest
	answer   http.HandlerFunc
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

// upstreamRequest is a turn as the provider got it.
type upstreamRequest struct {
	account, path string
	header        http.Header
	body          []byte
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

func (f *codexClaimFake) clearMarks(account string) {
	f.server.SchedulerRef.ClearExhausted(accounts.ProviderCodex, account)
	rested(f.server, accounts.ProviderCodex, account)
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
	respond := answersJSON(req)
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
		return respond(http.StatusNotFound, "")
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
		return respond(http.StatusOK, string(body))
	case "/backend-api/wham/rate-limit-reset-credits":
		f.creditLists++
		credits := append([]accounts.RateLimitResetCredit(nil), account.credits...)
		if f.unknownAfterFirstList && f.creditLists > 1 {
			for i := range credits {
				credits[i].ResetType = "codex_something_else"
			}
		}
		body, _ := json.Marshal(map[string]any{"credits": credits})
		return respond(http.StatusOK, string(body))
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
			response, err := respond(http.StatusTooManyRequests, `{}`)
			response.Header.Set("Retry-After", f.retryAfter)
			return response, err
		}
		if f.consumeStatus != 0 {
			return respond(f.consumeStatus, cmp.Or(f.consumeBody, `{"error":"no"}`))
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
				return respond(http.StatusOK, string(body))
			}
		}
		return respond(http.StatusBadRequest, `{"error":"unknown credit"}`)
	}
	f.t.Errorf("the fake ChatGPT got %s %s", req.Method, req.URL.Path)
	return respond(http.StatusNotFound, "")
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
			if !spent() {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_`+id+`"}}`))
				continue
			}
			_ = conn.WriteMessage(websocket.TextMessage,
				[]byte(`{"type":"error","error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":518400}}`))
		}
	}
	body, _ := io.ReadAll(r.Body)
	status := "200"
	if spent() {
		status = "429"
	}
	f.mu.Lock()
	f.served = append(f.served, id+" "+status)
	f.requests = append(f.requests, upstreamRequest{id, r.URL.Path, r.Header.Clone(), body})
	answer := f.answer
	f.mu.Unlock()
	if answer != nil {
		answer(w, r)
		return
	}
	if status == "429" {
		codexWall(w, r)
		return
	}
	codexEgressWriteCompleted(w, id)
}

func heldCodexCredits(ids ...string) []accounts.RateLimitResetCredit {
	credits := make([]accounts.RateLimitResetCredit, 0, len(ids))
	for i, id := range ids {
		credits = append(credits, autoResetTestCredit(id, time.Duration(5+i)*24*time.Hour))
	}
	return credits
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

// atLimit is a daemon with an account that holds resets, and with a spare one.
type atLimit struct {
	meets func(chat string) (by string) // a chat of the account meets its limit, which nobody has read. by serves it
	asked func() int                    // how many claims came to the provider
	later func(time.Duration)           // sets the daemon's clock
	works func() (by string)            // the week is back, and by serves a chat of the account
	said  func() AutoResetDecision      // what the account's row says of it
}

// rested is the moment after which an account that refused a turn gets the next one.
func rested(server Server, provider accounts.Provider, id string) {
	server.admissionGate().clearAccount(schedulerAccountProvider(provider), id)
}

func claudeAtLimit(t *testing.T, change func(*claudeClaimFake)) atLimit {
	f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": {week: 95, fable: 20, grants: []bool{false, true}}, "spare": {week: 40, fable: 10}})
	change(f)
	d := f.daemon(t, "")
	read := func(week float64) { f.set("held", func(p *claudeClaimProfile) { p.week = week }); d.measure() }
	ask := func(chat string) string {
		d.pinSession(chat, "held")
		answer := d.ask(chat, opusModel, nil)
		if f.hold != nil {
			close(f.hold)
			f.hold = nil
		}
		settle(t, d.server)
		_, by, _ := strings.Cut(answer.body, "msg_")
		by, _, _ = strings.Cut(by, `"`)
		return by
	}
	return atLimit{
		asked: func() int { claims, _ := f.counts(); return claims },
		said:  func() AutoResetDecision { return d.decision("held") },
		later: func(in time.Duration) { setAutoResetClock(d.server, later(in)) },
		works: func() string {
			read(10)
			rested(d.server, accounts.ProviderClaude, "held")
			return ask("later")
		},
		meets: func(chat string) string {
			read(99)
			f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
			d.clearMarks("held")
			return ask(chat)
		}}
}

func codexAtLimit(t *testing.T, change func(*codexClaimFake)) atLimit {
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 90, credits: heldCodexCredits("credit-soon", "credit-late")}, spareCodex: {used: 30}})
	change(f)
	read := func(used float64) { f.set(heldCodex, func(a *codexClaimAccount) { a.used = used }); f.measure() }
	ask := func(chat string) string {
		f.pinSession(chat, heldCodex)
		_, body := f.post(chat)
		return map[bool]string{true: "held", false: "spare"}[strings.Contains(body, "served-from-"+heldCodex)]
	}
	return atLimit{
		asked: func() int { consumes, _ := f.counts(); return consumes },
		said:  func() AutoResetDecision { return f.decision(heldCodex) },
		later: func(in time.Duration) { setAutoResetClock(f.server, later(in)) },
		works: func() string {
			read(0)
			f.server.autoResetReadings(t.Context())
			rested(f.server, accounts.ProviderCodex, heldCodex)
			return ask("later")
		},
		meets: func(chat string) string {
			read(99)
			f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
			f.clearMarks(heldCodex)
			return ask(chat)
		}}
}

// Whatever becomes of a claim, the chat that met the limit goes on elsewhere, no other claim follows at the next limit, and the
// account serves again once its week is back. The story what-a-claim-is-answered plays more of them at night.
func TestAClaimThatFailsCostsNoTurnAndNoOtherReset(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	setAutoResetWaitForTest(t, 300*time.Millisecond, time.Minute)
	noResetWaits(t)
	says := func(status int, body string) func(*claudeClaimFake) {
		return func(f *claudeClaimFake) { f.answer = func() (int, string) { return status, body } }
	}
	for name, c := range map[string]struct {
		claude func(*claudeClaimFake)
		codex  func(*codexClaimFake)
		asked  int
	}{
		"Claude, no to the login":                  {claude: says(http.StatusForbidden, `{}`), asked: 1},
		"Claude, it fails":                         {claude: says(http.StatusInternalServerError, `{}`), asked: 1},
		"Claude, it sees no limit":                 {claude: says(http.StatusOK, `{"result":"not_limited"}`), asked: 1},
		"Claude, it thinks for longer than a turn": {claude: func(f *claudeClaimFake) { f.hold = make(chan struct{}) }, asked: 1},
		"Claude, it would use another one by now":  {claude: func(f *claudeClaimFake) { f.profiles["held"].reorderAtLimit = true }},
		"Codex, no":       {codex: func(f *codexClaimFake) { f.consumeStatus = http.StatusBadRequest }, asked: 1},
		"Codex, it fails": {codex: func(f *codexClaimFake) { f.consumeStatus = http.StatusBadGateway }, asked: 1},
		"Codex, nobody knows what the credit does": {codex: func(f *codexClaimFake) { f.unknownAfterFirstList = true }},
		"Codex, it is busy each time":              {codex: func(f *codexClaimFake) { f.rateLimited = 1000 }, asked: 3},
		"Codex, it is busy for five minutes":       {codex: func(f *codexClaimFake) { f.rateLimited, f.retryAfter = 1, "300" }, asked: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var d atLimit
			if c.claude != nil {
				d = claudeAtLimit(t, c.claude)
			} else {
				d = codexAtLimit(t, c.codex)
			}
			for _, chat := range []string{"first", "second"} {
				if by := d.meets(chat); by != "spare" || d.asked() != c.asked {
					t.Errorf("the %s chat goes to %s after %d claims, want the spare account and %d", chat, by, d.asked(), c.asked)
				}
				if said := d.said(); chat == "first" && said.Verdict == AutoResetNoClaim {
					t.Errorf("the row says %s, want what became of the claim", said.Reason)
				}
			}
			if by := d.works(); by != "held" {
				t.Errorf("when the week is back a chat of the account goes to %q", by)
			}
		})
	}
}

// OpenAI may be busy when a reset is asked for, and each such claim once failed (PATCHES §170.2). It goes out again after the
// time that OpenAI names, or a while, as the same request, and the turn stays. So does somebody's own. A sweep of all accounts
// goes on to the next one.
func TestAConsumeThatIsRateLimitedIsSentAgain(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	for after, times := range map[string]int{"20": 1, "": 2} {
		for _, who := range []string{"a turn", "somebody", "a sweep"} {
			waits := noResetWaits(t)
			f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 90, credits: heldCodexCredits("credit-soon", "credit-late")}, spareCodex: {used: 30}})
			f.rateLimited, f.retryAfter = times, after
			f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
			f.pinSession("chat", heldCodex)
			done, asked := false, times+1
			switch who {
			case "a turn":
				_, body := f.post("chat")
				done = strings.Contains(body, "served-from-"+heldCodex)
			case "somebody":
				done = f.byHand(nil).Reset
			case "a sweep":
				f.server.rateLimitResetAllAccounts(t.Context(), false, 0)
				done, asked = true, 1
			}
			f.wantConsumes(who, asked)
			if ids := slices.Compact(slices.Clone(f.redeemIDs)); !done || len(ids) != 1 || ids[0] == "" || len(*waits) != asked-1 || after != "" && asked > 1 && (*waits)[0] != 20*time.Second {
				t.Errorf("%s, and OpenAI is busy %d times: served %v after waits of %v under the names %v", who, times, done, *waits, f.redeemIDs)
			}
		}
	}
}

// last_claim_test.go leaves "never twice at a limit" to this test: the ten minutes, the claim of which
// nobody knows, and the reading that frees the next one. Others notice it only by the way.
func TestNoSecondClaimInsideTenMinutesOrBeforeAReadingShowsTheMeterBack(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	want := func(d atLimit, when string, in time.Duration, by string, asked int) {
		t.Helper()
		d.later(in)
		if got := d.meets(when); got != by || d.asked() != asked {
			t.Errorf("%s: a chat at the limit goes to %s, and %d claims went out, want %s and %d", when, got, d.asked(), by, asked)
		}
	}
	for _, d := range []atLimit{codexAtLimit(t, func(*codexClaimFake) {}), claudeAtLimit(t, func(f *claudeClaimFake) { f.profiles["held"].grants = []bool{false, false} })} {
		want(d, "at first", 0, "held", 1)
		want(d, "five minutes after a claim", 5*time.Minute, "spare", 1)
		want(d, "eleven minutes after it", 11*time.Minute, "held", 2)
	}

	var provider *codexClaimFake
	d := codexAtLimit(t, func(f *codexClaimFake) { provider, f.consumeStatus = f, http.StatusBadGateway })
	want(d, "at first, and nobody knows whether it is used", 0, "spare", 1)
	provider.consumeStatus = 0
	want(d, "eleven minutes after that", 11*time.Minute, "spare", 1)
	d.works()
	want(d, "after a reading that shows the week back", 11*time.Minute, "held", 2)
}

// inTime is an answer that came before a client, or a machine that waits for this one, gave up.
func inTime(t *testing.T, answers <-chan claudeAnswer) claudeAnswer {
	t.Helper()
	select {
	case answer := <-answers:
		return answer
	case <-time.After(5 * time.Second):
		t.Error("a turn still waits after five seconds")
		return <-answers
	}
}

// While a claim runs, the turns of its account wait, one that was refused beside the first and those that come later, and are
// served there. When the daemon leaves it lets them go, and it starts no claim any more.
func TestTurnsWaitForTheClaimOnTheirAccount(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	f.hold, f.gateFirst = make(chan struct{}), make(chan struct{})
	d := f.daemon(t, "")
	for _, chat := range []string{"first", "beside it", "later"} {
		d.pinSession(chat, "held")
	}
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	answers := make(chan claudeAnswer, 3)
	ask := func(chat string) { go func() { answers <- d.ask(chat, opusModel, nil) }() }
	served := func() int { _, served := f.counts(); return len(served) }
	ask("beside it") // on its way to Anthropic when the claim begins
	waitUntil(t, "it is sent", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.gated })
	ask("first")
	waitClaiming(t, f)
	close(f.gateFirst)
	waitUntil(t, "both are refused", func() bool { return served() == 2 })
	ask("later")
	waitUntil(t, "all have come", func() bool { return d.server.Lifecycle.ActiveProxyRequests() == 3 })
	time.Sleep(200 * time.Millisecond)
	if n := served(); n != 2 {
		t.Errorf("%d turns were sent while the claim ran, want the two from before it", n)
	}
	close(f.hold)
	for range 3 {
		if answer := <-answers; !strings.Contains(answer.body, "msg_held") {
			t.Errorf("a turn got %+v, want the account's answer", answer)
		}
	}
	settle(t, d.server)
	if claims, _ := f.counts(); claims != 1 || served() != 5 {
		t.Errorf("%d claims and %d turns at Anthropic, want one and five", claims, served())
	}

	for _, waits := range []bool{false, true} {
		f := newClaudeClaimFake(t, heldWeek())
		f.hold = make(chan struct{})
		d := f.daemon(t, "")
		d.pinSession("chat", "held")
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		if !waits {
			d.server.Lifecycle.Drain()
		}
		go func() { answers <- d.ask("chat", opusModel, nil) }()
		if waits {
			waitClaiming(t, f)
			d.server.Lifecycle.Drain()
		}
		if answer := inTime(t, answers); !strings.Contains(answer.body, "msg_spare") {
			t.Errorf("the daemon leaves, and the turn waited already: %v. It got %+v, want the spare account's answer", waits, answer)
		}
		close(f.hold)
		settle(t, d.server)
		if claims, _ := f.counts(); (claims == 1) != waits {
			t.Errorf("the daemon leaves, and a claim ran already: %v. %d claims", waits, claims)
		}
	}
}

// The next worker takes no part of what the last one did for new. A claim that is on its way, or of which nobody heard, or whose
// record is torn, is not made again, and a worker that leaves writes down none that it does not make.
func TestANewWorkerDoesNotRepeatAClaim(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newClaudeClaimFake(t, heldWeek())
	f.hold = make(chan struct{})
	f.answer = func() (int, string) { return http.StatusBadGateway, `{}` }
	state := t.TempDir()
	old, fresh, next := f.daemon(t, state), f.daemon(t, state), f.daemon(t, state)
	old.pinSession("chat", "held")
	f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
	answered := make(chan claudeAnswer, 1)
	go func() { answered <- old.ask("chat", opusModel, nil) }()
	waitClaiming(t, f)
	meets := func(d *claudeClaimDaemon, when string) {
		t.Helper()
		d.clearMarks("held")
		d.pinSession(when, "held")
		if answer := d.turn(when, opusModel); !strings.Contains(answer.body, "msg_spare") {
			t.Errorf("%s: the turn got %+v, want the spare account's answer", when, answer)
		}
		if claims, _ := f.counts(); claims != 1 {
			t.Errorf("%s: %d claims, want the first alone: %+v", when, claims, d.decision("held"))
		}
	}
	meets(fresh, "while the claim is on its way")
	close(f.hold)
	<-answered
	settle(t, old.server)
	setAutoResetClock(fresh.server, later(11*time.Minute))
	meets(fresh, "eleven minutes later, and nobody heard of it")
	records, _ := filepath.Glob(filepath.Join(state, "auto-reset", "*.json"))
	if len(records) != 1 || os.Truncate(records[0], 20) != nil {
		t.Fatalf("the records are %v", records)
	}
	setAutoResetClock(next.server, later(11*time.Minute))
	meets(next, "and its record is torn")

	c := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 99.6, credits: heldCodexCredits("credit")}})
	c.server.AutoResetStateDir = t.TempDir()
	c.pinSession("chat", heldCodex)
	c.server.Lifecycle.Drain()
	c.server.autoResetReadings(t.Context())
	settle(t, c.server)
	if left, _ := os.ReadDir(filepath.Join(c.server.AutoResetStateDir, "auto-reset")); len(left) != 0 {
		t.Errorf("a worker that leaves wrote down %v", left)
	}
	c.wantConsumes("by a worker that leaves", 0)
}

// Codex closes its socket when it waits for long, so a turn there goes on elsewhere at once, and the reset is used all the same.
// The daemon that forwarded a turn soon takes a silent box for a dead one (PATCHES §171.5), so that one waits only for a quick claim.
func TestTurnsThatCannotWaitLong(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 90, credits: heldCodexCredits("credit")}, spareCodex: {used: 30}})
	f.pinSession("socket", heldCodex)
	f.set(heldCodex, func(a *codexClaimAccount) { a.used = 100 })
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.proxy.URL, "http")+"/v1/responses", http.Header{"X-Subrouter-Session": {"socket"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`))
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, body, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseTryAgainLater) {
		t.Errorf("the socket got %q, %v, want to come again", body, err)
	}
	settle(t, f.server)
	f.pinSession("after", heldCodex)
	if _, body := f.post("after"); !strings.Contains(body, "served-from-"+heldCodex) {
		t.Errorf("a turn after the claim got %.200q, want the account's answer", body)
	}
	f.wantConsumes("for a turn on a socket", 1)

	was := forwardedClaimWait
	t.Cleanup(func() { forwardedClaimWait = was })
	for _, c := range []struct {
		forwarded, slow bool
		by              string
	}{{true, false, "held"}, {true, true, "spare"}, {false, true, "held"}} {
		f := newClaudeClaimFake(t, heldWeek())
		header, ends := http.Header{}, func() {}
		if c.forwarded {
			header[remotePoolHopHeader] = []string{"1"}
		}
		if c.slow {
			forwardedClaimWait, f.hold = 200*time.Millisecond, make(chan struct{})
			ends = sync.OnceFunc(func() { close(f.hold) })
		}
		d := f.daemon(t, "")
		d.pinSession("chat", "held")
		f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
		answers := make(chan claudeAnswer, 1)
		go func() { answers <- d.ask("chat", opusModel, header) }()
		if !c.forwarded {
			time.AfterFunc(500*time.Millisecond, ends)
		}
		if answer := inTime(t, answers); !strings.Contains(answer.body, "msg_"+c.by) {
			t.Errorf("forwarded: %v, and a slow claim: %v. The turn got %+v, want the answer of %s", c.forwarded, c.slow, answer, c.by)
		}
		ends()
		settle(t, d.server)
		if claims, served := f.counts(); claims != 1 || len(served) != 2 {
			t.Errorf("forwarded: %v, and a slow claim: %v. %d claims, and Anthropic got the turn %d times, want one and two", c.forwarded, c.slow, claims, len(served))
		}
		forwardedClaimWait = was
	}
}

// A reading says that the week is as good as spent, and somebody works there. OpenAI is asked once more before the claim, and by
// then a part of the week may be back.
func TestAClaimOnAReadingGoesByTheNextOne(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	for used, want := range map[float64]int{99.6: 1, 95: 0} {
		f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 99.6, credits: heldCodexCredits("credit")}})
		f.pinSession("warm", heldCodex)
		f.set(heldCodex, func(a *codexClaimAccount) { a.used = used })
		f.server.autoResetReadings(t.Context())
		settle(t, f.server)
		f.wantConsumes(fmt.Sprintf("%v%% is used by now", used), want)
	}
}

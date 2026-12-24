package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §46: a Claude account's saved usage-limit reset (cedar_ember).

const testResetOrg = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"

// resetBlock is a cedar_ember block with one grant.
func resetBlock(eligible, usableNow, atLimit, paused bool, left int, ends time.Time) string {
	block := map[string]any{
		"eligible":          eligible,
		"ineligible_reason": nil,
		"at_limit":          atLimit,
		"grants": []any{map[string]any{
			"id": "opus_5_5_launch", "label": "Claude Opus 5.5 launch: one usage-limit reset for Pro and Max",
			"resets_total": 1, "resets_left": left,
			"ends_at":            ends.UTC().Format(time.RFC3339),
			"clears":             []string{"five_hour", "seven_day", "seven_day_overage_included"},
			"paused":             paused,
			"usable_now":         usableNow,
			"use_requires_limit": true,
		}},
		"next_grant_id": "opus_5_5_launch",
	}
	if atLimit {
		// At the weekly limit, which the grant clears.
		block["exhausted"] = []string{"seven_day"}
	}
	if !eligible {
		block["ineligible_reason"] = "no_grant"
		block["grants"] = []any{}
	}
	raw, _ := json.Marshal(block)
	return string(raw)
}

// anthropicFake is Anthropic as the reset path sees it. It counts every
// request by kind so a test can prove what was, and was not, sent.
type anthropicFake struct {
	t  *testing.T
	mu sync.Mutex
	// block answers every usage read's cedar_ember (sweep and claim path).
	block string
	// statusCode, when set, answers the claim path's status read.
	statusCode int
	// claimStatus/claimBody answer the claim POST.
	claimStatus int
	claimBody   string
	// afterClaim, when set, becomes the block once a claim answered reset.
	afterClaim string
	// blockOnlyWithSkipSpend answers the block only to Claude Code's own
	// read (?cedar_ember=1&skip_spend=1), as Anthropic might.
	blockOnlyWithSkipSpend bool
	// sweepStatus, when set, answers the sweep's usage read (no skip_spend).
	sweepStatus int
	// profileOrg, when set, is the organization the profile read names.
	profileOrg string
	// statusSeq, claimSeq and profileSeq answer the next claim-path status
	// reads, claim POSTs and profile reads with these codes first (a 429
	// carries rateLimitRetryAfter as Retry-After when set); then the fields
	// above answer.
	statusSeq           []int
	claimSeq            []int
	profileSeq          []int
	rateLimitRetryAfter string
	// profileDelay holds each profile read that long; profileAnsweredAt is
	// when the last one was answered.
	profileDelay      time.Duration
	profileAnsweredAt time.Time

	usageReads     []string
	claims         []map[string]any
	claimHeaders   []http.Header
	profileReads   int
	tokenExchanges int
}

func (f *anthropicFake) client() *http.Client {
	return &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		respond := func(status int, body string) (*http.Response, error) {
			header := http.Header{"Content-Type": {"application/json"}}
			if status == http.StatusTooManyRequests && f.rateLimitRetryAfter != "" {
				header.Set("Retry-After", f.rateLimitRetryAfter)
			}
			return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: header,
				Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		}
		next := func(seq *[]int) int {
			if len(*seq) == 0 {
				return 0
			}
			code := (*seq)[0]
			*seq = (*seq)[1:]
			return code
		}
		const rateLimited = `{"type":"error","error":{"type":"rate_limit_error","message":"Rate limited. Please try again later"}}`
		switch {
		case req.URL.Path == "/api/oauth/usage":
			f.usageReads = append(f.usageReads, req.URL.RawQuery)
			skipSpend := req.URL.Query().Get("skip_spend") == "1"
			if skipSpend {
				if code := next(&f.statusSeq); code != 0 && code != http.StatusOK {
					return respond(code, rateLimited)
				}
			}
			if skipSpend && f.statusCode != 0 {
				return respond(f.statusCode, `{"error":"x"}`)
			}
			if !skipSpend && f.sweepStatus != 0 {
				return respond(f.sweepStatus, `{"error":"x"}`)
			}
			if strings.Contains(req.Header.Get("Authorization"), "sk-ant-oat01") {
				return respond(http.StatusForbidden, `{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile"}}`)
			}
			week := time.Now().Add(3 * 24 * time.Hour).UTC().Format(time.RFC3339)
			body := `{"five_hour":{"utilization":34,"resets_at":"` + time.Now().Add(2*time.Hour).UTC().Format(time.RFC3339) +
				`"},"seven_day":{"utilization":78,"resets_at":"` + week + `"},"seven_day_oauth_apps":{"utilization":10,"resets_at":"` + week + `"}`
			if f.block != "" && (skipSpend || !f.blockOnlyWithSkipSpend) {
				body += `,"cedar_ember":` + f.block
			}
			return respond(http.StatusOK, body+`}`)
		case req.URL.Path == "/v1/messages":
			return respond(http.StatusOK, `{"type":"message"}`)
		case req.URL.Path == "/api/oauth/profile":
			f.profileReads++
			if f.profileDelay > 0 {
				time.Sleep(f.profileDelay)
			}
			f.profileAnsweredAt = time.Now()
			if code := next(&f.profileSeq); code != 0 && code != http.StatusOK {
				return respond(code, rateLimited)
			}
			org := f.profileOrg
			if org == "" {
				org = testResetOrg
			}
			return respond(http.StatusOK, `{"account":{"uuid":"acct","email_address":"held@example.com"},"organization":{"uuid":"`+org+`"}}`)
		case strings.HasPrefix(req.URL.Path, "/api/organizations/") && strings.HasSuffix(req.URL.Path, "/reset_rate_limits"):
			if req.URL.Path != "/api/organizations/"+testResetOrg+"/reset_rate_limits" {
				f.t.Errorf("claim sent to %s, not the previewed organization", req.URL.Path)
			}
			if req.Method != http.MethodPost {
				f.t.Errorf("claim path read with %s", req.Method)
			}
			var body map[string]any
			raw, _ := io.ReadAll(req.Body)
			_ = json.Unmarshal(raw, &body)
			f.claims = append(f.claims, body)
			f.claimHeaders = append(f.claimHeaders, req.Header.Clone())
			if code := next(&f.claimSeq); code != 0 && code != http.StatusOK {
				return respond(code, rateLimited)
			}
			status := f.claimStatus
			if status == 0 {
				status = http.StatusOK
			}
			if status == http.StatusOK && strings.Contains(f.claimBody, `"reset"`) && f.afterClaim != "" {
				f.block = f.afterClaim
			}
			return respond(status, f.claimBody)
		case strings.HasSuffix(req.URL.Path, "/oauth/token"):
			f.tokenExchanges++
			return respond(http.StatusBadRequest, `{"error":"invalid_grant"}`)
		case req.URL.Path == "/backend-api/wham/usage":
			return respond(http.StatusOK, `{"plan_type":"pro","rate_limit":{"secondary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_after_seconds":3600}},"rate_limit_reset_credits":{"available_count":2}}`)
		}
		f.t.Errorf("unexpected request %s %s", req.Method, req.URL)
		return respond(http.StatusNotFound, "")
	})}
}

func (f *anthropicFake) claimCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.claims)
}

// logRecords captures the daemon's log lines in order.
type logRecords struct {
	mu      sync.Mutex
	records []slog.Record
}

func (l *logRecords) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRecords) Handle(_ context.Context, record slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, record.Clone())
	return nil
}
func (l *logRecords) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logRecords) WithGroup(string) slog.Handler      { return l }

func (l *logRecords) messages() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.records))
	for _, record := range l.records {
		out = append(out, record.Message)
	}
	return out
}

// resetSleeps records the claim path's waits instead of sleeping them.
type resetSleeps struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (r *resetSleeps) all() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.waits...)
}

// recordResetSleeps swaps the claim path's sleep for a recorder for the rest
// of the test: no test sits through a real 30 s backoff.
func recordResetSleeps(t *testing.T) *resetSleeps {
	t.Helper()
	sleeps := &resetSleeps{}
	previous := claudeResetSleep
	claudeResetSleep = func(ctx context.Context, d time.Duration) error {
		sleeps.mu.Lock()
		sleeps.waits = append(sleeps.waits, d)
		sleeps.mu.Unlock()
		return ctx.Err()
	}
	t.Cleanup(func() { claudeResetSleep = previous })
	return sleeps
}

// resetDaemon is a daemon holding one Claude OAuth profile ("held"). Its
// claim path's waits are recorded, never slept (resetDaemonSleeps).
func resetDaemon(t *testing.T, fake *anthropicFake) (Server, *logRecords) {
	t.Helper()
	server, logs, _ := resetDaemonSleeps(t, fake)
	return server, logs
}

// resetDaemonSleeps is resetDaemon with its sleep recorder.
func resetDaemonSleeps(t *testing.T, fake *anthropicFake) (Server, *logRecords, *resetSleeps) {
	t.Helper()
	sleeps := recordResetSleeps(t)
	store := agentclaude.Store{Dir: t.TempDir()}
	if err := store.ImportProfileCredential("held", agentclaude.CredentialInfo{
		AccessToken: "held-access", RefreshToken: "held-refresh", SubscriptionType: "max",
		ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	logs := &logRecords{}
	server := Server{
		AccountRef: &AccountRef{
			store:       accounts.CodexStore{Dir: t.TempDir()},
			claudeStore: store,
			client:      fake.client(),
		},
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		Logger:       slog.New(logs),
	}
	return server, logs, sleeps
}

func postClaudeReset(t *testing.T, handler http.Handler, body string) (int, ClaudeResetResponse) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, loopbackAdminRequest(http.MethodPost, ClaudeResetPath, strings.NewReader(body)))
	var response ClaudeResetResponse
	if recorder.Code == http.StatusOK || strings.HasPrefix(recorder.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("response did not decode (%d): %s", recorder.Code, recorder.Body.String())
		}
	}
	return recorder.Code, response
}

// A setup token may not read the saved resets. usage-status calls them
// unreadable then, and not none.
func TestUsageStatusCallsTheResetOfASetupTokenUnreadable(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, false, false, false, 1, time.Now().Add(23*24*time.Hour))}
	claudeStore := agentclaude.Store{Dir: t.TempDir()}
	if err := claudeStore.ImportProfileCredential("held", agentclaude.CredentialInfo{AccessToken: "sk-ant-oat01-" + strings.Repeat("a", 40),
		ExpiresAt: time.Now().Add(300 * 24 * time.Hour).UnixMilli(), Scopes: []string{agentclaude.SetupTokenScope}}); err != nil {
		t.Fatal(err)
	}
	info := usageStatusReset(t, &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: claudeStore, client: fake.client()})
	if info == nil || info.Known || info.Status != "unreadable" || info.IneligibleReason != "no_profile_scope" {
		t.Fatalf("the reset of a setup token = %+v, want unreadable for want of the scope", info)
	}
}

// A dry run -- asked for, or implied by a body that never says dry_run:false
// -- reads the live state and names the grant, and never sends a claim.
func TestClaudeResetDryRunNeverPosts(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)), claimBody: `{"result":"reset"}`}
	server, _ := resetDaemon(t, fake)
	handler := server.Handler()
	for _, body := range []string{`{"account":"held","dry_run":true}`, `{"account":"held"}`} {
		code, response := postClaudeReset(t, handler, body)
		if code != http.StatusOK || !response.DryRun || !response.Claimable || response.Grant == nil || response.Grant.ID != "opus_5_5_launch" {
			t.Fatalf("%s: %d %+v", body, code, response)
		}
		if response.Claimed || response.Result != "" || response.RequestID != "" {
			t.Fatalf("%s: a dry run reported a claim: %+v", body, response)
		}
		if len(response.Windows) == 0 || response.Status == nil {
			t.Fatalf("%s: the dry run carried no live state: %+v", body, response)
		}
	}
	if n := fake.claimCount(); n != 0 {
		t.Fatalf("dry runs sent %d claims", n)
	}
	for _, query := range fake.usageReads {
		if query != "cedar_ember=1&skip_spend=1" {
			t.Fatalf("claim-path status read query = %q", query)
		}
	}
}

// A claim goes out as Claude Code sends it, under its name: one POST with the
// program, the grant and a request id, which the answer repeats.
func TestClaudeResetClaimIsSentAsClaudeCodeSendsIt(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)),
		claimBody: `{"result":"reset","resets_left":0,"cleared":["five_hour","seven_day"]}`}
	server, _ := resetDaemon(t, fake)
	code, response := postClaudeReset(t, server.Handler(), oneCallClaim)
	if code != http.StatusOK || response.Result != "reset" || !response.Claimed || fake.claimCount() != 1 {
		t.Fatalf("claim: %d %+v, %d sent", code, response, fake.claimCount())
	}
	want := map[string]any{"program": "cedar_ember", "grant_id": "opus_5_5_launch", "request_id": response.RequestID}
	if !maps.Equal(fake.claims[0], want) || !agentclaude.ResetRequestIDPattern.MatchString(response.RequestID) {
		t.Fatalf("claim body = %v, want %v", fake.claims[0], want)
	}
	if got := fake.claimHeaders[0].Get("User-Agent"); got != agentclaude.ResetClientUserAgent {
		t.Fatalf("claim User-Agent = %q", got)
	}
}

// claimJSON is a claim body for held that passes the route's own checks.
func claimJSON(extra string) string {
	return `{"account":"held","dry_run":false,"confirm_account":"held","expected_organization":"` + testResetOrg + `"` + extra + `}`
}

// The daemon claims only what Claude Code would: Anthropic's next_grant_id,
// usable now, not paused, not expired. Every refusal sends nothing. Early use
// (no limit the grant clears is exhausted) is the owner's call since §46.7:
// claimed, and said so after the fact.
func TestClaudeResetClaimsOnlyTheNextGrantAndNeverGuesses(t *testing.T) {
	future := time.Now().Add(20 * 24 * time.Hour)
	ends := future.UTC().Format(time.RFC3339)
	twoGrants := func(next string) string {
		nextJSON := "null"
		if next != "" {
			nextJSON = `"` + next + `"`
		}
		return `{"eligible":true,"at_limit":true,"exhausted":["five_hour"],"next_grant_id":` + nextJSON + `,"grants":[
		{"id":"grant_a","resets_total":1,"resets_left":1,"usable_now":true,"clears":["five_hour"],"ends_at":"` + ends + `"},
		{"id":"grant_b","resets_total":1,"resets_left":1,"usable_now":true,"clears":["five_hour"],"ends_at":"` + ends + `"}]}`
	}
	early := `{"eligible":true,"at_limit":false,"exhausted":[],"next_grant_id":"anytime","grants":[
		{"id":"anytime","resets_total":1,"resets_left":1,"usable_now":true,"use_requires_limit":false,
		 "clears":["five_hour","seven_day"],"percent_used":{"seven_day":60,"five_hour":20},"ends_at":"` + ends + `"}]}`
	opusWall := `{"eligible":true,"at_limit":true,"exhausted":["seven_day_opus"],"next_grant_id":"opus_5_5_launch","grants":[
		{"id":"opus_5_5_launch","resets_total":1,"resets_left":1,"usable_now":true,
		 "clears":["five_hour","seven_day","seven_day_overage_included"],"ends_at":"` + ends + `"}]}`
	unavailable := `{"eligible":false,"ineligible_reason":"unavailable","at_limit":true,"exhausted":["seven_day"],"next_grant_id":"opus_5_5_launch","grants":[
		{"id":"opus_5_5_launch","resets_total":1,"resets_left":1,"usable_now":true,"clears":["seven_day"],"ends_at":"` + ends + `"}]}`
	for _, tc := range []struct {
		name, block, body, want string
	}{
		{"not at a limit", resetBlock(true, false, false, false, 1, future), claimJSON(""), "not usable now"},
		{"already used", resetBlock(true, false, true, false, 0, future), claimJSON(""), "already used"},
		{"paused", resetBlock(true, true, true, true, 1, future), claimJSON(""), "paused"},
		{"expired", resetBlock(true, true, true, false, 1, time.Now().Add(-time.Hour)), claimJSON(""), "expired"},
		{"ineligible", resetBlock(false, false, false, false, 0, future), claimJSON(""), "ineligible_reason: no_grant"},
		{"no next grant", twoGrants(""), claimJSON(""), "next_grant_id is null"},
		{"named grant is not next", twoGrants("grant_a"), claimJSON(`,"grant_id":"grant_b"`), `offers grant "grant_a" next, not "grant_b"`},
		{"unknown grant", resetBlock(true, true, true, false, 1, future), claimJSON(`,"grant_id":"nope"`), `no grant "nope"`},
		{"unavailable is not ineligible", unavailable, claimJSON(""), "could not read this account's saved reset right now"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &anthropicFake{t: t, block: tc.block, claimBody: `{"result":"reset"}`}
			server, _ := resetDaemon(t, fake)
			code, response := postClaudeReset(t, server.Handler(), tc.body)
			if code != http.StatusOK || response.Claimable || !strings.Contains(response.Refusal, tc.want) {
				t.Fatalf("%d %+v; want a refusal containing %q", code, response, tc.want)
			}
			if fake.claimCount() != 0 || response.Claimed {
				t.Fatalf("a refused claim was sent (%d)", fake.claimCount())
			}
		})
	}
	// Two usable grants: the one Anthropic names next is claimed, unnamed
	// or named, exactly as Claude Code would.
	for _, body := range []string{claimJSON(""), claimJSON(`,"grant_id":"grant_b"`)} {
		fake := &anthropicFake{t: t, block: twoGrants("grant_b"), claimBody: `{"result":"reset","resets_left":0}`}
		server, _ := resetDaemon(t, fake)
		if code, response := postClaudeReset(t, server.Handler(), body); code != http.StatusOK || response.Result != "reset" ||
			fake.claimCount() != 1 || fake.claims[0]["grant_id"] != "grant_b" {
			t.Fatalf("%s: %d %+v %v", body, code, response, fake.claims)
		}
	}
	// Early use -- no limit the grant clears exhausted, including a wall on a
	// limit it does not clear -- is claimed without being asked for, and the
	// answer says so (§46.7).
	for name, block := range map[string]string{"early use": early, "binding limit not cleared": opusWall} {
		fake := &anthropicFake{t: t, block: block, claimBody: `{"result":"reset","resets_left":0}`}
		server, _ := resetDaemon(t, fake)
		if _, preview := postClaudeReset(t, server.Handler(), `{"account":"held"}`); !preview.Claimable || !preview.EarlyUse || preview.Refusal != "" {
			t.Fatalf("%s preview: %+v", name, preview)
		}
		code, response := postClaudeReset(t, server.Handler(), `{"account":"held","dry_run":false,"confirm_account":"held"}`)
		if code != http.StatusOK || response.Result != "reset" || !response.EarlyUse || fake.claimCount() != 1 {
			t.Fatalf("%s claim: %d %+v, %d claims", name, code, response, fake.claimCount())
		}
	}
}

// A claim that does not repeat the account, or names another, is not sent.
func TestClaudeResetClaimIsBoundToTheConfirmedAccount(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)), claimBody: `{"result":"reset","resets_left":0}`}
	server, _ := resetDaemon(t, fake)
	for _, body := range []string{`{"account":"held","dry_run":false}`, `{"account":"held","dry_run":false,"confirm_account":"other"}`} {
		if code, _ := postClaudeReset(t, server.Handler(), body); code != http.StatusBadRequest || fake.claimCount() != 0 {
			t.Errorf("%s: answered %d with %d claims sent, want 400 and none", body, code, fake.claimCount())
		}
	}
}

// A 401 anywhere on the claim path is reported, never refreshed and retried.
func TestClaudeReset401NeverRefreshesOrRetries(t *testing.T) {
	block := resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour))
	statusFake := &anthropicFake{t: t, block: block, statusCode: http.StatusUnauthorized, claimBody: `{"result":"reset"}`}
	server, _ := resetDaemon(t, statusFake)
	_, response := postClaudeReset(t, server.Handler(), `{"account":"held","dry_run":false,"confirm_account":"held","expected_organization":"0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}`)
	if response.Result != "auth_error" || response.HTTPStatus != http.StatusUnauthorized || statusFake.claimCount() != 0 {
		t.Fatalf("401 status read: %+v claims=%d", response, statusFake.claimCount())
	}
	if statusFake.tokenExchanges != 0 || len(statusFake.usageReads) != 1 {
		t.Fatalf("401 status read: %d token exchanges, %d reads; want 0 and 1", statusFake.tokenExchanges, len(statusFake.usageReads))
	}

	claimFake := &anthropicFake{t: t, block: block, claimStatus: http.StatusUnauthorized, claimBody: `{"error":"unauthorized"}`}
	server, _ = resetDaemon(t, claimFake)
	_, response = postClaudeReset(t, server.Handler(), `{"account":"held","dry_run":false,"confirm_account":"held","expected_organization":"0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}`)
	if response.Result != "auth_error" || claimFake.claimCount() != 1 || claimFake.tokenExchanges != 0 {
		t.Fatalf("401 claim: %+v claims=%d exchanges=%d; want auth_error, one claim, no exchange", response, claimFake.claimCount(), claimFake.tokenExchanges)
	}
}

// unavailable -- including a result outside the enum -- is Claude Code's
// "couldn't confirm the reset went through": the request_id is kept, what it
// says it cleared is applied, and an auth_error, 429 or cooldown after it
// keeps that id rather than forgetting it. A 429 on a fresh claim records
// nothing.
func TestClaudeResetUnconfirmedAnswersKeepTheRequestID(t *testing.T) {
	for _, body := range []string{
		`{"result":"unavailable","reason":"reset_unconfirmed","cleared":["five_hour","seven_day"]}`,
		`{"result":"ok","cleared":["seven_day"]}`,
	} {
		t.Run(body, func(t *testing.T) {
			fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)), claimBody: body}
			server, _ := resetDaemon(t, fake)
			server.SchedulerRef.MarkExhausted(accounts.ProviderClaude, "held", "")
			handler := server.Handler()
			_, first := postClaudeReset(t, handler, claimJSON(""))
			if first.Result != "unavailable" || !first.Unconfirmed || first.RequestID == "" {
				t.Fatalf("unconfirmed answer: %+v", first)
			}
			if _, marked := server.SchedulerRef.ExhaustedUntilFor(accounts.ProviderClaude, "held", ""); marked || len(first.WindowsAfter) == 0 {
				t.Fatalf("what the answer cleared was not applied (marked %v, re-read %d windows)", marked, len(first.WindowsAfter))
			}
			for _, then := range []struct {
				status int
				body   string
				result string
			}{
				{http.StatusUnauthorized, `{"error":"x"}`, "auth_error"},
				{http.StatusTooManyRequests, ``, "rate_limited"},
				{http.StatusOK, `{"result":"cooldown","cooldown_until":"2026-10-01T00:00:00Z"}`, "cooldown"},
			} {
				fake.mu.Lock()
				fake.claimStatus, fake.claimBody = then.status, then.body
				fake.mu.Unlock()
				_, response := postClaudeReset(t, handler, claimJSON(""))
				if response.Result != then.result || response.RequestID != first.RequestID || !response.Unconfirmed {
					t.Fatalf("%s after an unconfirmed claim: %+v; want request id %q kept", then.result, response, first.RequestID)
				}
			}
		})
	}
	// With nothing unconfirmed before it, a 429 records no id: the next
	// claim mints a new one, and the answer does not say it may have landed.
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)), claimStatus: http.StatusTooManyRequests}
	server, _ := resetDaemon(t, fake)
	_, limited := postClaudeReset(t, server.Handler(), claimJSON(""))
	_, again := postClaudeReset(t, server.Handler(), claimJSON(""))
	if limited.Result != "rate_limited" || limited.Unconfirmed || again.RequestID == limited.RequestID {
		t.Fatalf("429 on a fresh claim: %+v then %q", limited, again.RequestID)
	}
}

func TestClaudeResetRefusesASetupTokenAndAnUnknownAccount(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour))}
	server, _ := resetDaemon(t, fake)
	if err := server.AccountRef.claudeStore.ImportProfileCredential("setup", agentclaude.CredentialInfo{
		AccessToken: "sk-ant-oat01-" + strings.Repeat("b", 40), ExpiresAt: time.Now().Add(300 * 24 * time.Hour).UnixMilli(),
		Scopes: []string{agentclaude.SetupTokenScope},
	}); err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	if _, response := postClaudeReset(t, handler, `{"account":"setup","dry_run":false,"confirm_account":"setup","expected_organization":"0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}`); !strings.Contains(response.Refusal, "setup token") || response.Claimable {
		t.Fatalf("setup token: %+v", response)
	}
	if code, response := postClaudeReset(t, handler, `{"account":"nobody"}`); code != http.StatusNotFound || !strings.Contains(response.Error, "no Claude account") {
		t.Fatalf("unknown account: %d %+v", code, response)
	}
	if fake.claimCount() != 0 || len(fake.usageReads) != 0 {
		t.Fatalf("refusals reached Anthropic: %d claims, %d reads", fake.claimCount(), len(fake.usageReads))
	}
}

// usageStatusReset is held's published complimentary_reset from a fresh
// status read.
func usageStatusReset(t *testing.T, ref *AccountRef) *accounts.ComplimentaryResetInfo {
	t.Helper()
	ref.InvalidateUsageStatusCache()
	for _, status := range ref.UsageStatuses(context.Background()) {
		if status.ID == "held" {
			return status.ComplimentaryReset
		}
	}
	t.Fatal("no held row")
	return nil
}

func (f *anthropicFake) readsWithSkipSpend() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, query := range f.usageReads {
		if strings.Contains(query, "skip_spend=1") {
			n++
		}
	}
	return n
}

// If Anthropic answers the sweep's ?cedar_ember=1 (without skip_spend, which
// Claude Code never sends) with no block, the daemon reads the block with
// Claude Code's own query -- in the background, at most once per interval
// per account -- and publishes it. While the sweep's read carries the block,
// or when the fallback is off, nothing extra is sent.
func TestUsageStatusFallsBackToClaudeCodesOwnReadWhenTheSweepHasNoBlock(t *testing.T) {
	block := resetBlock(true, false, false, false, 1, time.Now().Add(20*24*time.Hour))
	fake := &anthropicFake{t: t, block: block, blockOnlyWithSkipSpend: true}
	server, _ := resetDaemon(t, fake)
	ref := server.AccountRef

	// Off (every test's default, and a daemon that never enabled it): no read
	// is started at all, not merely not finished yet.
	if info := usageStatusReset(t, ref); info != nil || fake.readsWithSkipSpend() != 0 {
		t.Fatalf("fallback off: published %+v after %d extra reads", info, fake.readsWithSkipSpend())
	}
	ref.claudeResetMu.Lock()
	started := len(ref.claudeResetStatuses)
	ref.claudeResetMu.Unlock()
	if started != 0 {
		t.Fatalf("fallback off: %d fallback reads were started", started)
	}

	ref.EnableClaudeResetFallback(time.Hour)
	ref.forgetUsageWindows(accounts.Account{ID: "held", Provider: accounts.ProviderClaude})
	_ = usageStatusReset(t, ref) // starts the background read
	deadline := time.Now().Add(5 * time.Second)
	var info *accounts.ComplimentaryResetInfo
	for time.Now().Before(deadline) {
		if info = usageStatusReset(t, ref); info != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if info == nil || !info.Known || info.Remaining == nil || *info.Remaining != 1 || info.Source != agentclaude.ResetProgram {
		t.Fatalf("fallback reset = %+v", info)
	}
	for i := 0; i < 3; i++ {
		ref.forgetUsageWindows(accounts.Account{ID: "held", Provider: accounts.ProviderClaude})
		_ = usageStatusReset(t, ref)
	}
	if n := fake.readsWithSkipSpend(); n != 1 {
		t.Fatalf("fallback reads = %d over several sweeps; want 1 per interval", n)
	}

	// The sweep's own read carries the block: no fallback read at all.
	withBlock := &anthropicFake{t: t, block: block}
	server, _ = resetDaemon(t, withBlock)
	server.AccountRef.EnableClaudeResetFallback(time.Hour)
	if info := usageStatusReset(t, server.AccountRef); info == nil || !info.Known {
		t.Fatalf("sweep block not published: %+v", info)
	}
	time.Sleep(50 * time.Millisecond)
	if n := withBlock.readsWithSkipSpend(); n != 0 {
		t.Fatalf("%d fallback reads while the sweep's read carried the block", n)
	}
}

// ageResets makes what the daemon read of id's resets older, and its last claim.
func (r *AccountRef) ageResets(id string, by time.Duration) {
	r.claudeResetMu.Lock()
	defer r.claudeResetMu.Unlock()
	entry := r.claudeResetStatuses[id]
	entry.at = entry.at.Add(-by)
	r.claudeResetStatuses[id] = entry
	if sent, claimed := r.claudeResetClaimSentAt[id]; claimed {
		r.claudeResetClaimSentAt[id] = sent.Add(-by)
	}
}

// PATCHES §46.7: one call claims, and a 429 does not fail it.

// attrs is every value key took on the lines logged as message, in order.
func (l *logRecords) attrs(message, key string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, record := range l.records {
		if record.Message != message {
			continue
		}
		record.Attrs(func(attr slog.Attr) bool {
			if attr.Key == key {
				out = append(out, attr.Value.String())
				return false
			}
			return true
		})
	}
	return out
}

const oneCallClaim = `{"account":"held","dry_run":false,"confirm_account":"held"}`

// Seen live on 2026-09-29: the claim's own status read drew a 429 and the
// claim failed. Now the daemon waits it out -- Anthropic's Retry-After when it
// sends one, else 30 s -- reads again, and claims exactly once.
func TestClaudeResetWaitsOutARateLimitedStatusRead(t *testing.T) {
	for _, tc := range []struct {
		name, retryAfter string
		want             time.Duration
	}{
		{"Retry-After honoured", "7", 7 * time.Second},
		{"no Retry-After: 30 s", "", 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)),
				claimBody: `{"result":"reset","resets_left":0}`, statusSeq: []int{http.StatusTooManyRequests}, rateLimitRetryAfter: tc.retryAfter}
			server, _, sleeps := resetDaemonSleeps(t, fake)
			code, response := postClaudeReset(t, server.Handler(), oneCallClaim)
			if code != http.StatusOK || response.Result != "reset" || fake.claimCount() != 1 || response.ClaimAttempts != 1 {
				t.Fatalf("%d %+v; %d claims; want one claim that answered reset", code, response, fake.claimCount())
			}
			if waits := sleeps.all(); len(waits) != 1 || waits[0] != tc.want {
				t.Fatalf("waits = %v, want [%v]", waits, tc.want)
			}
			if n := fake.readsWithSkipSpend(); n != 2 || response.StatusSource != "live" || response.RateLimitWaitSeconds != int64(tc.want/time.Second) {
				t.Fatalf("%d status reads, source %q, waited %ds", n, response.StatusSource, response.RateLimitWaitSeconds)
			}
		})
	}
}

// The block of the sweep's own usage read is enough to claim by while it is
// fresh (§46.7), so a status read that would answer 429 is not waited for.
func TestClaudeResetTakesAFreshCachedBlockWithoutReadingLive(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)),
		claimBody: `{"result":"reset","resets_left":0}`, statusCode: http.StatusTooManyRequests}
	server, _, sleeps := resetDaemonSleeps(t, fake)
	if info := usageStatusReset(t, server.AccountRef); info == nil || !info.Known {
		t.Fatalf("calibration: the sweep's read did not cache the block: %+v", info)
	}
	code, response := postClaudeReset(t, server.Handler(), oneCallClaim)
	if code != http.StatusOK || response.Result != "reset" || fake.claimCount() != 1 || response.StatusSource != "cache" || len(sleeps.all()) != 0 {
		t.Fatalf("%d %+v; %d claims after the waits %v, want one at once by the cached block", code, response, fake.claimCount(), sleeps.all())
	}
}

// A refusal is never taken from the cache: a cached block that says the
// grant is not usable yet (not at a limit then) is read again live, and the
// live block -- at a limit now -- is claimed.
func TestClaudeResetReadsLiveBeforeRefusingOnACachedBlock(t *testing.T) {
	future := time.Now().Add(20 * 24 * time.Hour)
	fake := &anthropicFake{t: t, block: resetBlock(true, false, false, false, 1, future), claimBody: `{"result":"reset","resets_left":0}`}
	server, _ := resetDaemon(t, fake)
	_ = usageStatusReset(t, server.AccountRef)
	fake.mu.Lock()
	fake.block = resetBlock(true, true, true, false, 1, future)
	fake.mu.Unlock()
	code, response := postClaudeReset(t, server.Handler(), oneCallClaim)
	if code != http.StatusOK || response.Result != "reset" || response.StatusSource != "live" || fake.claimCount() != 1 || fake.readsWithSkipSpend() != 1 {
		t.Fatalf("%d %+v; %d claims, %d live reads", code, response, fake.claimCount(), fake.readsWithSkipSpend())
	}
}

// A 429 on the profile read is waited out like one on the status read.
func TestClaudeResetWaitsOutARateLimitedProfileRead(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)),
		profileSeq: []int{http.StatusTooManyRequests}, rateLimitRetryAfter: "12", claimBody: `{"result":"reset","resets_left":0}`}
	server, _, sleeps := resetDaemonSleeps(t, fake)
	code, response := postClaudeReset(t, server.Handler(), oneCallClaim)
	if code != http.StatusOK || response.Result != "reset" || fake.claimCount() != 1 || fake.profileReads != 2 {
		t.Fatalf("%d %+v; %d claims, %d profile reads", code, response, fake.claimCount(), fake.profileReads)
	}
	if waits := sleeps.all(); len(waits) != 1 || waits[0] != 12*time.Second {
		t.Fatalf("waits = %v, want [12s]", waits)
	}
}

// A caller that has gone (Ctrl-C) before the claim went out spends nothing.
func TestClaudeResetSendsNothingOnceTheCallerHasGone(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)), claimBody: `{"result":"reset","resets_left":0}`}
	server, _ := resetDaemon(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, loopbackAdminRequest(http.MethodPost, ClaudeResetPath, strings.NewReader(oneCallClaim)).WithContext(ctx))
	if fake.claimCount() != 0 {
		t.Fatalf("a claim went out for a caller that had gone: %d %s", recorder.Code, recorder.Body.String())
	}
	// Calibration: the same request from a caller still there claims.
	if _, response := postClaudeReset(t, server.Handler(), oneCallClaim); response.Result != "reset" || fake.claimCount() != 1 {
		t.Fatalf("calibration: %+v", response)
	}
}

// A block read before the account's last claim is never gone by again, also
// when no other can be read: the claim may have landed, and the block cannot
// know.
func TestClaudeResetNeverGoesByABlockReadBeforeTheLastClaim(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)), claimStatus: http.StatusBadGateway}
	server, _ := resetDaemon(t, fake)
	_ = usageStatusReset(t, server.AccountRef)
	if _, first := postClaudeReset(t, server.Handler(), oneCallClaim); !first.Unconfirmed || first.StatusSource != "cache" {
		t.Fatalf("calibration: %+v", first)
	}
	fake.mu.Lock()
	fake.statusCode = http.StatusTooManyRequests
	fake.mu.Unlock()
	if _, second := postClaudeReset(t, server.Handler(), oneCallClaim); fake.claimCount() != 1 || second.Claimed || !strings.Contains(second.Error, "429") {
		t.Fatalf("an unreadable live read fell back to the block before the claim (%d sent): %+v", fake.claimCount(), second)
	}
}

// A cached block belongs to the login that read it: after the profile is
// logged in again (another token), the claim reads live.
func TestClaudeResetCachedBlockIsBoundToTheLogin(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)),
		claimBody: `{"result":"reset","resets_left":0}`}
	server, _ := resetDaemon(t, fake)
	_ = usageStatusReset(t, server.AccountRef)
	if err := server.AccountRef.claudeStore.ImportProfileCredential("held", agentclaude.CredentialInfo{
		AccessToken: "relogin-access", RefreshToken: "relogin-refresh", SubscriptionType: "max",
		ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	_, response := postClaudeReset(t, server.Handler(), oneCallClaim)
	if response.Result != "reset" || response.StatusSource != "live" || fake.readsWithSkipSpend() != 1 {
		t.Fatalf("a claim after a new login went by the old login's block: %+v, %d live reads", response, fake.readsWithSkipSpend())
	}
}

// A claim is sent only with time left to send it and read its answer.
func TestClaudeResetSendsNothingWithoutTimeLeftForTheClaim(t *testing.T) {
	fake := &anthropicFake{t: t, block: resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour)),
		claimBody: `{"result":"reset","resets_left":0}`}
	server, _ := resetDaemon(t, fake)
	claim := false
	short, cancel := context.WithTimeout(t.Context(), claudeResetClaimReserve-5*time.Second)
	defer cancel()
	response, _ := server.claudeReset(short, short, ClaudeResetRequest{Account: "held", DryRun: &claim, ConfirmAccount: "held"})
	if fake.claimCount() != 0 || response.Claimed || !strings.Contains(response.Refusal, "nothing was sent") {
		t.Fatalf("a claim went out without the time for it: %+v, %d sent", response, fake.claimCount())
	}
}

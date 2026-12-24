package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// The cedar_ember block as Anthropic answered it on 2026-09-29 (read-only,
// ?cedar_ember=1&skip_spend=1), ids and times kept, nothing else changed.
const liveResetBlock = `{
  "eligible": true,
  "ineligible_reason": null,
  "at_limit": false,
  "exhausted": [],
  "grants": [{
    "id": "opus_5_5_launch",
    "label": "Claude Opus 5.5 launch: one usage-limit reset for Pro and Max",
    "resets_total": 1,
    "resets_left": 1,
    "starts_at": "2026-09-24T16:00:00+00:00",
    "ends_at": "2026-10-22T16:00:00+00:00",
    "clears": ["five_hour", "seven_day", "seven_day_overage_included"],
    "paused": false,
    "usable_now": false,
    "use_requires_limit": true,
    "percent_used": {"five_hour": 12, "seven_day": 40},
    "blocking": []
  }],
  "next_grant_id": "opus_5_5_launch",
  "weekly_resets_at": "2026-10-01T09:00:00+00:00",
  "cooldown_until": null
}`

// Absent and null are "not read" (nil, no error), never a block that says
// "no reset"; a block Claude Code would call malformed is an error; a grant
// Claude Code would drop is dropped, and defaults are Claude Code's.
func TestParseResetStatusReadsAbsentNullAndDriftAsClaudeCodeDoes(t *testing.T) {
	for _, raw := range []string{"", "null", "  null  "} {
		status, err := ParseResetStatus(json.RawMessage(raw))
		if status != nil || err != nil {
			t.Fatalf("%q: got %+v, %v; want nil, nil", raw, status, err)
		}
	}
	for _, raw := range []string{`"yes"`, `[]`, `{}`, `{"eligible":"true"}`, `{"eligible":null}`} {
		if status, err := ParseResetStatus(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: got %+v, want malformed", raw, status)
		}
	}
	status, err := ParseResetStatus(json.RawMessage(`{"eligible":false,"ineligible_reason":"no_grant","grants":[
		{"id":"BAD ID","resets_left":1},
		{"id":"ok_one","resets_left":1.5},
		{"id":"ok_two","resets_left":-1},
		{"id":"kept","resets_left":0}
	],"next_grant_id":"not_there"}`))
	if err != nil {
		t.Fatal(err)
	}
	if status.Eligible || status.IneligibleReason != "no_grant" {
		t.Fatalf("status = %+v", status)
	}
	if len(status.Grants) != 1 || status.Grants[0].ID != "kept" || !status.Grants[0].UseRequiresLimit {
		t.Fatalf("grants = %+v, want only the valid one with use_requires_limit defaulting true", status.Grants)
	}
	if status.NextGrantID != "" {
		t.Fatalf("next_grant_id naming no grant was kept: %q", status.NextGrantID)
	}
}

// A reset block that does not decode must not cost the usage read that routing
// needs.
func TestAStrangeResetBlockCostsNoLimits(t *testing.T) {
	var usage UsageResponse
	err := json.Unmarshal([]byte(`{"five_hour":{"utilization":1,"resets_at":""},"cedar_ember":{"eligible":7}}`), &usage)
	if err != nil || usage.FiveHour == nil {
		t.Fatalf("read %+v, %v; want the five-hour window", usage, err)
	}
}

func TestResetInfoMapsTheBlockOntoTheUsageRow(t *testing.T) {
	now := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
	status, _ := ParseResetStatus(json.RawMessage(liveResetBlock))
	info := ResetInfo(status, now)
	if info == nil || !info.Known || !info.Available || info.Source != ResetProgram ||
		info.Remaining == nil || *info.Remaining != 1 || info.Total == nil || *info.Total != 1 ||
		info.Eligible == nil || !*info.Eligible || info.ExpiresAt != "2026-10-22T16:00:00+00:00" ||
		len(info.Clears) != 3 || info.Consumed || info.Status != "" {
		t.Fatalf("info = %+v", info)
	}

	used, _ := ParseResetStatus(json.RawMessage(`{"eligible":true,"grants":[{"id":"g","resets_total":1,"resets_left":0,"ends_at":"2026-10-22T16:00:00+00:00"}]}`))
	info = ResetInfo(used, now)
	if info.Available || !info.Consumed || *info.Remaining != 0 || info.Status != "" {
		t.Fatalf("used info = %+v", info)
	}

	expired := ResetInfo(status, time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC))
	if expired.Available || *expired.Remaining != 0 || expired.Status != "expired" {
		t.Fatalf("expired info = %+v", expired)
	}

	none, _ := ParseResetStatus(json.RawMessage(`{"eligible":false,"ineligible_reason":"no_grant"}`))
	info = ResetInfo(none, now)
	if info.Available || info.Eligible == nil || *info.Eligible || info.IneligibleReason != "no_grant" || info.Remaining != nil {
		t.Fatalf("no-grant info = %+v", info)
	}

	if ResetInfo(nil, now) != nil {
		t.Fatal("an unread block produced a row")
	}
	unreadable := UnreadableResetInfo()
	if unreadable.Known || unreadable.Status != "unreadable" || unreadable.IneligibleReason != ResetUnreadableReason {
		t.Fatalf("unreadable = %+v", unreadable)
	}
}

// The row splits what is left by kind, and only a live grant that clears the
// general week holds the week back, until the soonest of them ends. A Fable
// reset holds no week.
func TestResetInfoCountsByKindAndHoldsTheWeek(t *testing.T) {
	now := time.Date(2026, 11, 9, 20, 0, 0, 0, time.UTC)
	const past, soon, later = "2026-11-01T00:00:00Z", "2026-11-25T00:00:00Z", "2026-12-01T00:00:00Z"
	grant := func(id string, left int, ends, rest string) string {
		return fmt.Sprintf(`{"id":%q,"resets_total":2,"resets_left":%d,"ends_at":%q%s}`, id, left, ends, rest)
	}
	const clearsWeek, clearsFable = `,"clears":["five_hour","seven_day","seven_day_overage_included"]`, `,"clears":["seven_day_overage_included"]`
	fable, week := grant("fable", 2, soon, clearsFable), grant("week", 1, later, clearsWeek)
	for name, tc := range map[string]struct {
		grants []string
		held   string
		left   map[string]int
	}{
		"Fable resets alone":            {[]string{fable}, "", map[string]int{"fable": 2}},
		"a week reset that ends later":  {[]string{fable, week}, later, map[string]int{"fable": 2, "week": 1}},
		"a sooner one":                  {[]string{week, grant("sooner", 1, soon, clearsWeek)}, soon, map[string]int{"week": 2}},
		"one that lists nothing":        {[]string{grant("unlisted", 1, soon, "")}, soon, map[string]int{"week": 1}},
		"one that is used, one expired": {[]string{grant("used", 0, soon, clearsWeek), grant("expired", 1, past, clearsWeek), week}, later, map[string]int{"week": 1}},
		"one that is paused":            {[]string{grant("paused", 1, soon, clearsWeek+`,"paused":true`)}, "", map[string]int{"week": 1}},
	} {
		status, err := ParseResetStatus(json.RawMessage(`{"eligible":true,"grants":[` + strings.Join(tc.grants, ",") + `]}`))
		if err != nil {
			t.Fatal(err)
		}
		if info := ResetInfo(status, now); info.WeekHeldUntil != tc.held || !maps.Equal(info.RemainingByKind, tc.left) {
			t.Errorf("%s: the week is held until %q and %v is left, want %q and %v", name, info.WeekHeldUntil, info.RemainingByKind, tc.held, tc.left)
		}
	}
}

// The sweep's usage read opts into the block at no extra request, keeps the
// spend block (no skip_spend), and presents Claude Code's identity.
func TestFetchUsageOptsIntoTheResetBlock(t *testing.T) {
	var got *http.Request
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		got = req
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(`{"cedar_ember":` + liveResetBlock + `}`))}, nil
	})}
	usage, err := FetchUsage(context.Background(), client, "access-token")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("usage read made %d requests, want 1", calls)
	}
	if got.URL.Path != "/api/oauth/usage" || got.URL.Query().Get("cedar_ember") != "1" || got.URL.Query().Has("skip_spend") {
		t.Fatalf("usage read URL = %s; want cedar_ember=1 and no skip_spend", got.URL)
	}
	if ua := got.Header.Get("User-Agent"); ua != ResetClientUserAgent {
		t.Fatalf("User-Agent = %q, want %q", ua, ResetClientUserAgent)
	}
	if status, err := usage.ResetStatus(); err != nil || status == nil {
		t.Fatalf("the read's block did not decode: %+v %v", status, err)
	}
}

type recordedResetRequest struct {
	method string
	path   string
	query  string
	header http.Header
	body   []byte
}

func recordingResetClient(t *testing.T, answer func(req *http.Request) (int, string)) (*http.Client, func() []recordedResetRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []recordedResetRequest
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		mu.Lock()
		seen = append(seen, recordedResetRequest{method: req.Method, path: req.URL.Path, query: req.URL.RawQuery, header: req.Header.Clone(), body: body})
		mu.Unlock()
		status, text := answer(req)
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(text))}, nil
	})}
	return client, func() []recordedResetRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedResetRequest(nil), seen...)
	}
}

// The claim is Claude Code 2.1.284's request, byte for byte where it counts:
// the path under the organization, the three-field body in its order, the
// OAuth bearer and beta, and Claude Code's User-Agent.
func TestClaimResetSendsClaudeCodesRequest(t *testing.T) {
	client, seen := recordingResetClient(t, func(*http.Request) (int, string) {
		return http.StatusOK, `{"result":"reset","resets_left":0,"cleared":["five_hour","seven_day"]}`
	})
	claim, err := ClaimReset(context.Background(), client, "access-token",
		"0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0", "opus_5_5_launch", "4b7e0a4e-2f0c-4a57-9d8e-2a1f0c3b4d5e")
	if err != nil {
		t.Fatal(err)
	}
	requests := seen()
	if len(requests) != 1 {
		t.Fatalf("claim sent %d requests, want exactly 1", len(requests))
	}
	req := requests[0]
	if req.method != http.MethodPost || req.path != "/api/organizations/0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0/reset_rate_limits" || req.query != "" {
		t.Fatalf("claim = %s %s?%s", req.method, req.path, req.query)
	}
	if want := `{"program":"cedar_ember","grant_id":"opus_5_5_launch","request_id":"4b7e0a4e-2f0c-4a57-9d8e-2a1f0c3b4d5e"}`; string(req.body) != want {
		t.Fatalf("claim body = %s\nwant       %s", req.body, want)
	}
	for header, want := range map[string]string{
		"Authorization":  "Bearer access-token",
		"Anthropic-Beta": "oauth-2025-04-20",
		"Content-Type":   "application/json",
		"User-Agent":     "claude-cli/2.1.284 (external, cli)",
	} {
		if got := req.header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if claim.Result != ResetResultReset || claim.ResetsLeft == nil || *claim.ResetsLeft != 0 || len(claim.Cleared) != 2 || !claim.Settled() {
		t.Fatalf("claim = %+v", claim)
	}
}

// Every answer maps to one result, verbatim where Anthropic gave one, and no
// answer -- a 401 included -- is ever retried: one call, one request. Only
// reset, already_used, not_limited and ineligible settle a claim; unavailable
// (a result outside the enum included) and error may have landed, as Claude
// Code 2.1.284 treats them.
func TestClaimResetMapsEveryAnswerAndNeverRetries(t *testing.T) {
	for _, tc := range []struct {
		status   int
		body     string
		want     string
		reason   string
		settled  bool
		landed   bool
		err      bool
		answered string
	}{
		{200, `{"result":"reset","resets_left":0}`, ResetResultReset, "", true, false, false, ""},
		{200, `{"result":"already_used","reason":"already_used"}`, ResetResultAlreadyUsed, "already_used", true, false, false, ""},
		{200, `{"result":"not_limited","reason":"not_limited"}`, ResetResultNotLimited, "not_limited", true, false, false, ""},
		{200, `{"result":"cooldown","cooldown_until":"2026-09-30T00:00:00Z"}`, ResetResultCooldown, "", false, false, false, ""},
		{200, `{"result":"ineligible","reason":"surface"}`, ResetResultIneligible, "surface", true, false, false, ""},
		{200, `{"result":"ineligible","reason":"cli_version"}`, ResetResultIneligible, "cli_version", true, false, false, ""},
		{200, `{"result":"unavailable","reason":"stamp_indeterminate"}`, ResetResultUnavailable, "stamp_indeterminate", false, true, false, ""},
		{200, `{"result":"unavailable","reason":"reset_unconfirmed","cleared":["five_hour"]}`, ResetResultUnavailable, "reset_unconfirmed", false, true, false, ""},
		{200, `{"result":"something_new"}`, ResetResultUnavailable, "", false, true, false, "something_new"},
		{200, `{"cleared":["five_hour"]}`, ResetResultUnavailable, "", false, true, false, "(none)"},
		{401, `{"error":"x"}`, ResetResultAuthError, "", false, false, false, ""},
		{403, `{"error":"x"}`, ResetResultAuthError, "", false, false, false, ""},
		{429, ``, ResetResultRateLimited, "", false, false, false, ""},
		{400, `{"type":"error","error":{"type":"invalid_request_error","message":"grant_id: unknown field"}}`, ResetResultError, "", false, true, true, ""},
		{500, ``, ResetResultError, "", false, true, true, ""},
		{200, `not json`, ResetResultError, "", false, true, true, ""},
	} {
		client, seen := recordingResetClient(t, func(*http.Request) (int, string) { return tc.status, tc.body })
		claim, err := ClaimReset(context.Background(), client, "access-token", "0b1c2d3e-4f50", "grant_a", "req_1")
		if (err != nil) != tc.err {
			t.Errorf("%d %s: err = %v, want error %v", tc.status, tc.body, err, tc.err)
		}
		if claim.Result != tc.want || claim.Reason != tc.reason || claim.Settled() != tc.settled || claim.MayHaveLanded() != tc.landed || claim.AnsweredResult != tc.answered {
			t.Errorf("%d %s: claim = %+v (settled %v, may have landed %v), want %s/%s settled %v landed %v answered %q",
				tc.status, tc.body, claim, claim.Settled(), claim.MayHaveLanded(), tc.want, tc.reason, tc.settled, tc.landed, tc.answered)
		}
		if n := len(seen()); n != 1 {
			t.Errorf("%d %s: %d requests, want exactly 1 (no retry, no refresh)", tc.status, tc.body, n)
		}
	}
}

// Why Anthropic refused a claim reaches the person who asked for it.
func TestClaimResetReportsAnthropicsError(t *testing.T) {
	client, _ := recordingResetClient(t, func(*http.Request) (int, string) {
		return 400, `{"type":"error","error":{"type":"invalid_request_error","message":"grant_id: unknown field"}}`
	})
	if _, err := ClaimReset(context.Background(), client, "access-token", "0b1c2d3e-4f50", "grant_a", "req_1"); err == nil || !strings.Contains(err.Error(), "grant_id: unknown field") {
		t.Fatalf("400 claim error = %v", err)
	}
}

// The status read asks as Claude Code does, and a 401 is told apart.
func TestAStatusReadTellsA401Apart(t *testing.T) {
	client, seen := recordingResetClient(t, func(*http.Request) (int, string) { return 401, "" })
	_, _, err := FetchResetStatus(context.Background(), client, "access-token")
	var httpErr *ResetHTTPError
	if !asResetHTTPError(err, &httpErr) || !httpErr.Unauthorized() {
		t.Fatalf("401 status read = %v, want an unauthorized ResetHTTPError", err)
	}
	if got := seen()[0]; got.method != http.MethodGet || got.query != "cedar_ember=1&skip_spend=1" {
		t.Fatalf("the status was asked for by %s %s?%s", got.method, got.path, got.query)
	}
}

func asResetHTTPError(err error, target **ResetHTTPError) bool {
	for err != nil {
		if typed, ok := err.(*ResetHTTPError); ok {
			*target = typed
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapper.Unwrap()
	}
	return false
}

func TestNewResetRequestIDMatchesClaudeCodesGuard(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		id, err := NewResetRequestID()
		if err != nil || !ResetRequestIDPattern.MatchString(id) || seen[id] {
			t.Fatalf("NewResetRequestID = %q %v (repeat %v)", id, err, seen[id])
		}
		seen[id] = true
	}
}

// Anthropic's ineligible_reason "unavailable" is its own failed read, which
// Claude Code shows as "couldn't check", never as ineligible: the row is not
// known ("?"), whatever grants ride along.
func TestResetInfoReadsUnavailableAsNotKnown(t *testing.T) {
	status, err := ParseResetStatus([]byte(`{"eligible":false,"ineligible_reason":"unavailable","grants":[{"id":"g","resets_total":1,"resets_left":1}]}`))
	if err != nil || status == nil {
		t.Fatalf("parse: %+v %v", status, err)
	}
	info := ResetInfo(status, time.Now())
	if info == nil || info.Known || info.Available || info.Status != "unavailable" || info.Remaining != nil {
		t.Fatalf("unavailable info = %+v; want known false, status unavailable", info)
	}
	tier, _ := ParseResetStatus([]byte(`{"eligible":false,"ineligible_reason":"tier","grants":[]}`))
	if info := ResetInfo(tier, time.Now()); info == nil || !info.Known || info.IneligibleReason != "tier" {
		t.Fatalf("a real ineligible reason = %+v; want known, verbatim", info)
	}
}

// The version the daemon presents can be moved without a rebuild, and only
// to a plain x.y.z.
func TestClaudeCodeUserAgentTakesAVersionOverride(t *testing.T) {
	const own = DefaultClaudeCodeVersion
	for in, want := range map[string]string{"": own, " 2.2.0 ": "2.2.0", "2.1": own, "2.1.301\r\nX-Evil: 1": own} {
		if got := claudeCodeUserAgent(in); got != "claude-cli/"+want+" (external, cli)" {
			t.Errorf("claudeCodeUserAgent(%q) = %q, want version %s", in, got, want)
		}
	}
}

// A grant clears an exhausted limit only when their lists meet.
func TestAGrantClearsWhatItLists(t *testing.T) {
	grant := ResetGrant{Clears: []string{"five_hour", "seven_day"}}
	for exhausted, want := range map[string]bool{"seven_day_opus": false, "five_hour": true} {
		if got := grant.ClearsExhausted(&ResetStatus{Exhausted: []string{exhausted}}); got != want {
			t.Errorf("clears an exhausted %s: %v, want %v", exhausted, got, want)
		}
	}
}

// The profile read names the organization a claim is addressed to and the
// account it belongs to; it is a GET and nothing else.
func TestFetchResetProfileNamesTheOrganizationAndAccount(t *testing.T) {
	client, seen := recordingResetClient(t, func(*http.Request) (int, string) {
		return 200, `{"account":{"uuid":"acct-1","email_address":"held@example.com"},"organization":{"uuid":"0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}}`
	})
	profile, err := FetchResetProfile(context.Background(), client, "access-token")
	if err != nil || profile.OrganizationUUID != "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0" || profile.Email != "held@example.com" || profile.AccountUUID != "acct-1" {
		t.Fatalf("profile = %+v %v", profile, err)
	}
	if requests := seen(); len(requests) != 1 || requests[0].method != http.MethodGet || requests[0].path != "/api/oauth/profile" {
		t.Fatalf("requests = %+v", requests)
	}
}

// A 429 carries Anthropic's Retry-After back to the caller (PATCHES §46.7): in
// seconds or as an HTTP date, on the status read, the profile read and the
// claim alike -- and none of them retries on its own: one call, one request.
func TestResetRateLimitCarriesRetryAfter(t *testing.T) {
	now := time.Date(2026, 9, 29, 20, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"": 0, "7": 7 * time.Second, "0": 0, "-3": 0, "soon": 0, "999999": time.Hour,
		now.Add(90 * time.Second).Format(http.TimeFormat): 90 * time.Second,
		now.Add(-time.Minute).Format(http.TimeFormat):     0,
	} {
		if got := ParseRetryAfter(value, now); got != want {
			t.Errorf("ParseRetryAfter(%q) = %v, want %v", value, got, want)
		}
	}
	var mu sync.Mutex
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Header: http.Header{"Retry-After": {"42"}},
			Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Rate limited. Please try again later"}}`))}, nil
	})}
	ctx := context.Background()
	_, _, err := FetchResetStatus(ctx, client, "access-token")
	var httpErr *ResetHTTPError
	if !asResetHTTPError(err, &httpErr) || !httpErr.RateLimited() || httpErr.RetryAfter != 42*time.Second || !strings.Contains(err.Error(), "rate_limit_error") {
		t.Fatalf("429 status read = %v (%+v)", err, httpErr)
	}
	httpErr = nil
	_, err = FetchResetProfile(ctx, client, "access-token")
	if !asResetHTTPError(err, &httpErr) || !httpErr.RateLimited() || httpErr.RetryAfter != 42*time.Second {
		t.Fatalf("429 profile read = %v (%+v)", err, httpErr)
	}
	claim, err := ClaimReset(ctx, client, "access-token", "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0", "opus_5_5_launch", "4b7e0a4e-2f0c-4a57-9d8e-2a1f0c3b4d5e")
	if err != nil || claim.Result != ResetResultRateLimited || claim.HTTPStatus != http.StatusTooManyRequests || claim.RetryAfter != 42*time.Second {
		t.Fatalf("429 claim = %+v %v", claim, err)
	}
	if calls != 3 {
		t.Fatalf("three calls sent %d requests; want one each", calls)
	}
}

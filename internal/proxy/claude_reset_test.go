package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

// anthropicFake is Anthropic as the reset path sees it, and counts what it is asked.
type anthropicFake struct {
	t  *testing.T
	mu sync.Mutex
	// block is the saved resets on every usage page.
	block string
	// onlyAsClaudeCode has the resets only on the page that Claude Code's own read gets.
	onlyAsClaudeCode bool
	// page, when set, is the status of the claim path's own read of the usage page.
	page int
	// claimStatus and claimBody answer a claim, and afterClaim is the block once one was used.
	claimStatus int
	claimBody   string
	afterClaim  string
	// busy answers the next request for the last part of a path, such as profile, with 429,
	// and to come again after so many seconds, "" for no word of when.
	busy map[string]string

	asked        map[string]int // by the last part of the path
	ownReads     int            // of the usage page, as Claude Code reads it
	claims       []map[string]any
	claimHeaders []http.Header
	waits        []time.Duration // of the claim path, none of which is slept
}

func (f *anthropicFake) client() *http.Client {
	return &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		header := http.Header{"Content-Type": {"application/json"}}
		respond := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: header,
				Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		}
		what, own := path.Base(req.URL.Path), req.URL.Query().Get("skip_spend") == "1"
		if f.asked == nil {
			f.asked = map[string]int{}
		}
		if f.asked[what]++; own {
			f.ownReads++
		}
		if after, busy := f.busy[what]; busy && (what != "usage" || own) {
			if delete(f.busy, what); after != "" {
				header.Set("Retry-After", after)
			}
			return respond(http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"Rate limited. Please try again later"}}`)
		}
		rolls := time.Now().Add(3 * 24 * time.Hour).UTC()
		switch {
		case what == "usage" && strings.Contains(req.Header.Get("Authorization"), "sk-ant-oat01"):
			return respond(http.StatusForbidden, `{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile"}}`)
		case what == "usage" && own && f.page != 0:
			return respond(f.page, `{"error":"x"}`)
		case what == "usage":
			week := rolls.Format(time.RFC3339)
			body := `{"five_hour":{"utilization":34,"resets_at":"` + time.Now().Add(2*time.Hour).UTC().Format(time.RFC3339) +
				`"},"seven_day":{"utilization":78,"resets_at":"` + week + `"},"seven_day_oauth_apps":{"utilization":10,"resets_at":"` + week + `"}`
			if f.block != "" && (own || !f.onlyAsClaudeCode) {
				body += `,"cedar_ember":` + f.block
			}
			return respond(http.StatusOK, body+`}`)
		case what == "messages": // the limits of a setup token stand in the head of an answer alone
			for _, window := range []string{"5h", "7d"} {
				header.Set("Anthropic-Ratelimit-Unified-"+window+"-Status", "allowed")
				header.Set("Anthropic-Ratelimit-Unified-"+window+"-Utilization", "0.3")
				header.Set("Anthropic-Ratelimit-Unified-"+window+"-Reset", strconv.FormatInt(rolls.Unix(), 10))
			}
			return respond(http.StatusOK, `{"type":"message"}`)
		case what == "profile":
			return respond(http.StatusOK, `{"account":{"uuid":"acct","email_address":"held@example.com"},"organization":{"uuid":"`+testResetOrg+`"}}`)
		case req.Method == http.MethodPost && req.URL.Path == "/api/organizations/"+testResetOrg+"/reset_rate_limits":
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			f.claims, f.claimHeaders = append(f.claims, body), append(f.claimHeaders, req.Header.Clone())
			status := cmp.Or(f.claimStatus, http.StatusOK)
			if status == http.StatusOK && strings.Contains(f.claimBody, `"reset"`) && f.afterClaim != "" {
				f.block = f.afterClaim
			}
			return respond(status, f.claimBody)
		case what == "token":
			return respond(http.StatusBadRequest, `{"error":"invalid_grant"}`)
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

// resetDaemon is a daemon holding one Claude login ("held").
func resetDaemon(t *testing.T, fake *anthropicFake) (Server, *logRecords) {
	t.Helper()
	sleep := claudeResetSleep
	claudeResetSleep = func(ctx context.Context, d time.Duration) error {
		fake.waits = append(fake.waits, d)
		return ctx.Err()
	}
	t.Cleanup(func() { claudeResetSleep = sleep })
	logs := &logRecords{}
	server := Server{
		AccountRef:   &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: agentclaude.Store{Dir: t.TempDir()}, client: fake.client()},
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		Logger:       slog.New(logs),
	}
	signsIn(t, server, "held-access")
	return server, logs
}

// signsIn gives held another token, which may be a setup token.
func signsIn(t *testing.T, server Server, token string) {
	t.Helper()
	login := agentclaude.CredentialInfo{AccessToken: token, RefreshToken: "held-refresh", SubscriptionType: "max", ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli()}
	if strings.HasPrefix(token, "sk-ant-oat01") {
		login = agentclaude.CredentialInfo{AccessToken: token, ExpiresAt: time.Now().Add(300 * 24 * time.Hour).UnixMilli(), Scopes: []string{agentclaude.SetupTokenScope}}
	}
	if err := server.AccountRef.claudeStore.ImportProfileCredential("held", login); err != nil {
		t.Fatal(err)
	}
}

// signsInAs gives the profile name a login that is known by address.
func signsInAs(t *testing.T, server Server, name, address string) {
	t.Helper()
	store := server.AccountRef.claudeStore
	if err := store.ImportProfileCredential(name, agentclaude.CredentialInfo{AccessToken: name + "-access", RefreshToken: name + "-refresh", ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(store.PreferredInstancePath(store.InstancePath(name)), ".claude.json")
	if err := os.WriteFile(file, []byte(`{"oauthAccount":{"emailAddress":"`+address+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func postClaudeReset(t *testing.T, handler http.Handler, body string) (int, ClaudeResetResponse) {
	t.Helper()
	return postClaudeResetFrom(t.Context(), t, handler, body)
}

func postClaudeResetFrom(caller context.Context, t *testing.T, handler http.Handler, body string) (int, ClaudeResetResponse) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, loopbackAdminRequest(http.MethodPost, ClaudeResetPath, strings.NewReader(body)).WithContext(caller))
	var response ClaudeResetResponse
	if recorder.Code == http.StatusOK || strings.HasPrefix(recorder.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("response did not decode (%d): %s", recorder.Code, recorder.Body.String())
		}
	}
	return recorder.Code, response
}

const oneCallClaim = `{"account":"held","dry_run":false,"confirm_account":"held"}`

// claimJSON is a claim that names the organization too.
func claimJSON(extra string) string {
	return strings.TrimSuffix(oneCallClaim, "}") + `,"expected_organization":"` + testResetOrg + `"` + extra + `}`
}

// usable is the saved resets of an account at its weekly limit with one that can be used now.
func usable() string {
	return resetBlock(true, true, true, false, 1, time.Now().Add(20*24*time.Hour))
}

// A request that leaves a word out, or whose sender has gone or cannot wait for the answer, uses
// nothing, and neither does one for an account that the daemon does not hold.
func TestAClaimGoesOutOnlyWhenItIsMeant(t *testing.T) {
	gone, leave := context.WithCancel(t.Context())
	leave()
	hurried, cancel := context.WithTimeout(t.Context(), claudeResetClaimReserve-5*time.Second)
	defer cancel()
	for _, c := range []struct {
		words, body string
		caller      context.Context
		status      int
		claims      int
	}{
		{"it is meant", oneCallClaim, t.Context(), http.StatusOK, 1},
		{"it asks what would happen", `{"account":"held","dry_run":true}`, t.Context(), http.StatusOK, 0},
		{"it does not say", `{"account":"held"}`, t.Context(), http.StatusOK, 0},
		{"the account is not named twice", `{"account":"held","dry_run":false}`, t.Context(), http.StatusBadRequest, 0},
		{"another is named the second time", `{"account":"held","dry_run":false,"confirm_account":"other"}`, t.Context(), http.StatusBadRequest, 0},
		{"two logins have the address that it names", `{"account":"both@example.com","dry_run":false,"confirm_account":"both@example.com"}`, t.Context(), http.StatusConflict, 0},
		{"nobody has that name", `{"account":"nobody","dry_run":false,"confirm_account":"nobody"}`, t.Context(), http.StatusNotFound, 0},
		{"Ctrl-C came first", oneCallClaim, gone, http.StatusOK, 0},
		{"there is no time for the answer", oneCallClaim, hurried, http.StatusOK, 0},
		{"the login is another organization's by now", strings.Replace(claimJSON(""), testResetOrg, "another", 1), t.Context(), http.StatusOK, 0},
	} {
		fake := &anthropicFake{t: t, block: usable(), claimBody: `{"result":"reset","resets_left":0}`}
		server, _ := resetDaemon(t, fake)
		for _, name := range []string{"held", "twin"} {
			signsInAs(t, server, name, "both@example.com")
		}
		status, response := postClaudeResetFrom(c.caller, t, server.Handler(), c.body)
		if status != c.status || fake.claimCount() != c.claims || response.Claimed != (c.claims > 0) {
			t.Errorf("%s: %d resets asked for, want %d: %d %+v", c.words, fake.claimCount(), c.claims, status, response)
		}
	}
}

// Anthropic publishes nothing of this request, so it goes out as Claude Code sends it, and only for
// the reset that Claude Code would use: the one that Anthropic names next, if it can be used now.
func TestAClaimIsTheOneThatClaudeCodeWouldSend(t *testing.T) {
	ends := time.Now().Add(20 * 24 * time.Hour)
	two := func(next string) string {
		grant := `"resets_total":1,"resets_left":1,"usable_now":true,"clears":["five_hour"],"ends_at":"` + ends.UTC().Format(time.RFC3339) + `"}`
		return `{"eligible":true,"at_limit":true,"exhausted":["five_hour"],"next_grant_id":` + next + `,"grants":[{"id":"grant_a",` + grant + `,{"id":"grant_b",` + grant + `]}`
	}
	for _, c := range []struct{ words, block, named, uses string }{
		{"the only one", usable(), "", "opus_5_5_launch"},
		{"the next of two", two(`"grant_b"`), "", "grant_b"},
		{"the next of two, by its name", two(`"grant_b"`), "grant_b", "grant_b"},
		{"the other one, by its name", two(`"grant_a"`), "grant_b", ""},
		{"one that nobody knows", usable(), "nope", ""},
		{"none is next", two("null"), "", ""},
		{"before a limit, which it needs", resetBlock(true, false, false, false, 1, ends), "", ""},
		{"before a limit, which it does not need", resetBlock(true, true, false, false, 1, ends), "", "opus_5_5_launch"},
		{"used already", resetBlock(true, false, true, false, 0, ends), "", ""},
		{"paused", resetBlock(true, true, true, true, 1, ends), "", ""},
		{"ended an hour ago", resetBlock(true, true, true, false, 1, time.Now().Add(-time.Hour)), "", ""},
		{"not for this account", resetBlock(false, false, false, false, 0, ends), "", ""},
		{"Anthropic cannot read them now", strings.NewReplacer(`"eligible":true`, `"eligible":false`, `"ineligible_reason":null`, `"ineligible_reason":"unavailable"`).Replace(usable()), "", ""},
	} {
		fake := &anthropicFake{t: t, block: c.block, claimBody: `{"result":"reset","resets_left":0}`}
		server, _ := resetDaemon(t, fake)
		_, response := postClaudeReset(t, server.Handler(), claimJSON(`,"grant_id":"`+c.named+`"`))
		if c.uses == "" {
			if fake.claimCount() != 0 || response.Claimable || response.Refusal == "" {
				t.Errorf("%s: %d claims, want none and why: %+v", c.words, fake.claimCount(), response)
			}
			continue
		}
		want := map[string]any{"program": "cedar_ember", "grant_id": c.uses, "request_id": response.RequestID}
		if len(fake.claims) != 1 || !maps.Equal(fake.claims[0], want) || !agentclaude.ResetRequestIDPattern.MatchString(response.RequestID) ||
			fake.claimHeaders[0].Get("User-Agent") != agentclaude.ResetClientUserAgent {
			t.Errorf("%s: sent %v with %v, want %v once", c.words, fake.claims, fake.claimHeaders, want)
		}
	}
}

// A renewal here would end the login that Claude Code holds, so a login that Anthropic refuses is
// told, and nothing is renewed or tried again.
func TestAClaimNeverRenewsALogin(t *testing.T) {
	for _, fake := range []*anthropicFake{{page: http.StatusUnauthorized}, {claimStatus: http.StatusUnauthorized}} {
		fake.t, fake.block, fake.claimBody = t, usable(), `{"error":"unauthorized"}`
		server, _ := resetDaemon(t, fake)
		_, response := postClaudeReset(t, server.Handler(), oneCallClaim)
		if response.Result != "auth_error" || fake.asked["token"] != 0 || fake.asked["usage"] != 1 || len(fake.claims) > 1 {
			t.Errorf("%+v, after %v", response, fake.asked)
		}
	}
}

// Seen live on 2026-09-29: the claim's own look at the usage page drew a 429, and the claim failed.
// It waits as long as Anthropic says, and a while when it does not say, and goes out once.
func TestAClaimWaitsWhileAnthropicIsBusy(t *testing.T) {
	for _, c := range []struct {
		at, after string
		wait      time.Duration
	}{{"usage", "7", 7 * time.Second}, {"usage", "", claudeResetBackoff[0]}, {"profile", "12", 12 * time.Second}} {
		fake := &anthropicFake{t: t, block: usable(), claimBody: `{"result":"reset","resets_left":0}`, busy: map[string]string{c.at: c.after}}
		server, _ := resetDaemon(t, fake)
		_, response := postClaudeReset(t, server.Handler(), oneCallClaim)
		if response.Result != "reset" || fake.claimCount() != 1 || !slices.Equal(fake.waits, []time.Duration{c.wait}) {
			t.Errorf("the %s page is busy, %q: %d claims after waits of %v: %+v", c.at, c.after, fake.claimCount(), fake.waits, response)
		}
	}
}

// A claim goes by the page that the daemon read last, so that Anthropic is not asked twice in a
// minute, which drew the 429 of 2026-09-29. It asks again when that page says no, since the account
// may have met its limit meanwhile, and when somebody signed in anew. What was read before a claim
// that may have landed counts no more, also when nobody can read the page now.
func TestWhenAClaimGoesByThePageOfBefore(t *testing.T) {
	for _, c := range []struct {
		words     string
		before    string // what the page said
		meanwhile func(*testing.T, Server, *anthropicFake)
		page      int
		claims    int
		source    string
	}{
		{"nothing happened, and the page is busy now", usable(), nil, http.StatusTooManyRequests, 1, "cache"},
		{"it said no, and the account met its limit", resetBlock(true, false, false, false, 1, time.Now().Add(20*24*time.Hour)), nil, 0, 1, "live"},
		{"somebody signed in anew", usable(), func(t *testing.T, server Server, _ *anthropicFake) { signsIn(t, server, "another-access") }, 0, 1, "live"},
		{"a claim may have landed, and the page is busy now", usable(), func(t *testing.T, server Server, fake *anthropicFake) {
			fake.claimStatus = http.StatusBadGateway
			postClaudeReset(t, server.Handler(), oneCallClaim)
		}, http.StatusTooManyRequests, 1, ""},
	} {
		fake := &anthropicFake{t: t, block: c.before, claimBody: `{"result":"reset","resets_left":0}`}
		server, _ := resetDaemon(t, fake)
		usageStatusReset(t, server.AccountRef)
		if fake.block = usable(); c.meanwhile != nil {
			c.meanwhile(t, server, fake)
		}
		fake.page = c.page
		if _, response := postClaudeReset(t, server.Handler(), oneCallClaim); fake.claimCount() != c.claims || response.StatusSource != c.source {
			t.Errorf("%s: %d claims by the %q page, want %d by the %q one: %+v", c.words, fake.claimCount(), response.StatusSource, c.claims, c.source, response)
		}
	}
}

// Anthropic does not say whether a claim went through. What it says that it cleared counts, and the
// next request is the same one, until one of them has an answer that settles it. A 429 settles that
// nothing was used.
func TestAnUnconfirmedClaimIsAskedAgainByItsName(t *testing.T) {
	fake := &anthropicFake{t: t, block: usable(), claimBody: `{"result":"unavailable","reason":"reset_unconfirmed","cleared":["five_hour","seven_day"]}`}
	server, _ := resetDaemon(t, fake)
	server.SchedulerRef.MarkExhausted(accounts.ProviderClaude, "held", "")
	_, first := postClaudeReset(t, server.Handler(), oneCallClaim)
	if _, marked := server.SchedulerRef.ExhaustedUntilFor(accounts.ProviderClaude, "held", ""); marked || !first.Unconfirmed {
		t.Fatalf("the account still counts as used up: %v. The answer: %+v", marked, first)
	}
	for _, then := range []struct {
		status int
		body   string
	}{{http.StatusUnauthorized, `{"error":"x"}`}, {http.StatusTooManyRequests, ``}, {http.StatusOK, `{"result":"cooldown","cooldown_until":"2026-10-01T00:00:00Z"}`}} {
		fake.claimStatus, fake.claimBody = then.status, then.body
		if _, response := postClaudeReset(t, server.Handler(), oneCallClaim); response.RequestID != first.RequestID || !response.Unconfirmed {
			t.Errorf("after %d %s: %+v, want the request %s still open", then.status, then.body, response, first.RequestID)
		}
	}
	busy := &anthropicFake{t: t, block: usable(), claimStatus: http.StatusTooManyRequests}
	server, _ = resetDaemon(t, busy)
	_, limited := postClaudeReset(t, server.Handler(), oneCallClaim)
	if _, again := postClaudeReset(t, server.Handler(), oneCallClaim); limited.Unconfirmed || again.RequestID == limited.RequestID {
		t.Errorf("a claim that a 429 turned down is still open: %+v, and then %s", limited, again.RequestID)
	}
}

// usageStatusReset is what a fresh look at the pool says of held's saved resets.
func usageStatusReset(t *testing.T, ref *AccountRef) *accounts.ComplimentaryResetInfo {
	t.Helper()
	ref.InvalidateUsageStatusCache()
	for _, status := range ref.UsageStatuses(t.Context()) {
		if status.ID == "held" {
			return status.ComplimentaryReset
		}
	}
	t.Fatal("no held row")
	return nil
}

// The page that the daemon reads every few minutes may come without the saved resets. Then it asks
// as Claude Code does, once an hour, and never while the page has them. A setup token may read none:
// it is never asked for, its row says unreadable and not none, and a claim is turned down at home.
func TestHowOftenAnthropicIsAskedForSavedResetsAlone(t *testing.T) {
	const setup = "sk-ant-oat01-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, c := range []struct {
		words    string
		fake     *anthropicFake
		token    string
		least    int // in 100 minutes
		most     int
		readable bool
	}{
		{"the page has them", &anthropicFake{}, "held-access", 0, 0, true},
		{"the page comes without them", &anthropicFake{onlyAsClaudeCode: true}, "held-access", 1, 2, true},
		{"a setup token", &anthropicFake{}, setup, 0, 0, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			fake := c.fake
			fake.t, fake.block = t, usable()
			server, _ := resetDaemon(t, fake)
			signsIn(t, server, c.token)
			server.AccountRef.EnableClaudeResetFallback(time.Hour)
			var info *accounts.ComplimentaryResetInfo
			for range 20 {
				server.scoreAccounts(t.Context(), server.accountListContext(t.Context())) // the scheduled refresh
				info = usageStatusReset(t, server.AccountRef)
				time.Sleep(5 * time.Minute)
			}
			synctest.Wait()
			if fake.ownReads < c.least || fake.ownReads > c.most || info == nil || info.Known != c.readable || !c.readable && info.Status != "unreadable" {
				t.Errorf("%s: asked for them %d times, want %d to %d. The row says %+v", c.words, fake.ownReads, c.least, c.most, info)
			}
			if c.token == setup {
				before := maps.Clone(fake.asked)
				if _, response := postClaudeReset(t, http.HandlerFunc(server.handleClaudeReset), oneCallClaim); response.Refusal == "" || !maps.Equal(before, fake.asked) {
					t.Errorf("a claim with a setup token asked %v after %v: %+v", fake.asked, before, response)
				}
			}
		})
	}
}

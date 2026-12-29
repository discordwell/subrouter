package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// PATCHES §46: the "1x reset" column for Claude, and `sr claude reset` /
// `sr codex reset`.

var resetUseBy = time.Date(2026, 10, 22, 16, 0, 0, 0, time.UTC)

const testResetOrganization = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"

func heldResetInfo() *accounts.ComplimentaryResetInfo {
	one, zero, eligible := 1, 0, true
	return &accounts.ComplimentaryResetInfo{
		Known: true, Available: true, Remaining: &one, Total: &one, Used: &zero, Eligible: &eligible,
		Source: agentclaude.ResetProgram, ExpiresAt: resetUseBy.Format(time.RFC3339),
		Clears: []string{"five_hour", "seven_day", "seven_day_overage_included"},
	}
}

// claudeResetStatuses is a box's usage-status: one account holding its reset,
// one setup token, and one whose answer carried no block.
func claudeResetStatuses() []proxy.AccountUsageStatus {
	week := int64((3 * 24 * time.Hour) / time.Second)
	// The week is nearly spent (5% left) and rolls in three days, so a claim
	// of these rows just happens: no y/N (§46.11).
	windows := func() []accounts.UsageWindow {
		return []accounts.UsageWindow{
			{Name: "5h", UsedPercent: 34, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 7200},
			{Name: "7d", UsedPercent: 95, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: week},
			{Name: agentclaude.FableWindowName, UsedPercent: 10, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: week, Feature: agentclaude.FableFeature},
		}
	}
	extra := &accounts.ExtraUsageInfo{IsEnabled: true}
	return []proxy.AccountUsageStatus{
		{AccountStatus: proxy.AccountStatus{ID: "held", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
			PlanType:           "max",
			Windows:            windows(),
			ExtraUsage:         extra,
			ComplimentaryReset: heldResetInfo()},
		{AccountStatus: proxy.AccountStatus{ID: "setup", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
			PlanType:           "max",
			Windows:            windows(),
			ExtraUsage:         extra,
			ComplimentaryReset: agentclaude.UnreadableResetInfo()},
		{AccountStatus: proxy.AccountStatus{ID: "unread", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
			PlanType:   "max",
			Windows:    windows(),
			ExtraUsage: extra},
	}
}

// resetDaemonFake is a daemon (local or a box) as the reset verbs see it.
type resetDaemonFake struct {
	t        *testing.T
	token    string
	statuses []proxy.AccountUsageStatus
	peers    []proxy.PeerUsageView
	// preview/claim answer the claude-reset route.
	preview proxy.ClaudeResetResponse
	claim   proxy.ClaudeResetResponse
	// codexPreview/codexRedeem answer rate-limit-reset.
	codexPreview string
	codexRedeem  string
	// codexSeen are the rows that redeems said they go by.
	codexSeen []proxy.SeenReset
	// dropClaim reads a claim (dry_run:false, or a Codex redeem) and hangs
	// up without an answer: the answer is lost after the request went out.
	dropClaim bool
	// claimDelay holds a claim's answer that long (a daemon waiting out
	// Anthropic's 429s).
	claimDelay time.Duration
	// olderDaemon answers a claim as a §46.5 daemon does: 400, plain text,
	// asking for the preview's organization.
	olderDaemon bool

	mu            sync.Mutex
	claudeBodies  []proxy.ClaudeResetRequest
	claudeAuth    []string
	codexQueries  []url.Values
	usageReads    int
	peerViewReads int
}

func (d *resetDaemonFake) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(d.handler())
	t.Cleanup(server.Close)
	return server
}

func (d *resetDaemonFake) handler() http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.token != "" && req.Header.Get("Authorization") != "Bearer "+d.token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/_subrouter/usage-status":
			d.usageReads++
			_ = json.NewEncoder(w).Encode(d.statuses)
		case proxy.PeersUsageStatusPath:
			d.peerViewReads++
			_ = json.NewEncoder(w).Encode(proxy.PeersUsageStatus{Peers: d.peers})
		case proxy.ClaudeResetPath:
			var body proxy.ClaudeResetRequest
			raw, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(raw, &body); err != nil {
				d.t.Errorf("claude-reset body %s: %v", raw, err)
			}
			d.claudeBodies = append(d.claudeBodies, body)
			d.claudeAuth = append(d.claudeAuth, req.Header.Get("Authorization"))
			if body.DryRun == nil || *body.DryRun {
				_ = json.NewEncoder(w).Encode(d.preview)
				return
			}
			if d.dropClaim {
				hangUp(w)
				return
			}
			if d.olderDaemon {
				http.Error(w, "a claim (dry_run:false) must carry expected_organization from a preview; nothing was claimed", http.StatusBadRequest)
				return
			}
			time.Sleep(d.claimDelay)
			_ = json.NewEncoder(w).Encode(d.claim)
		case "/_subrouter/rate-limit-reset":
			query := req.URL.Query()
			d.codexQueries = append(d.codexQueries, query)
			var body struct{ Seen proxy.SeenReset }
			if raw, _ := io.ReadAll(req.Body); len(raw) > 0 {
				if err := json.Unmarshal(raw, &body); err != nil {
					d.t.Errorf("rate-limit-reset body %s: %v", raw, err)
				}
				d.codexSeen = append(d.codexSeen, body.Seen)
			}
			if query.Get("dry_run") == "true" {
				_, _ = io.WriteString(w, d.codexPreview)
				return
			}
			if d.dropClaim {
				hangUp(w)
				return
			}
			_, _ = io.WriteString(w, d.codexRedeem)
		default:
			http.NotFound(w, req)
		}
	})
}

// hangUp closes the connection without writing a response.
func hangUp(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

func (d *resetDaemonFake) claudeRequests() []proxy.ClaudeResetRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]proxy.ClaudeResetRequest(nil), d.claudeBodies...)
}

func claimablePreview() proxy.ClaudeResetResponse {
	return proxy.ClaudeResetResponse{
		Account: "held", DryRun: true, Claimable: true,
		Organization: testResetOrganization, AccountEmail: "held@example.com",
		Status: &agentclaude.ResetStatus{Eligible: true, AtLimit: true, Exhausted: []string{"five_hour"}},
		Grant: &agentclaude.ResetGrant{ID: "opus_5_5_launch", Label: "Claude Opus 5.5 launch: one usage-limit reset for Pro and Max",
			ResetsTotal: 1, ResetsLeft: 1, EndsAt: resetUseBy.Format(time.RFC3339), Clears: []string{"five_hour", "seven_day"}, UsableNow: true, UseRequiresLimit: true},
		Windows: []accounts.UsageWindow{
			{Name: "5h", UsedPercent: 100, ResetAfterSeconds: 3600},
			{Name: "7d", UsedPercent: 78, ResetAfterSeconds: int64((3 * 24 * time.Hour) / time.Second)},
		},
	}
}

// resetWeekly is the weekly roll a claim answer names.
var resetWeekly = time.Date(2026, 10, 4, 19, 0, 0, 0, time.UTC)

// claimedResponse is the daemon's answer to a claim that reset held, shaped
// like the first real claim (2026-09-29): a grant that clears the week, 7d
// 100% -> 0%, no resets left.
func claimedResponse() proxy.ClaudeResetResponse {
	left := 0
	return proxy.ClaudeResetResponse{
		Account: "held", Claimable: true, Claimed: true, Result: "reset", RequestID: "req-1", ClaimAttempts: 1,
		Grant: &agentclaude.ResetGrant{ID: "opus_5_5_launch", ResetsTotal: 1, ResetsLeft: 1, EndsAt: resetUseBy.Format(time.RFC3339),
			Clears: []string{"five_hour", "seven_day"}, UsableNow: true, UseRequiresLimit: true},
		ResetsLeftAfter: &left, Cleared: []string{"five_hour", "seven_day"}, WeeklyResetsAt: resetWeekly.Format(time.RFC3339),
		Status:       &agentclaude.ResetStatus{Eligible: true, AtLimit: true, Exhausted: []string{"seven_day"}},
		Windows:      []accounts.UsageWindow{{Name: "5h", UsedPercent: 0}, {Name: "7d", UsedPercent: 100}},
		WindowsAfter: []accounts.UsageWindow{{Name: "5h", UsedPercent: 0}, {Name: "7d", UsedPercent: 0}},
	}
}

// claimedLine is what `sr claude reset held` prints for claimedResponse.
func claimedLine(label string) string {
	return "held (" + label + "): week reset claimed — cleared five_hour, seven_day; 7d 100% -> 0% used, 5h 0%; weekly reset still " +
		resetWeekly.Local().Format("Mon Jan 2 15:04 MST") + "; 0 resets left"
}

// resetMachine is a scratch machine whose local daemon is daemon.
func resetMachine(t *testing.T, daemon *resetDaemonFake) accounts.CodexStore {
	t.Helper()
	ownHome(t)
	t.Setenv("COLUMNS", "200")
	if daemon != nil {
		local := daemon.serve(t)
		t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")
	}
	return accounts.DefaultCodexStore()
}

func runReset(t *testing.T, store accounts.CodexStore, in io.Reader, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	runner := srRunner{store: store, in: in, out: &out, errOut: &out,
		client: &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}}
	err := runner.run(context.Background(), args)
	return out.String(), err
}

// PATCHES §46.7: one command, no confirmation. `sr claude reset held` sends
// ONE request to the holding daemon -- a claim, naming the account twice and
// nothing else -- and prints one final line. No preview, no question, even
// with no terminal.
func TestClaudeResetClaimsInOneCall(t *testing.T) {
	daemon := &resetDaemonFake{t: t, statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
	store := resetMachine(t, daemon)
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	got, err := runReset(t, store, devNull, "claude", "reset", "held")
	if err != nil {
		t.Fatalf("claim: %v\n%s", err, got)
	}
	requests := daemon.claudeRequests()
	if len(requests) != 1 {
		t.Fatalf("requests = %+v; want exactly one", requests)
	}
	claim := requests[0]
	if claim.DryRun == nil || *claim.DryRun || claim.Account != "held" || claim.ConfirmAccount != "held" ||
		claim.GrantID != "" || claim.ExpectedOrganization != "" || claim.RequestID != "" {
		t.Fatalf("claim request = %+v; want dry_run:false with the account confirmed and what he saw", claim)
	}
	if claim.Seen == nil || len(claim.Seen.Windows) != 3 || claim.Seen.Windows[1].UsedPercent != 95 || claim.Seen.Left == nil || *claim.Seen.Left != 1 {
		t.Fatalf("the claim says that he saw %+v, want the row", claim.Seen)
	}
	if strings.TrimSpace(got) != claimedLine("local") {
		t.Fatalf("output:\n%s\nwant\n%s", got, claimedLine("local"))
	}

	// Early use and a wait on Anthropic's rate limit are said after the fact.
	early := claimedResponse()
	early.EarlyUse, early.RateLimitWaitSeconds = true, 90
	early.Status.Exhausted = nil
	daemon.mu.Lock()
	daemon.claim = early
	daemon.mu.Unlock()
	got, err = runReset(t, store, devNull, "claude", "reset", "held")
	if err != nil || !strings.Contains(got, "; note: it was not at a limit this reset clears (exhausted: none)") ||
		!strings.Contains(got, "(waited 1m on Anthropic's rate limit)") {
		t.Fatalf("early claim: %v\n%s", err, got)
	}
}

// An account that refused a turn carries the daemon's mark: its Fable meter
// shows as spent, whatever was read. A claim by hand must name what was read, or
// the daemon finds the meter fallen and uses nothing (PATCHES §170.6).
func TestAClaimByHandNamesTheMetersAsReadUnderARefusalsMark(t *testing.T) {
	statuses := claudeResetStatuses()
	held := &statuses[0]
	held.MeasuredWindows = slices.Clone(held.Windows)
	held.Windows[2].UsedPercent = 100
	daemon := &resetDaemonFake{t: t, statuses: statuses, preview: claimablePreview(), claim: claimedResponse()}
	store := resetMachine(t, daemon)
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if got, err := runReset(t, store, devNull, "claude", "reset", "held", "--yes"); err != nil {
		t.Fatalf("claim: %v\n%s", err, got)
	}
	requests := daemon.claudeRequests()
	if len(requests) != 1 || requests[0].Seen == nil || len(requests[0].Seen.Windows) != 3 {
		t.Fatalf("requests = %+v, want one that says what he saw", requests)
	}
	if fable := requests[0].Seen.Windows[2]; fable.UsedPercent != 10 {
		t.Fatalf("the claim says that he saw %s at %d%%, want the 10%% that was read", fable.Name, int(fable.UsedPercent))
	}
}

// Nothing is sent at all for a sweep flag, two accounts or none.
// --dry-run is for testing. It spends nothing.
func TestAResetDryRunSpendsNothing(t *testing.T) {
	statuses := append(claudeResetStatuses(), proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: "codex@example.com", Email: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true}})
	daemon := &resetDaemonFake{t: t, statuses: statuses, preview: claimablePreview(), claim: claimedResponse(), codexPreview: `{"dry_run":true,"reset":0,"results":[{"email":"codex@example.com","eligible":true,"dry_run":true}]}`}
	store := resetMachine(t, daemon)
	for _, args := range [][]string{{"claude", "reset", "held", "--dry-run"}, {"codex", "reset", "codex@example.com", "--dry-run"}} {
		if got, err := runReset(t, store, strings.NewReader(""), args...); err != nil || got == "" {
			t.Errorf("sr %v: %v\n%s", args, err, got)
		}
	}
	claude := daemon.claudeRequests()
	if len(claude) != 1 || claude[0].DryRun == nil || !*claude[0].DryRun || len(daemon.codexQueries) != 1 || daemon.codexQueries[0].Get("dry_run") != "true" {
		t.Errorf("sent %+v and %v, want a dry run of each", claude, daemon.codexQueries)
	}
}

// `sr reset claude X` is `sr claude reset X`, and Codex the same (the owner, 2026-10-01). None of the four starts an agent with the
// words as its prompt, and each works in a shell whose macOS login has ended.
func TestAResetIsSaidEitherWayRound(t *testing.T) {
	two := 2
	statuses := append(claudeResetStatuses(), proxy.AccountUsageStatus{
		AccountStatus:      proxy.AccountStatus{ID: "codex@example.com", Email: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
		ComplimentaryReset: &accounts.ComplimentaryResetInfo{Known: true, Available: true, Remaining: &two},
		Windows:            []accounts.UsageWindow{{Name: "secondary", UsedPercent: 100, LimitWindowSeconds: 604800, ResetAfterSeconds: 200000}},
	})
	daemon := &resetDaemonFake{t: t, statuses: statuses, claim: claimedResponse(), codexRedeem: `{"reset":1,"results":[{"email":"codex@example.com","eligible":true,"reset":true}]}`}
	resetMachine(t, daemon)
	endedLoginSession(t, endedSupersetSession())
	for _, args := range [][]string{{"claude", "reset", "held"}, {"reset", "Anthropic", "held"}, {"codex", "reset", "codex@example.com"}, {"reset", "OpenAI", "codex@example.com"}} {
		if got, err := captureStdout(t, func() error { return runForProgram("sr", args) }); err != nil {
			t.Errorf("sr %s: %v\n%s", strings.Join(args, " "), err, got)
		}
	}
	if len(daemon.claudeRequests()) != 2 || len(daemon.codexQueries) != 2 || daemon.codexQueries[1].Get("email") != "codex@example.com" || daemon.codexQueries[1].Get("anytime") != "true" {
		t.Errorf("the daemon got %d claims and the redeems %v, want two of each", len(daemon.claudeRequests()), daemon.codexQueries)
	}
}

func TestProviderResetRefusesBeforeAnyRequest(t *testing.T) {
	daemon := &resetDaemonFake{t: t, statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
	store := resetMachine(t, daemon)
	for _, args := range [][]string{
		{"claude", "reset", "--all"},
		{"claude", "reset", "held", "setup"},
		{"claude", "reset"},
		{"claude", "reset", "held", "--bogus"},
		{"codex", "reset", "codex@example.com", "--gto"},
		{"codex", "reset", "codex@example.com", "--best"},
	} {
		if got, err := runReset(t, store, strings.NewReader("y\n"), args...); err == nil {
			t.Fatalf("%v: no error\n%s", args, got)
		}
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if len(daemon.claudeBodies) != 0 || len(daemon.codexQueries) != 0 || daemon.usageReads != 0 {
		t.Fatalf("a refused command reached the daemon: %d claude, %d codex, %d usage reads",
			len(daemon.claudeBodies), len(daemon.codexQueries), daemon.usageReads)
	}
}

// The CLI outwaits the daemon: the daemon's budget includes up to four
// minutes of waiting out Anthropic's 429s, and its answer must arrive -- even
// though sr's runner carries a shorter client timeout (120 s in srForProgram,
// scaled down here), which a claim must not inherit.
func TestClaudeResetCLIOutwaitsTheDaemon(t *testing.T) {
	if claudeResetCLITimeout <= proxy.ClaudeResetBudget {
		t.Fatalf("CLI timeout %v <= the daemon's budget %v", claudeResetCLITimeout, proxy.ClaudeResetBudget)
	}
	daemon := &resetDaemonFake{t: t, statuses: claudeResetStatuses(), claim: claimedResponse(), claimDelay: 400 * time.Millisecond}
	store := resetMachine(t, daemon)
	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out,
		client: &http.Client{Timeout: 100 * time.Millisecond, Transport: http.DefaultTransport.(*http.Transport).Clone()}}
	if err := runner.run(context.Background(), []string{"claude", "reset", "held"}); err != nil || strings.TrimSpace(out.String()) != claimedLine("local") {
		t.Fatalf("a claim answered after the runner's client timeout: %v\n%s", err, out.String())
	}
}

// The bug of §170.3: `sr codex reset <address>` found no account whose key is a
// codex-owner hash, though `sr codex list` names it by that address. What a list
// shows as an account's name finds it, in full and ignoring case, and the daemon is
// sent its id. Part of a name finds nothing, and a name that two accounts share is
// refused with both ids.
func TestProviderResetFindsAnAccountByTheNameAListShows(t *testing.T) {
	row := func(id, email, label string) proxy.AccountUsageStatus {
		return proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: id, Email: email, Label: label, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
			Windows: []accounts.UsageWindow{{Name: "primary", UsedPercent: 100, LimitWindowSeconds: 604800, ResetAfterSeconds: 400000}}}
	}
	codex := &resetDaemonFake{t: t, statuses: []proxy.AccountUsageStatus{
		row("codex-owner-1", "codex-owner-1", "alice@example.com"),
		row("codex-owner-2", "codex-owner-2", "bob@example.com [workspace 1a2b3c4d]"),
		row("codex-owner-3", "codex-owner-3", "bob@example.com [workspace 5e6f7a8b]"),
		row("carol@example.com", "carol@example.com", "work"),
		row("codex-owner-4", "codex-owner-4", "carol@example.com"),
	}, codexRedeem: `{"reset":1,"results":[{"email":"x","eligible":true,"reset":true}]}`}
	store := resetMachine(t, codex)
	for name, id := range map[string]string{
		"alice@example.com": "codex-owner-1", "Alice@Example.com": "codex-owner-1", "codex-owner-1": "codex-owner-1",
		"bob@example.com [workspace 1a2b3c4d]": "codex-owner-2", "work": "carol@example.com",
		"carol@example.com": "carol@example.com", // an id goes before another account's label
		"alice@example":     "", "alice": "", "wor": "", "bob@example.com": "",
	} {
		codex.mu.Lock()
		codex.codexQueries = nil
		codex.mu.Unlock()
		got, err := runReset(t, store, strings.NewReader(""), "codex", "reset", name)
		codex.mu.Lock()
		sent := codex.codexQueries
		codex.mu.Unlock()
		switch {
		case id == "" && (err == nil || len(sent) != 0):
			t.Errorf("%q: sent %v, %v\n%s; want nothing sent", name, sent, err, got)
		case id != "" && (err != nil || len(sent) != 1 || sent[0].Get("email") != id):
			t.Errorf("%q: sent %v, %v\n%s; want a redeem of %s", name, sent, err, got, id)
		case name == "bob@example.com" && !strings.Contains(err.Error(), `names 2 accounts (codex-owner-2, codex-owner-3)`):
			t.Errorf("%q: %v, want both ids", name, err)
		case id == "codex-owner-1" && !strings.HasPrefix(got, "alice@example.com (local): "):
			t.Errorf("%q: the answer calls the account by another name: %s", name, got)
		}
	}
}

// Nothing claimed exits non-zero with the reason verbatim: a daemon refusal,
// and each answer Anthropic can give that is not "reset".
func TestClaudeResetNotClaimedExitsNonZero(t *testing.T) {
	refused := proxy.ClaudeResetResponse{Account: "held", Refusal: "this account's saved reset is already used"}
	notLimited := proxy.ClaudeResetResponse{Account: "held", Claimed: true, Result: "not_limited", Reason: "not_limited", RequestID: "r"}
	for want, claim := range map[string]proxy.ClaudeResetResponse{
		"held (local): not claimed: this account's saved reset is already used":   refused,
		"held (local): not claimed: Anthropic answered not_limited (not_limited)": notLimited,
	} {
		daemon := &resetDaemonFake{t: t, statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claim}
		store := resetMachine(t, daemon)
		got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held")
		if err == nil || err.Error() != want || strings.Contains(got, "reset claimed") {
			t.Fatalf("err %v, want %q\n%s", err, want, got)
		}
		if n := len(daemon.claudeRequests()); n != 1 {
			t.Fatalf("%d requests; want the one claim", n)
		}
	}
}

// A claim whose answer never came back may have landed: the command says so
// and exits non-zero. A daemon that could not be reached took nothing.
func TestClaudeResetLostAnswerSaysMayHaveLanded(t *testing.T) {
	daemon := &resetDaemonFake{t: t, statuses: claudeResetStatuses(), dropClaim: true}
	store := resetMachine(t, daemon)
	got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held")
	if err == nil || !strings.Contains(err.Error(), "held (local): may have landed: the claim's answer was lost") ||
		!strings.HasSuffix(err.Error(), "; "+resetLandedCheck) || strings.Contains(err.Error(), "dry-run") {
		t.Fatalf("lost answer: %v\n%s", err, got)
	}
	if n := len(daemon.claudeRequests()); n != 1 {
		t.Fatalf("%d requests; want the one claim", n)
	}

	codex := &resetDaemonFake{t: t, statuses: []proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "codex@example.com", Email: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
		Windows: []accounts.UsageWindow{{Name: "secondary", UsedPercent: 100, LimitWindowSeconds: 604800, ResetAfterSeconds: 200000}}}}, dropClaim: true}
	store = resetMachine(t, codex)
	if got, err := runReset(t, store, strings.NewReader(""), "codex", "reset", "codex@example.com"); err == nil ||
		!strings.Contains(err.Error(), "codex@example.com (local): may have landed") {
		t.Fatalf("lost codex answer: %v\n%s", err, got)
	}

	// Answered with success, and then cut: the codes were spent. A dry run spends nothing.
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "400")
		_, _ = io.WriteString(w, `{"reset":1,"results":[`)
	}))
	defer cut.Close()
	for _, dryRun := range []bool{false, true} {
		var lost *resetAnswerLostError
		if _, err := (srRunner{}).postReset(t.Context(), srServerConfig{Name: "local", URL: cut.URL}, resetQuery{email: "codex@example.com", dryRun: dryRun}); err == nil || errors.As(err, &lost) == dryRun {
			t.Errorf("a cut answer, dry run %t: %v", dryRun, err)
		}
	}

	if !resetRequestNeverSent(&net.OpError{Op: "dial", Err: errors.New("connection refused")}) || resetRequestNeverSent(io.ErrUnexpectedEOF) {
		t.Fatal("a dial error is never sent; an EOF after sending may have landed")
	}
}

// The account is named exactly: its profile name or its account email,
// ignoring case. A fragment or prefix of either matches nothing, and nothing
// is sent.
func TestProviderResetNamesAnAccountExactly(t *testing.T) {
	statuses := claudeResetStatuses()
	statuses[0].Email = "held@example.com"
	daemon := &resetDaemonFake{t: t, statuses: statuses, preview: claimablePreview(), claim: claimedResponse()}
	store := resetMachine(t, daemon)
	for _, name := range []string{"hel", "eld", "held@example", "held@", "example.com", "held@example.co"} {
		got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", name)
		if err == nil || !strings.Contains(err.Error(), "no daemon this machine can reach holds a Claude account") {
			t.Fatalf("fragment %q: %v\n%s", name, err, got)
		}
	}
	// A near miss is only pointed at.
	for name, want := range map[string]string{"hled": `did you mean "held"?`, "held@exmaple.com": `did you mean "held@example.com"?`, "setpu": `did you mean "setup"?`} {
		if got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", name); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: %v\n%s; want %q", name, err, got, want)
		}
	}
	if n := len(daemon.claudeRequests()); n != 0 {
		t.Fatalf("a name that is no account's reached the claim route %d times", n)
	}
	for i, name := range []string{"held@example.com", "HELD@Example.COM", "HELD"} {
		got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", name)
		requests := daemon.claudeRequests()
		if err != nil || len(requests) != i+1 || requests[i].Account != "held" || requests[i].ConfirmAccount != "held" {
			t.Fatalf("%q: %v, requests %+v\n%s", name, err, requests, got)
		}
	}
}

// What the command says of a claim whose answer got lost: that the reset is used,
// or that nobody knows, and what the same command does then. Only the first counts
// as claimed. Codex the same.
func TestALostAnswerIsSaidInPlainWords(t *testing.T) {
	at := time.Date(2026, 12, 23, 10, 15, 0, 0, time.Local)
	then := at.Format("Mon Jan 2 15:04 MST")
	one := 1
	for _, c := range []struct {
		name   string
		lost   proxy.LostClaim
		found  bool
		err    string
		claude string
		codex  string
	}{
		{"this claim, found", proxy.LostClaim{At: at, Kind: "week"}, true, "",
			"held (local): week reset claimed — the answer got lost, but Anthropic's usage page shows it used; 7d 0% used; 1 reset left",
			"codex@example.com (local): reset credit claimed — the answer got lost, but the account's list of credits shows it used"},
		{"this claim, not known", proxy.LostClaim{At: at, Kind: "week"}, false, "claim failed: 502 Bad Gateway",
			"held (local): not known whether the week reset was used: claim failed: 502 Bad Gateway. " + resetAskAgain,
			"codex@example.com (local): not known whether the reset credit was used: claim failed: 502 Bad Gateway. " + resetAskAgain},
		{"the one before, found", proxy.LostClaim{At: at, Kind: "fable", Before: true, Automatic: true}, true, "",
			"held (local): Fable reset claimed by the daemon itself at " + then + " — its answer got lost, but Anthropic's usage page shows it used; no other reset was used; 7d 0% used; 1 reset left",
			"codex@example.com (local): reset credit claimed by the daemon itself at " + then + " — its answer got lost, but the account's list of credits shows it used; no other reset was used"},
		{"the one before, not known", proxy.LostClaim{At: at, Before: true, Why: "nobody can read the page"}, false, "a longer sentence",
			"held (local): still not known whether the reset claimed at " + then + " was used: nobody can read the page. No other reset was used. " + resetAskAgain,
			"codex@example.com (local): still not known whether the reset credit claimed at " + then + " was used: nobody can read the page. No other reset was used. " + resetAskAgain},
	} {
		response := proxy.ClaudeResetResponse{Account: "held", Lost: &c.lost, FoundUsed: c.found, Unconfirmed: !c.found, Error: c.err}
		if c.found {
			response.Result, response.ResetsLeftAfter = "reset", &one
			response.WindowsAfter = []accounts.UsageWindow{{Name: "7d"}}
		}
		if line, claimed := claudeResetOutcome(response, "held", "local", providerResetOptions{}, time.Now()); line != c.claude || claimed != c.found {
			t.Errorf("%s: %v\n got %s\nwant %s", c.name, claimed, line, c.claude)
		}
		lost, _ := json.Marshal(c.lost)
		codex := &resetDaemonFake{t: t, statuses: []proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "codex@example.com", Email: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
			Windows: []accounts.UsageWindow{{Name: "secondary", UsedPercent: 100, LimitWindowSeconds: 604800, ResetAfterSeconds: 200000}}}},
			codexRedeem: fmt.Sprintf(`{"reset":%d,"results":[{"email":"codex@example.com","reset":%v,"found_used":%v,"error":%q,"lost":%s}]}`,
				map[bool]int{true: 1}[c.found], c.found, c.found, c.err, lost)}
		got, err := runReset(t, resetMachine(t, codex), strings.NewReader(""), "codex", "reset", "codex@example.com")
		if err != nil {
			got = err.Error()
		}
		if got = strings.TrimSuffix(strings.TrimSpace(got), " — 7d 100% used"); got != c.codex || (err == nil) != c.found {
			t.Errorf("%s, Codex: %v\n got %s\nwant %s", c.name, err, got, c.codex)
		}
		if older := resetResultLine(proxy.RateLimitResetResult{Email: "codex@example.com", Error: c.err, Lost: &c.lost, FoundUsed: c.found}); !c.found && older != "  "+strings.Replace(c.codex, " (local)", "", 1) {
			t.Errorf("%s, sr reset: %s", c.name, older)
		}
	}
}

// Every result the daemon can report maps to one line carrying Anthropic's
// result and reason verbatim, and only "reset" counts as claimed. unavailable
// and a 5xx or unanswered error "may have landed", never "not claimed".
func TestClaudeResetOutcomeLines(t *testing.T) {
	opts := providerResetOptions{provider: accounts.ProviderClaude, account: "held"}
	for _, tc := range []struct {
		name        string
		result      string
		reason      string
		unconfirmed bool
		httpStatus  int
		want        []string
		not         []string
	}{
		{"already_used", "already_used", "already_used", false, 0, []string{"held (server home): not claimed: Anthropic answered already_used (already_used)"}, []string{"may"}},
		{"not_limited", "not_limited", "not_limited", false, 0, []string{"not claimed: Anthropic answered not_limited (not_limited)"}, nil},
		{"cooldown", "cooldown", "", false, 0, []string{"not claimed: Anthropic answered cooldown until 2026-09-30T00:00:00Z"}, []string{"may still have landed"}},
		{"surface", "ineligible", "surface", false, 0, []string{"not claimed: Anthropic answered ineligible (surface)", "claude.ai can claim it"}, nil},
		{"cli_version", "ineligible", "cli_version", false, 0, []string{"presents claude-cli/", "SUBROUTER_CLAUDE_CODE_VERSION"}, nil},
		{"unavailable", "unavailable", "reset_unconfirmed", true, 0, []string{"may have landed — Anthropic answered unavailable (reset_unconfirmed)", resetLandedCheck}, []string{"not claimed", "dry-run"}},
		{"auth_error", "auth_error", "", false, 401, []string{"not claimed: Anthropic refused the account's token (HTTP 401); not refreshed or retried"}, []string{"may still have landed"}},
		{"rate_limited", "rate_limited", "", false, 429, []string{"not claimed: Anthropic still rate-limited the claim (HTTP 429)", "nothing was used"}, []string{"req-9", "may"}},
		{"error 5xx", "error", "", true, 502, []string{"may have landed — no definite answer: claim failed: 502"}, []string{"not claimed"}},
		{"error 4xx", "error", "", true, 400, []string{"held (server home): most likely not claimed: claim failed: 502"}, []string{"may have landed", "earlier"}},
	} {
		response := proxy.ClaudeResetResponse{Account: "held", Claimed: true, Result: tc.result, Reason: tc.reason, RequestID: "req-9",
			CooldownUntil: "2026-09-30T00:00:00Z", HTTPStatus: tc.httpStatus, Error: "claim failed: 502", Unconfirmed: tc.unconfirmed}
		line, claimed := claudeResetOutcome(response, "held", "server home", opts, time.Now())
		if claimed {
			t.Errorf("%s: counted as claimed: %q", tc.name, line)
		}
		for _, want := range tc.want {
			if !strings.Contains(line, want) {
				t.Errorf("%s: %q; want it to contain %q", tc.name, line, want)
			}
		}
		for _, not := range tc.not {
			if strings.Contains(line, not) {
				t.Errorf("%s: %q; must not contain %q", tc.name, line, not)
			}
		}
	}
	line, claimed := claudeResetOutcome(claimedResponse(), "held", "server home", opts, time.Now())
	if !claimed || line != claimedLine("server home") {
		t.Fatalf("reset: %v %q\nwant %q", claimed, line, claimedLine("server home"))
	}
	// It names the kind that was spent: a Fable reset gives back only that limit and its part of the week.
	fable := claimedResponse()
	fable.Grant = &agentclaude.ResetGrant{ID: "fable_5_2_launch", ResetsTotal: 2, ResetsLeft: 2, EndsAt: resetUseBy.Format(time.RFC3339), Clears: []string{"seven_day_overage_included"}, GivesBackWeekly: true}
	fable.Cleared = []string{"seven_day_overage_included"}
	fable.Windows = []accounts.UsageWindow{{Name: "7d", UsedPercent: 100}, {Name: agentclaude.FableWindowName, UsedPercent: 116}}
	fable.WindowsAfter = []accounts.UsageWindow{{Name: "7d", UsedPercent: 42}, {Name: agentclaude.FableWindowName, UsedPercent: 0}}
	if line, claimed := claudeResetOutcome(fable, "held", "local", opts, time.Now()); !claimed || !strings.Contains(line, "Fable reset claimed") || !strings.Contains(line, "7d 100% -> 42% used, Fable 116% -> 0%") {
		t.Fatalf("a Fable reset: %v %q", claimed, line)
	}
	// A claim that went by the daemon's cached block says the "before" and
	// the early-use note are as of that read.
	fromCache := claimedResponse()
	fromCache.StatusSource, fromCache.StatusAgeSeconds, fromCache.EarlyUse = "cache", 600, true
	fromCache.Status.Exhausted = nil
	if line, claimed := claudeResetOutcome(fromCache, "held", "local", opts, time.Now()); !claimed ||
		!strings.Contains(line, "7d 100% -> 0% used, 5h 0% (before: the daemon's read 10m ago)") ||
		!strings.Contains(line, "note: as of that read it was not at a limit this reset clears (exhausted: none)") {
		t.Fatalf("claim from the cache: %v %q", claimed, line)
	}
	cached := proxy.ClaudeResetResponse{Account: "held", Refusal: "Anthropic says resets are cooling down until 2026-09-30T00:00:00Z", StatusSource: "cache", StatusAgeSeconds: 240}
	if line, claimed := claudeResetOutcome(cached, "held", "local", opts, time.Now()); claimed || !strings.HasSuffix(line, "(the daemon's read 4m ago)") {
		t.Fatalf("cached refusal: %v %q", claimed, line)
	}
}

// The claim goes to the daemon that holds the account: this machine's when it
// does, else the box that does, with its admin token. A box for turns alone
// takes no command, and sr says so without sending anything.
func TestProviderResetGoesToTheDaemonThatHoldsTheAccount(t *testing.T) {
	t.Run("local", func(t *testing.T) {
		local := &resetDaemonFake{t: t, statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
		store := resetMachine(t, local)
		t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
		boxStatuses := claudeResetStatuses()[1:] // the box has no "held"
		box := &resetDaemonFake{t: t, token: "box-token", statuses: boxStatuses, preview: claimablePreview(), claim: claimedResponse()}
		boxesHere(t, config.Box{Name: "box", Address: box.serve(t).URL, AdminToken: "box-token"})
		if got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held"); err != nil || len(local.claudeRequests()) != 1 || len(box.claudeRequests()) != 0 ||
			strings.TrimSpace(got) != claimedLine("local") {
			t.Fatalf("err %v, local %d, box %d\n%s", err, len(local.claudeRequests()), len(box.claudeRequests()), got)
		}
	})
	t.Run("server", func(t *testing.T) {
		local := &resetDaemonFake{t: t, statuses: nil}
		store := resetMachine(t, local)
		t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
		preview := claimablePreview()
		box := &resetDaemonFake{t: t, token: "box-token", statuses: claudeResetStatuses(), preview: preview, claim: claimedResponse()}
		boxServer := box.serve(t)
		boxesHere(t, config.Box{Name: "box", Address: boxServer.URL, AdminToken: "box-token"})
		got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held")
		if err != nil || len(box.claudeRequests()) != 1 || len(local.claudeRequests()) != 0 {
			t.Fatalf("err %v, box %d, local %d\n%s", err, len(box.claudeRequests()), len(local.claudeRequests()), got)
		}
		if box.claudeAuth[0] != "Bearer box-token" || strings.TrimSpace(got) != claimedLine("server box") {
			t.Fatalf("box request auth %q\n%s", box.claudeAuth[0], got)
		}
	})
	t.Run("a box for turns alone", func(t *testing.T) {
		local := &resetDaemonFake{t: t, statuses: nil}
		store := resetMachine(t, local)
		t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
		box := &resetDaemonFake{t: t, token: "peer-token", statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
		boxesHere(t, config.Box{Name: "home", Address: box.serve(t).URL, Token: "peer-token"})
		got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held", "--yes")
		if err == nil || !strings.Contains(err.Error(), "home gets no commands from here") || !strings.Contains(err.Error(), "sr box add home --admin-token-file") {
			t.Fatalf("an account on a box for turns alone: %v\n%s", err, got)
		}
		if len(local.claudeRequests()) != 0 || len(box.claudeRequests()) != 0 {
			t.Fatalf("a claim was sent: %d here, %d to the box", len(local.claudeRequests()), len(box.claudeRequests()))
		}
	})
	// On a box the daemon is a service with a folder of its own, and sr comes to it with sudo. What is claimed there is that box's,
	// whatever the other one holds.
	t.Run("on the box itself", func(t *testing.T) {
		local := &resetDaemonFake{t: t, statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
		store := resetMachine(t, nil)
		t.Setenv("SUBROUTER_STATE_DIR", "")
		t.Setenv("SUBROUTER_LOCAL_BASE_URL", "")
		etc, service := systemdEtcDir, systemdServiceHome
		t.Cleanup(func() { systemdEtcDir, systemdServiceHome = etc, service })
		systemdEtcDir, systemdServiceHome = t.TempDir(), claudeSocketTestDir(t)
		listener, err := net.Listen("unix", filepath.Join(systemdServiceHome, controlSockName))
		if err != nil {
			t.Fatal(err)
		}
		daemon := &http.Server{Handler: local.handler()}
		go func() { _ = daemon.Serve(listener) }()
		t.Cleanup(func() { _ = daemon.Close() })
		putFile(t, config.PathIn(systemdServiceHome), `{"boxes":[{"name":"box","address":"https://203.0.113.5:31416","admin_token":"srk_x"}]}`)
		statuses := append(claudeResetStatuses(), claudeResetStatuses()[0])
		statuses[len(statuses)-1].ID = "elsewhere"
		box := &resetDaemonFake{t: t, token: "box-token", statuses: statuses, preview: claimablePreview(), claim: claimedResponse()}
		boxesHere(t, config.Box{Name: "box", Address: box.serve(t).URL, AdminToken: "box-token"})
		if got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held", "--yes"); err != nil || len(local.claudeRequests()) != 1 {
			t.Fatalf("held here and there: %v, %d claims here\n%s", err, len(local.claudeRequests()), got)
		}
		if got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "elsewhere", "--yes"); err == nil {
			t.Fatalf("held by the other box alone:\n%s", got)
		}
		if len(box.claudeRequests()) != 0 {
			t.Fatalf("the other box got %d claims", len(box.claudeRequests()))
		}
		if got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held", "--server", "box", "--yes"); err != nil || len(box.claudeRequests()) != 1 {
			t.Fatalf("the other box by its name: %v\n%s", err, got)
		}
	})
	// Names are unique only within one store: the same name on this machine
	// and on a box is two logins, and nothing is guessed.
	t.Run("same name here and on a box", func(t *testing.T) {
		local := &resetDaemonFake{t: t, statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
		store := resetMachine(t, local)
		t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
		box := &resetDaemonFake{t: t, token: "box-token", statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
		boxesHere(t, config.Box{Name: "box", Address: box.serve(t).URL, AdminToken: "box-token"})
		got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held", "--yes")
		if err == nil || !strings.Contains(err.Error(), "is on this machine's daemon and also on box") || !strings.Contains(err.Error(), "--server local or --server <name>") {
			t.Fatalf("collision: %v\n%s", err, got)
		}
		if len(local.claudeRequests()) != 0 || len(box.claudeRequests()) != 0 {
			t.Fatalf("a collision reached a daemon: local %d, box %d", len(local.claudeRequests()), len(box.claudeRequests()))
		}
		// Naming the daemon settles it.
		if got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held", "--server", "box"); err != nil || len(box.claudeRequests()) != 1 {
			t.Fatalf("--server box: %v\n%s", err, got)
		}
	})
	// A local daemon that did not answer, or answers no usage-status, may
	// hold the account: the command stops rather than try the box's.
	t.Run("local daemon silent", func(t *testing.T) {
		for name, handler := range map[string]http.HandlerFunc{
			"down": nil,
			"old":  func(w http.ResponseWriter, req *http.Request) { http.NotFound(w, req) },
		} {
			store := resetMachine(t, nil)
			daemon := deadServerURL
			if handler != nil {
				local := httptest.NewServer(handler)
				t.Cleanup(local.Close)
				daemon = local.URL
			}
			t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon+"/v1")
			t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
			box := &resetDaemonFake{t: t, token: "box-token", statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
			boxesHere(t, config.Box{Name: "box", Address: box.serve(t).URL, AdminToken: "box-token"})
			got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "held", "--yes")
			if err == nil || !strings.Contains(err.Error(), "this machine's daemon") || !strings.Contains(err.Error(), "nothing was sent") {
				t.Fatalf("%s local daemon: %v\n%s", name, err, got)
			}
			if n := len(box.claudeRequests()); n != 0 {
				t.Fatalf("%s local daemon: fell through to the box (%d requests)", name, n)
			}
		}
	})
	t.Run("nowhere", func(t *testing.T) {
		local := &resetDaemonFake{t: t, statuses: claudeResetStatuses()}
		store := resetMachine(t, local)
		if got, err := runReset(t, store, strings.NewReader(""), "claude", "reset", "nobody"); err == nil || !strings.Contains(err.Error(), "no daemon this machine can reach holds a Claude account \"nobody\"") {
			t.Fatalf("unknown account: %v\n%s", err, got)
		}
	})
}

// `sr codex reset` is the same one command on the existing rate-limit-reset
// route: ONE redeem of the named account, no preview first, no question.
func TestCodexResetRedeemsInOneCall(t *testing.T) {
	two := 2
	statuses := []proxy.AccountUsageStatus{{
		AccountStatus:      proxy.AccountStatus{ID: "codex@example.com", Email: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
		ComplimentaryReset: &accounts.ComplimentaryResetInfo{Known: true, Available: true, Remaining: &two},
		Windows:            []accounts.UsageWindow{{Name: "secondary", UsedPercent: 100, LimitWindowSeconds: 604800, ResetAfterSeconds: 200000}},
	}}
	daemon := &resetDaemonFake{t: t, statuses: statuses,
		codexPreview: `{"dry_run":true,"reset":0,"results":[{"email":"codex@example.com","eligible":true,"dry_run":true}]}`,
		codexRedeem: `{"reset":1,"results":[{"email":"codex@example.com","eligible":true,"reset":true,` +
			`"windows_before":[{"Name":"secondary","UsedPercent":100,"LimitWindowSeconds":604800,"ResetAfterSeconds":200000}],` +
			`"windows_after":[{"Name":"secondary","UsedPercent":0,"LimitWindowSeconds":604800,"ResetAfterSeconds":604800}]}]}`,
	}
	store := resetMachine(t, daemon)
	got, err := runReset(t, store, strings.NewReader(""), "codex", "reset", "codex@example.com")
	if err != nil || strings.TrimSpace(got) != "codex@example.com (local): reset credit redeemed — 7d 100% -> 0% used" {
		t.Fatalf("redeem: %v\n%s", err, got)
	}
	daemon.mu.Lock()
	queries, saw := append([]url.Values(nil), daemon.codexQueries...), daemon.codexSeen
	daemon.mu.Unlock()
	if len(saw) != 1 || saw[0].Left == nil || *saw[0].Left != 2 || len(saw[0].Windows) != 1 || saw[0].Windows[0].UsedPercent != 100 {
		t.Fatalf("the redeem says that he saw %+v, want the row", saw)
	}
	if len(queries) != 1 || queries[0].Get("email") != "codex@example.com" || queries[0].Has("dry_run") || queries[0].Has("all") || queries[0].Has("best") ||
		queries[0].Get("anytime") != "true" {
		t.Fatalf("queries = %v; want one anytime redeem of the one named account", queries)
	}

	daemon.mu.Lock()
	daemon.codexRedeem = `{"reset":0,"results":[{"email":"codex@example.com","eligible":false,"error":"not at the weekly limit"}]}`
	daemon.mu.Unlock()
	if got, err := runReset(t, store, strings.NewReader(""), "codex", "reset", "codex@example.com"); err == nil ||
		err.Error() != "codex@example.com (local): not redeemed: not at the weekly limit" {
		t.Fatalf("nothing redeemed: %v\n%s", err, got)
	}
}

// A row with no id is never a match: an empty email sent to rate-limit-reset
// is the route's smart pick, which would spend some other account's credit.
func TestCodexResetNeverSendsARowWithoutAnID(t *testing.T) {
	two := 2
	statuses := []proxy.AccountUsageStatus{{
		AccountStatus:      proxy.AccountStatus{ID: "", Email: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true},
		ComplimentaryReset: &accounts.ComplimentaryResetInfo{Known: true, Available: true, Remaining: &two},
	}}
	daemon := &resetDaemonFake{t: t, statuses: statuses,
		codexPreview: `{"dry_run":true,"reset":0,"results":[{"email":"other@example.com","eligible":true,"dry_run":true}]}`,
		codexRedeem:  `{"reset":1,"results":[{"email":"other@example.com","eligible":true,"reset":true}]}`}
	store := resetMachine(t, daemon)
	got, err := runReset(t, store, strings.NewReader("y\n"), "codex", "reset", "codex@example.com", "--yes")
	if err == nil {
		t.Fatalf("a row without an id was redeemed:\n%s", got)
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if len(daemon.codexQueries) != 0 {
		t.Fatalf("rate-limit-reset was asked %v", daemon.codexQueries)
	}
}

// The fold runs before the credential-source routing: with a server selected,
// `sr reset` goes to that server's Codex route, and `sr reset claude held`
// must instead reach the daemon that holds held.
func TestVerbFirstClaudeResetIsNeverRoutedAsACodexReset(t *testing.T) {
	local := &resetDaemonFake{t: t, statuses: nil}
	store := resetMachine(t, local)
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	box := &resetDaemonFake{t: t, token: "box-token", statuses: claudeResetStatuses(), preview: claimablePreview(), claim: claimedResponse()}
	boxesHere(t, config.Box{Name: "box", Address: box.serve(t).URL, AdminToken: "box-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "box")
	got, err := runReset(t, store, strings.NewReader(""), "reset", "claude", "held")
	if err != nil || len(box.claudeRequests()) != 1 || strings.TrimSpace(got) != claimedLine("server box") {
		t.Fatalf("err %v, box claude-reset requests %d\n%s", err, len(box.claudeRequests()), got)
	}
	box.mu.Lock()
	defer box.mu.Unlock()
	if len(box.codexQueries) != 0 {
		t.Fatalf("routed to the box's Codex reset: %v", box.codexQueries)
	}
}

// The owner's rule (2026-10-01, §46.11): a reset asks first when its week has
// more than 10% left or rolls on its own within a day; otherwise it just
// happens.
func TestResetWasteReasons(t *testing.T) {
	week := func(name string, used float64, roll time.Duration) accounts.UsageWindow {
		return accounts.UsageWindow{Name: name, UsedPercent: used, LimitWindowSeconds: 604800, ResetAfterSeconds: int64(roll / time.Second)}
	}
	fiveHour := accounts.UsageWindow{Name: "5h", UsedPercent: 100, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600}
	fable := accounts.UsageWindow{Name: agentclaude.FableWindowName, UsedPercent: 100, LimitWindowSeconds: 604800, ResetAfterSeconds: 3600, Feature: agentclaude.FableFeature}
	for _, tc := range []struct {
		name     string
		provider accounts.Provider
		windows  []accounts.UsageWindow
		want     string
	}{
		{"claude spent", accounts.ProviderClaude, []accounts.UsageWindow{fiveHour, week("7d", 100, 72*time.Hour)}, ""},
		{"claude at 10% left", accounts.ProviderClaude, []accounts.UsageWindow{week("7d", 90, 72*time.Hour)}, ""},
		{"claude at 11% left", accounts.ProviderClaude, []accounts.UsageWindow{week("7d", 89, 72*time.Hour)}, "its week is 89% used (11% left)"},
		{"claude rolls in 10h", accounts.ProviderClaude, []accounts.UsageWindow{week("7d", 100, 10*time.Hour)}, "its week rolls on its own in 10h"},
		{"claude rolls in a day", accounts.ProviderClaude, []accounts.UsageWindow{week("7d", 100, 24*time.Hour)}, ""},
		{"claude both", accounts.ProviderClaude, []accounts.UsageWindow{week("7d", 50, 10*time.Hour)}, "its week is 50% used (50% left), and its week rolls on its own in 10h"},
		// The Fable week is its own meter: it never stands in for the 7d.
		{"claude unread week", accounts.ProviderClaude, []accounts.UsageWindow{fiveHour, fable}, "its weekly meter has not been read"},
		{"codex spent", accounts.ProviderCodex, []accounts.UsageWindow{week("secondary", 100, 55*time.Hour)}, ""},
		{"codex half", accounts.ProviderCodex, []accounts.UsageWindow{week("secondary", 40, 55*time.Hour)}, "its week is 40% used (60% left)"},
		{"codex unread", accounts.ProviderCodex, nil, "its weekly meter has not been read"},
		// A usage-based seat's monthly spend cap is no week (§42), however
		// spent: a reset credit cannot lift it.
		{"codex spend seat", accounts.ProviderCodex, []accounts.UsageWindow{
			{Name: accounts.CodexSpendWindowName, UsedPercent: 95, LimitWindowSeconds: 30 * 86400, ResetAfterSeconds: 20 * 86400},
			{Name: accounts.CodexSpendReachedWindowName, UsedPercent: 100}}, "its weekly meter has not been read"},
	} {
		if got := strings.Join(resetWasteReasons(tc.provider, tc.windows), ", and "); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A reset its week does not need yet asks y/N, and nothing is sent until the
// answer is y. Without a terminal it refuses; --yes answers it. A dry run
// never asks. A spent week (the fixture's 95%) just resets, which the other
// claim tests cover.
func TestProviderResetAsksOnlyWhenPartlyWasted(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	t.Run("claude", func(t *testing.T) {
		statuses := claudeResetStatuses()
		statuses[0].Windows[1].UsedPercent = 54
		daemon := &resetDaemonFake{t: t, statuses: statuses, preview: claimablePreview(), claim: claimedResponse()}
		store := resetMachine(t, daemon)
		const why = "held (local): its week is 54% used (46% left)"
		for _, spelling := range [][]string{{"claude", "reset", "held"}, {"reset", "claude", "held"}} {
			if got, err := runReset(t, store, devNull, spelling...); err == nil ||
				err.Error() != "held (local): not reset: its week is 54% used (46% left); re-run with --yes to reset it anyway" {
				t.Fatalf("sr %v without a terminal: %v\n%s", spelling, err, got)
			}
		}
		got, err := runReset(t, store, strings.NewReader("n\n"), "claude", "reset", "held")
		if err == nil || err.Error() != "aborted; nothing was reset" || !strings.Contains(got, why+". Reset it now? [y/N]: ") {
			t.Fatalf("answered n: %v\n%s", err, got)
		}
		if n := len(daemon.claudeRequests()); n != 0 {
			t.Fatalf("%d requests before a yes", n)
		}
		if got, err := runReset(t, store, strings.NewReader("y\n"), "claude", "reset", "held"); err != nil || !strings.HasSuffix(strings.TrimSpace(got), claimedLine("local")) {
			t.Fatalf("answered y: %v\n%s", err, got)
		}
		if got, err := runReset(t, store, devNull, "claude", "reset", "held", "--yes"); err != nil || strings.TrimSpace(got) != claimedLine("local") {
			t.Fatalf("--yes: %v\n%s", err, got)
		}
		if got, err := runReset(t, store, devNull, "claude", "reset", "held", "--dry-run"); err != nil || strings.Contains(got, "[y/N]") {
			t.Fatalf("dry run: %v\n%s", err, got)
		}
		requests := daemon.claudeRequests()
		if len(requests) != 3 || *requests[0].DryRun || *requests[1].DryRun || !*requests[2].DryRun {
			t.Fatalf("requests = %+v; want two claims, then one dry run", requests)
		}

		statuses[0].Windows[1].UsedPercent, statuses[0].Windows[1].ResetAfterSeconds = 100, 10*3600
		daemon.mu.Lock()
		daemon.statuses = statuses
		daemon.mu.Unlock()
		if got, err := runReset(t, store, devNull, "claude", "reset", "held"); err == nil ||
			!strings.Contains(err.Error(), "held (local): not reset: its week rolls on its own in ") {
			t.Fatalf("rolls within a day: %v\n%s", err, got)
		}
	})
	t.Run("codex", func(t *testing.T) {
		statuses := []proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "codex@example.com", Email: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
			Windows: []accounts.UsageWindow{{Name: "secondary", UsedPercent: 40, LimitWindowSeconds: 604800, ResetAfterSeconds: 200000}}}}
		daemon := &resetDaemonFake{t: t, statuses: statuses,
			codexRedeem: `{"reset":1,"results":[{"email":"codex@example.com","eligible":true,"reset":true,"early_use":true}]}`}
		store := resetMachine(t, daemon)
		if got, err := runReset(t, store, devNull, "codex", "reset", "codex@example.com"); err == nil ||
			err.Error() != "codex@example.com (local): not reset: its week is 40% used (60% left); re-run with --yes to reset it anyway" {
			t.Fatalf("without a terminal: %v\n%s", err, got)
		}
		daemon.mu.Lock()
		before := len(daemon.codexQueries)
		daemon.mu.Unlock()
		if before != 0 {
			t.Fatalf("%d redeems before a yes", before)
		}
		if got, err := runReset(t, store, strings.NewReader("y\n"), "codex", "reset", "codex@example.com"); err != nil || !strings.Contains(got, "reset credit redeemed") {
			t.Fatalf("answered y: %v\n%s", err, got)
		}
	})
}

// --dry-run is a testing flag (the owner, 2026-10-01): no help or usage text
// for a reset verb names it. Only the unrelated attest-legacy and account
// import commands keep theirs.
func TestResetHelpNeverNamesDryRun(t *testing.T) {
	ownHome(t)
	var resetHelp bytes.Buffer
	if err := (srRunner{out: &resetHelp, errOut: &resetHelp}).reset(t.Context(), []string{"-h"}, srServerConfig{}); err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{
		"sr help":            visibleUsageText("sr"),
		"srHelp":             srHelp,
		"sr claude help":     srClaudeHelp,
		"sr reset -h":        resetHelp.String(),
		"sr claude reset -h": providerResetUsage(accounts.ProviderClaude),
		"sr codex reset -h":  providerResetUsage(accounts.ProviderCodex),
		"sr codex usage":     codexAccountUsage("sr"),
	}
	boxesHere(t, config.Box{Name: "home", Address: "https://box.example.com", AdminToken: "t"})
	texts["sr claude reset -h, with a box"] = providerResetUsage(accounts.ProviderClaude)
	for name, text := range texts {
		for _, line := range strings.Split(text, "\n") {
			for _, part := range strings.Split(line, ", ") {
				if strings.Contains(part, "dry-run") && !strings.Contains(part, "attest-legacy") && !strings.Contains(part, "account import") {
					t.Errorf("%s names --dry-run: %q", name, strings.TrimSpace(part))
				}
			}
		}
	}
	help := visibleUsageText("sr")
	for _, want := range []string{"sr claude reset <name|email>", "sr reset claude <name|email>", "sr codex reset <name|email>", "sr reset codex <name|email>"} {
		if !strings.Contains(help, want) {
			t.Errorf("sr help is missing %q", want)
		}
	}
}

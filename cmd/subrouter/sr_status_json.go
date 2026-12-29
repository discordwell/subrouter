package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// srStatusOptions carries the arguments `sr status` accepts.
type srStatusOptions struct {
	json bool
	// account asks for the page of one account, or of a chat by its id.
	account string
	// why asks for every account in the router's order, with a sentence each.
	why bool
}

// Account states in `sr status --json`. A Claude or Codex account's state and
// the Status cell of the table come from one function (usageRowStatus), so the
// two cannot disagree. The other providers' states are read off their State
// cell.
const (
	srStatusStateError     = "error"
	srStatusStateCooked    = "cooked"
	srStatusStateTemp      = "temp"
	srStatusStateActive    = "active"
	srStatusStateRec       = "rec"
	srStatusStateProtected = "protected"
	// srStatusStateReady is an account the text table shows with no state
	// marker: usable, not recommended, not protected.
	srStatusStateReady     = "ready"
	srStatusStateThrottled = "throttled"
)

const srStatusJSONSchemaVersion = 1

type srStatusJSON struct {
	SchemaVersion int    `json:"schema_version"`
	GeneratedAt   string `json:"generated_at"`
	// Server is the configured server name that answered, or null when the
	// status came from local state or the hosted service.
	Server    *string                          `json:"server"`
	Providers map[string]*srStatusProviderJSON `json:"providers"`
	// Boxes are the other machines that this one's daemon uses. Their accounts
	// are not in here.
	Boxes []srStatusBoxJSON `json:"boxes,omitempty"`
}

type srStatusBoxJSON struct {
	Name          string    `json:"name"`
	LastAnswerAt  time.Time `json:"last_answer_at,omitzero"`
	NoAnswerSince time.Time `json:"no_answer_since,omitzero"`
	Error         string    `json:"error,omitempty"`
}

type srStatusProviderJSON struct {
	Accounts []srStatusAccountJSON `json:"accounts"`
	Summary  srStatusSummaryJSON   `json:"summary"`
}

type srStatusAccountJSON struct {
	ID             string   `json:"id"`
	Label          string   `json:"label"`
	Provider       string   `json:"provider"`
	Plan           *string  `json:"plan"`
	State          string   `json:"state"`
	SessionLeftPct *float64 `json:"session_left_pct"`
	SessionResetAt *string  `json:"session_reset_at"`
	WeeklyLeftPct  *float64 `json:"weekly_left_pct"`
	WeeklyResetAt  *string  `json:"weekly_reset_at"`
	// ExtraUsageUSD is the Claude extra-usage money still available: the
	// prepaid credit balance when known, else the monthly limit minus spend.
	ExtraUsageUSD *float64 `json:"extra_usage_usd"`
	// CostTier is the server's Claude cost tier ("plan", "api-credits",
	// "extra-usage"), omitted for other providers and older servers.
	CostTier *string `json:"cost_tier,omitempty"`
	// CreditsExhaustedUntil is when a Claude API key held out for a spent
	// credit balance will be probed again.
	CreditsExhaustedUntil *string `json:"credits_exhausted_until,omitempty"`
	// Serving is the daemon's word on whether it serves this machine's Codex
	// record, and NotServingReason why not: "personal-login", "legacy" or
	// "shares-personal-login". Both are omitted for every other row and under a
	// daemon that does not say; the reason is omitted while the record serves.
	// Additive: schema_version stays 1.
	Serving          *bool  `json:"serving,omitempty"`
	NotServingReason string `json:"not_serving_reason,omitempty"`
	// TakesChats is whether the router puts new chats on it, and Why says why, or
	// why not. Chats run there now, of the Most it takes. All are omitted when the
	// daemon does not say.
	TakesChats *bool  `json:"takes_chats,omitempty"`
	Why        string `json:"why,omitempty"`
	Chats      *int   `json:"chats,omitempty"`
	Most       *int   `json:"most,omitempty"`
	// Pace is in weeks of the provider's standard plan.
	Pace  *proxy.AccountPace `json:"pace,omitempty"`
	First *proxy.First       `json:"first,omitempty"`
	// ResetUsableNow is whether its saved reset could be claimed by hand now,
	// omitted when there is none or nobody can say.
	ResetUsableNow    *bool  `json:"reset_usable_now,omitempty"`
	ResetNotUsableWhy string `json:"reset_not_usable_why,omitempty"`
	// The page of one account alone has these: the machine that has it, its saved resets, the last decision on using one, and
	// what it spent.
	On         string                   `json:"on,omitempty"`
	Resets     []accounts.HeldReset     `json:"resets,omitempty"`
	LastClaim  *proxy.AutoResetDecision `json:"last_claim,omitempty"`
	Tokenomics proxy.AccountTokenomics  `json:"tokenomics,omitempty"`
}

type srStatusSummaryJSON struct {
	// Usable counts accounts that are not cooked, temp, or error, the same
	// test the text table's State column supports, and leaves out a Codex
	// record the serving daemon refuses (serving false).
	Usable int `json:"usable"`
	Total  int `json:"total"`
	// WeeklyLeftSumPct adds weekly_left_pct over usable accounts; 100 is one
	// full account-week.
	WeeklyLeftSumPct float64 `json:"weekly_left_sum_pct"`
}

func (r srRunner) parseStatusArgs(args []string) (srStatusOptions, error) {
	command := r.programOrSubrouter() + " status"
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	why := flags.Bool("why", false, "show every account in the router's order, and why it takes new chats or not")
	own := flags.Bool("chat", false, "show the chat that runs this command: its account, since when, and why")
	names, err := parseFlagsAnywhere(flags, args)
	if err == nil && *own {
		var id string
		id, err = ownChat()
		names = append(names, id)
	}
	if err != nil {
		return srStatusOptions{}, askedWrongly(err)
	}
	opts := srStatusOptions{json: *jsonOutput, why: *why}
	if len(names) > 0 {
		opts.account = names[0]
	}
	if len(names) > 1 || opts.account != "" && opts.why {
		return srStatusOptions{}, askedWrongly(fmt.Errorf("usage: %s [<account>|<chat id>|--chat|--why] [--json]", command))
	}
	return opts, nil
}

// srStatusAccountState maps a row to one JSON state. The State cell can show
// several markers at once ("active, cooked"); the most limiting one wins, so
// error > cooked > temp > active > rec > ready.
func srStatusAccountState(row srUsageRow) string {
	if usesUsageTable(row) {
		state, _ := usageRowStatus(row)
		return state
	}
	markers := map[string]bool{}
	for _, part := range strings.Split(usageGridState(row), ",") {
		for _, word := range strings.Fields(part) {
			markers[word] = true
		}
	}
	switch {
	case markers["error"] || srStatusProviderHealthFailed(row):
		return srStatusStateError
	case markers["cooked"] || markers["exhausted"]:
		return srStatusStateCooked
	case markers["temp"]:
		return srStatusStateTemp
	case markers["active"]:
		return srStatusStateActive
	case markers["rec"]:
		return srStatusStateRec
	case markers["throttled"]:
		return srStatusStateThrottled
	default:
		return srStatusStateReady
	}
}

// srStatusProviderHealthFailed reports a key validation failure that the
// State column prints as the raw health text ("bad key", "auth error") and
// colors red.
func srStatusProviderHealthFailed(row srUsageRow) bool {
	switch row.providerHealth {
	case "", "auth ok", "ok", "not checked", "stored":
		return false
	default:
		return true
	}
}

func srStatusUsableState(state string) bool {
	switch state {
	case srStatusStateCooked, srStatusStateTemp, srStatusStateError:
		return false
	default:
		return true
	}
}

// srStatusQuotaWindows picks the windows behind the Session/5h and
// Weekly/7d columns of the text table.
func srStatusQuotaWindows(row srUsageRow) (session, weekly *accounts.UsageWindow) {
	sessionMatch := accountWideWindow(isShortQuotaWindow)
	weeklyMatch := accountWideWindow(isLongQuotaWindow)
	if usageProvider(row) == accounts.ProviderClaude {
		sessionMatch = isClaudeSessionWindow
		weeklyMatch = isClaudeWeeklyWindow
	}
	for i := range row.windows {
		if session == nil && sessionMatch(row.windows[i]) {
			session = &row.windows[i]
		}
		if weekly == nil && weeklyMatch(row.windows[i]) {
			weekly = &row.windows[i]
		}
	}
	return session, weekly
}

func srStatusLeftPct(window *accounts.UsageWindow) *float64 {
	if window == nil {
		return nil
	}
	left := roundHundredths(100 - clampUsagePercent(window.UsedPercent))
	return &left
}

// srStatusResetAt returns the window's reset as RFC3339 UTC. Rows are
// re-anchored to now when fetched, so a window without an absolute reset
// time resets ResetAfterSeconds after now.
func srStatusResetAt(window *accounts.UsageWindow, now time.Time) *string {
	if window == nil {
		return nil
	}
	reset := window.ResetTime(now)
	if reset.IsZero() {
		return nil
	}
	text := reset.UTC().Truncate(time.Second).Format(time.RFC3339)
	return &text
}

func srStatusExtraUsageUSD(row srUsageRow) *float64 {
	if usageProvider(row) != accounts.ProviderClaude {
		return nil
	}
	extra := claudeExtraUsageForRow(row)
	if extra == nil {
		return nil
	}
	if extra.CreditsBalance != nil {
		usd := roundHundredths(*extra.CreditsBalance / 100)
		return &usd
	}
	if !extra.IsEnabled {
		return nil
	}
	remaining, ok := extra.Remaining()
	if !ok {
		return nil
	}
	usd := roundHundredths(remaining / 100)
	return &usd
}

func srStatusPlan(row srUsageRow) *string {
	plan := strings.TrimSpace(usageGridPlan(row))
	if plan == "" || strings.EqualFold(plan, "unknown") {
		return nil
	}
	return &plan
}

func roundHundredths(value float64) float64 {
	return math.Round(value*100) / 100
}

func srStatusAccountFromRow(row srUsageRow, now time.Time) srStatusAccountJSON {
	id := strings.TrimSpace(row.accountID)
	if id == "" {
		id = row.email
	}
	session, weekly := srStatusQuotaWindows(row)
	var costTier, creditsExhaustedUntil *string
	if row.costTier != "" {
		tier := row.costTier
		costTier = &tier
	}
	if !row.creditsExhaustedUntil.IsZero() {
		until := row.creditsExhaustedUntil.UTC().Format(time.RFC3339)
		creditsExhaustedUntil = &until
	}
	out := srStatusAccountJSON{
		ID:             id,
		Label:          displayUsageAccountName(row),
		Provider:       string(usageProvider(row)),
		Plan:           srStatusPlan(row),
		State:          srStatusAccountState(row),
		SessionLeftPct: srStatusLeftPct(session),
		SessionResetAt: srStatusResetAt(session, now),
		WeeklyLeftPct:  srStatusLeftPct(weekly),
		WeeklyResetAt:  srStatusResetAt(weekly, now),
		ExtraUsageUSD:  srStatusExtraUsageUSD(row),

		CostTier:              costTier,
		CreditsExhaustedUntil: creditsExhaustedUntil,
		Serving:               row.serving,
		NotServingReason:      string(row.servingRefusal),
	}
	if told := row.budget; told != nil {
		out.TakesChats, out.Why, out.Chats, out.Most, out.Pace = &told.TakesChats, told.Why, &told.Sessions, &told.Most, told.Pace
		out.First = told.First
	}
	if usable, why, known := resetUsableNow(row); known {
		if out.ResetUsableNow = &usable; !usable {
			out.ResetNotUsableWhy = why
		}
	}
	return out
}

// buildSRStatusJSON groups rows by provider in their display order.
func buildSRStatusJSON(rows []srUsageRow, server string, now time.Time, boxes []boxRead) srStatusJSON {
	result := srStatusJSON{
		SchemaVersion: srStatusJSONSchemaVersion,
		GeneratedAt:   now.UTC().Truncate(time.Second).Format(time.RFC3339),
		Providers:     map[string]*srStatusProviderJSON{},
	}
	if server != "" {
		result.Server = &server
	}
	for _, box := range boxes {
		result.Boxes = append(result.Boxes, srStatusBoxJSON{box.name, box.asOf, box.failing, box.reason})
	}
	for _, row := range rows {
		account := srStatusAccountFromRow(row, now)
		provider := result.Providers[account.Provider]
		if provider == nil {
			provider = &srStatusProviderJSON{Accounts: []srStatusAccountJSON{}}
			result.Providers[account.Provider] = provider
		}
		provider.Accounts = append(provider.Accounts, account)
		provider.Summary.Total++
		if !srStatusUsableState(account.State) || (account.Serving != nil && !*account.Serving) {
			continue
		}
		provider.Summary.Usable++
		if account.WeeklyLeftPct != nil {
			provider.Summary.WeeklyLeftSumPct = roundHundredths(provider.Summary.WeeklyLeftSumPct + *account.WeeklyLeftPct)
		}
	}
	return result
}

func writeSRStatusJSON(out io.Writer, rows []srUsageRow, server string, now time.Time, boxes ...boxRead) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(buildSRStatusJSON(rows, server, now, boxes))
}

// serverStatusJSONFor is the --json form of serverStatusFor. It skips the
// text-only trailing sections and refuses servers that predate usage-status,
// whose fallback is an opaque text body.
func (r srRunner) serverStatusJSONFor(ctx context.Context, server srServerConfig) error {
	usage, available, err := r.fetchServerUsageStatuses(ctx, server)
	if err != nil {
		return err
	}
	if !available {
		return fmt.Errorf("server %s does not serve /_subrouter/usage-status, so %s status --json has no data; upgrade the server", server.Name, r.programOrSubrouter())
	}
	rows := usageRowsFromServerUsageStatuses(usage)
	return writeSRStatusJSON(r.out, rows, server.Name, time.Now())
}

// cloudStatusJSON is the --json form of cloudStatus for hosted credential
// storage. Team storage without a hosted tenant exposes only an account
// list, with no usage to report.
func (r srRunner) cloudStatusJSON(ctx context.Context) error {
	config, _, client, err := loadCloudClient(true)
	if err != nil {
		return err
	}
	if !config.TeamModeReady() && !config.HostedReady() {
		return fmt.Errorf("credential storage is %s; run 'sr login' to use hosted cmux", config.EffectiveCredentialSource())
	}
	if !config.HostedTenantReady() {
		return fmt.Errorf("%s status --json needs usage data, which this credential storage does not provide; use %s status", r.programOrSubrouter(), r.programOrSubrouter())
	}
	statuses, err := client.UsageStatuses(ctx)
	if err != nil {
		return err
	}
	return writeSRStatusJSON(r.out, usageRowsFromHostedStatuses(statuses), "", time.Now())
}

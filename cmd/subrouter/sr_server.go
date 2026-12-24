package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
	"golang.org/x/term"
)

func (r srRunner) programOrSubrouter() string {
	if strings.TrimSpace(r.program) != "" {
		return r.program
	}
	return "subrouter"
}

func (r srRunner) serverStatusFor(ctx context.Context, server srServerConfig) error {
	usage, available, err := r.fetchServerUsageStatuses(ctx, server)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The trailing sections are independent server reads. Start them now so
	// they overlap the Claude balance enrichment and the table instead of
	// adding one round trip each after it prints. Not before the usage read
	// (upstream #462 started them first): a refused status then sends
	// nothing more.
	sections := r.startServerStatusSections(ctx, server, serverStatusSections...)
	if available {
		rows := usageRowsFromServerUsageStatuses(usage, server.Name)
		fmt.Fprintln(r.out, r.serverHeading(server))
		if len(rows) == 0 {
			fmt.Fprintln(r.out, r.noAccountsConfigured())
		} else {
			displayUsageRowsPerGroup(r.out, r.programOrSubrouter(), rows)
			printRowNotes(r.out, r.programOrSubrouter(), rows)
		}
		printAccountCountSummary(r.out, rows)
		printKimiCLIOnlyStatusHint(r.out, rows)
		for _, section := range sections {
			<-section.done
			_, _ = r.out.Write(section.out.Bytes())
		}
		return nil
	}
	res, err := r.fetchServerAccountsResponse(ctx, server)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("server status failed: %s", res.Status)
	}
	_, err = io.Copy(r.out, res.Body)
	if err == nil {
		fmt.Fprintln(r.out)
		// Older daemons may fall back to the accounts endpoint. Keep the
		// sections visible even when usage rows are unavailable.
		for _, section := range sections {
			if section == nil {
				continue
			}
			<-section.done
			_, _ = r.out.Write(section.out.Bytes())
		}
	}
	return err
}

// serverStatusSection is one best-effort status block rendered into its own
// buffer so blocks can be fetched concurrently and printed in order.
type serverStatusSection struct {
	out  bytes.Buffer
	done chan struct{}
}

func (r srRunner) startServerStatusSections(ctx context.Context, server srServerConfig, printers ...func(srRunner, context.Context, srServerConfig)) []*serverStatusSection {
	sections := make([]*serverStatusSection, len(printers))
	for i, printSection := range printers {
		section := &serverStatusSection{done: make(chan struct{})}
		sections[i] = section
		sectionRunner := r
		sectionRunner.out = &section.out
		go func() {
			defer close(section.done)
			printSection(sectionRunner, ctx, server)
		}()
	}
	return sections
}

func (r srRunner) listServerAccounts(ctx context.Context, server srServerConfig, args []string) error {
	showIDs, err := r.accountListIDs(args)
	if err != nil {
		return err
	}
	remoteAccounts, err := r.fetchServerAccounts(ctx, server)
	if err != nil {
		return err
	}
	fmt.Fprintln(r.out, r.serverHeading(server))
	if len(remoteAccounts) == 0 {
		fmt.Fprintln(r.out, "No accounts configured on server.")
		return nil
	}
	duplicateNames := map[string]int{}
	for _, account := range remoteAccounts {
		duplicateNames[remoteAccountNameKey(account)]++
	}
	needsIDsHint := false
	fmt.Fprintln(r.out)
	for _, account := range remoteAccounts {
		name := displayAccountName(remoteAccountDisplayName(account.ID, account.Label, account.Email, account.AuthMode))
		if showIDs && account.ID != "" && account.ID != name {
			name += " [" + account.ID + "]"
		}
		if duplicateNames[remoteAccountNameKey(account)] > 1 && !showIDs {
			needsIDsHint = true
		}
		provider := string(account.Provider)
		if provider == "" {
			provider = string(accounts.ProviderCodex)
		}
		fmt.Fprintf(r.out, "  %s  %s/%s\n", name, provider, account.AuthMode)
	}
	if needsIDsHint {
		fmt.Fprintf(r.out, "Some accounts share a display name. Use `%s list --ids` to select one.\n", r.programOrSubrouter())
	}
	return nil
}

func (r srRunner) addKeyToServer(ctx context.Context, server srServerConfig, args []string) error {
	command := r.programOrSubrouter() + " add-key"
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	providerRaw := flags.String("provider", string(accounts.ProviderCodex), "API-key provider: "+proxy.APIKeyProviderList())
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	provider, err := parseAPIKeyProvider(*providerRaw)
	if err != nil {
		return err
	}
	reader := bufio.NewReader(r.in)
	label, err := promptLine(r.out, reader, "Label (e.g. work, personal): ")
	if err != nil {
		return err
	}
	keyPrompt := "API key"
	if provider == accounts.ProviderCodex {
		keyPrompt = "API key (sk-...)"
	}
	key, err := promptSecret(
		r.out,
		reader,
		r.in,
		keyPrompt+": ",
	)
	if err != nil {
		return err
	}
	label = strings.TrimSpace(label)
	key = strings.TrimSpace(key)
	if label == "" {
		return fmt.Errorf("label is required")
	}
	if key == "" {
		return fmt.Errorf("API key is required")
	}
	if provider == accounts.ProviderCodex && !strings.HasPrefix(key, "sk-") {
		return fmt.Errorf("invalid API key format, expected sk-...")
	}
	emailPrefix := "apikey:"
	if provider != accounts.ProviderCodex {
		emailPrefix = string(provider) + ":"
	}
	account := accounts.StoredCodexAccount{
		Email:    emailPrefix + label,
		Provider: provider,
		AddedAt:  time.Now().UTC().Format(time.RFC3339),
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: key,
		},
	}
	if err := r.uploadServerAccount(ctx, server, account); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Added server API-key account %s to %s\n", account.APIKeyLabel(), server.Name)
	return nil
}

func parseAPIKeyProvider(value string) (accounts.Provider, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch normalized {
	case "", string(accounts.ProviderCodex), "openai":
		return accounts.ProviderCodex, nil
	case string(accounts.ProviderClaude), "anthropic":
		return accounts.ProviderClaude, nil
	default:
		if provider, ok := proxy.APIKeyProviderForName(normalized); ok {
			return proxy.APIKeyAccountProvider(provider), nil
		}
		if proxy.ValidDeclaredProviderName(normalized) {
			return accounts.Provider(normalized), nil
		}
		return "", fmt.Errorf("unsupported API-key provider %q, expected %s", value, proxy.APIKeyProviderList())
	}
}

func (r srRunner) pickRemoteAccount(ctx context.Context, server srServerConfig) error {
	usage, available, err := r.fetchServerUsageStatuses(ctx, server)
	if err != nil {
		return err
	}
	if !available {
		return fmt.Errorf("server %s does not support remote pick; upgrade the server so /_subrouter/usage-status is available", server.Name)
	}
	rows := usageRowsFromServerUsageStatuses(usage)
	if len(rows) == 0 {
		return fmt.Errorf("no Codex accounts configured on server %s", server.Name)
	}
	target := recommendedUsableUsageRow(rows)
	if target == nil {
		displayUsageRows(r.out, r.programOrSubrouter(), rows, false)
		return fmt.Errorf("no recommended server account has quota for a new session")
	}
	displayUsageRows(r.out, r.programOrSubrouter(), []srUsageRow{*target}, false)
	fmt.Fprintf(r.out, "Server %s recommended for new sessions: %s\n", server.Name, displayUsageAccountName(*target))
	return nil
}

func (r srRunner) statusOneRemote(ctx context.Context, server srServerConfig, selector string) error {
	usage, available, err := r.fetchServerUsageStatuses(ctx, server)
	if err != nil {
		return err
	}
	if available {
		rows := usageRowsFromServerUsageStatuses(usage, server.Name)
		matches := make([]srUsageRow, 0)
		lower := strings.ToLower(selector)
		for _, row := range rows {
			if strings.Contains(strings.ToLower(row.email), lower) ||
				strings.Contains(strings.ToLower(displayUsageAccountName(row)), lower) {
				matches = append(matches, row)
			}
		}
		if len(matches) == 0 {
			return fmt.Errorf("no server account found for %s", selector)
		}
		fmt.Fprintln(r.out, r.serverHeading(server))
		displayUsageRows(r.out, r.programOrSubrouter(), matches, false)
		return nil
	}
	remoteAccounts, err := r.fetchServerAccounts(ctx, server)
	if err != nil {
		return err
	}
	lower := strings.ToLower(selector)
	matches := make([]remoteServerAccount, 0)
	for _, account := range remoteAccounts {
		if remoteAccountMatches(account, lower) {
			matches = append(matches, account)
		}
	}
	if len(matches) == 0 {
		return fmt.Errorf("no server account found for %s", selector)
	}
	fmt.Fprintln(r.out, r.serverHeading(server))
	for _, account := range matches {
		name := remoteAccountDisplayName(account.ID, account.Label, account.Email, account.AuthMode)
		fmt.Fprintf(r.out, "  %s  %s/%s\n", displayAccountName(name), account.Provider, account.AuthMode)
	}
	return nil
}

func remoteAccountMatches(account remoteServerAccount, lowerSelector string) bool {
	for _, value := range []string{account.ID, account.Email} {
		if strings.Contains(strings.ToLower(value), lowerSelector) {
			return true
		}
	}
	return false
}

type remoteServerAccount struct {
	ID       string            `json:"id"`
	Provider accounts.Provider `json:"provider"`
	AuthMode accounts.AuthMode `json:"auth_mode"`
	Label    string            `json:"label,omitempty"`
	Email    string            `json:"email,omitempty"`
	Source   string            `json:"source"`
}

type remoteServerUsageStatus struct {
	ID                 string                           `json:"id"`
	Provider           accounts.Provider                `json:"provider"`
	Label              string                           `json:"label,omitempty"`
	AuthMode           accounts.AuthMode                `json:"auth_mode"`
	Email              string                           `json:"email,omitempty"`
	Source             string                           `json:"source"`
	AuthChecked        bool                             `json:"auth_checked"`
	AuthValid          bool                             `json:"auth_valid"`
	Refreshed          bool                             `json:"refreshed,omitempty"`
	Error              string                           `json:"error,omitempty"`
	Active             bool                             `json:"active,omitempty"`
	KeyFingerprint     string                           `json:"key_fingerprint,omitempty"`
	AssignedSessions   int                              `json:"assigned_sessions,omitempty"`
	SessionsKnown      bool                             `json:"sessions_known,omitempty"`
	PlanType           string                           `json:"plan_type,omitempty"`
	ProviderHealth     string                           `json:"provider_health,omitempty"`
	ProviderModels     *int                             `json:"provider_models,omitempty"`
	ProviderEndpoints  []string                         `json:"provider_endpoints,omitempty"`
	QuotaStatus        string                           `json:"quota_status,omitempty"`
	UsageThrottled     bool                             `json:"usage_throttled,omitempty"`
	AccountIdentity    string                           `json:"account_identity,omitempty"`
	QuotaUsageKnown    bool                             `json:"quota_usage_known,omitempty"`
	Windows            []accounts.UsageWindow           `json:"windows,omitempty"`
	Credits            *accounts.CreditsInfo            `json:"credits,omitempty"`
	ComplimentaryReset *accounts.ComplimentaryResetInfo `json:"complimentary_reset,omitempty"`
	ExtraUsage         *accounts.ExtraUsageInfo         `json:"extra_usage,omitempty"`
	UsageFetchedAt     time.Time                        `json:"usage_fetched_at,omitzero"`
	// Claude cost tier (see proxy.ClaudeCostOrder); absent on older servers.
	CostTier              string                    `json:"cost_tier,omitempty"`
	CostTierRank          int                       `json:"cost_tier_rank,omitempty"`
	CreditsExhaustedUntil time.Time                 `json:"credits_exhausted_until,omitzero"`
	Credit                *proxy.ClaudeCreditStatus `json:"credit,omitempty"`
	RevokedSince          time.Time                 `json:"revoked_since,omitzero"`
	RevokedKind           string                    `json:"revoked_kind,omitempty"`
	LoginEndsAt           time.Time                 `json:"login_ends_at,omitzero"`
	// SweepCut is the daemon's mark on a row its sweep ran out of time on
	// before measuring it this pass (proxy.AccountUsageStatus.SweepCut): its
	// numbers, if any, are the last good ones. It was missing here, so a
	// strict decode of a full status failed on it and every reader took a cut
	// row for a measured one (PATCHES §47; the wire test pins every field).
	SweepCut bool `json:"sweep_cut,omitempty"`
	// The daemon fields the 2026-11 upstream merge added to
	// proxy.AccountUsageStatus (session activity, upstream's weekly-cooked
	// verdict, the warn-mode reset advice and Codex capacity marks). Decoded so
	// this type takes every field the daemon publishes (the §47 wire test);
	// no table reads them yet.
	ActiveSessions     int                         `json:"active_sessions,omitempty"`
	RecentSessions     int                         `json:"recent_sessions,omitempty"`
	FirstSessionAt     *time.Time                  `json:"first_session_at,omitempty"`
	LastSessionAt      *time.Time                  `json:"last_session_at,omitempty"`
	WeeklyCooked       bool                        `json:"weekly_cooked,omitempty"`
	WeeklyCookedWindow string                      `json:"weekly_cooked_window,omitempty"`
	ResetAdvice        *proxy.ResetCreditAdvice    `json:"reset_advice,omitempty"`
	CapacityMarks      []proxy.AccountCapacityMark `json:"capacity_marks,omitempty"`
	// AutoReset is the daemon's automatic resets for the account (PATCHES
	// §93.3). The page of one account shows the last decision.
	AutoReset *proxy.AutoResetStatus `json:"auto_reset,omitempty"`
	// WouldChoose is the choice a daemon in shadow mode would publish for
	// the account (PATCHES §95.1), decoded for the same wire test; no table
	// reads it yet.
	WouldChoose *selectacct.ResetChoice `json:"would_choose,omitempty"`
	// Normalized is the scheduler's own provider-independent view of this
	// account. Raw Windows carry provider vocabulary that is easy to misread
	// across providers, so consumers deciding capacity should prefer this.
	// Absent from servers older than the patch that publishes it, and absent
	// means unknown — never treat a missing normalized view as "no headroom".
	Normalized *proxy.NormalizedUsage `json:"normalized,omitempty"`
	// Resets is every saved reset the account holds (PATCHES §91.1). The
	// Codex Resets cell shows its soonest read expiry (§91.2).
	Resets []accounts.HeldReset `json:"resets,omitzero"`
	// Burn is the account's burn per meter from its daemon's usage history
	// (PATCHES §92.2). Decoded so this type takes every field the daemon
	// publishes (the §47 wire test); `srq burn` shows it, no table here does.
	Burn proxy.UsageBurn `json:"burn,omitempty"`
	// ResetsFromClaim and NotReadSinceClaim say what the account's last
	// landed claim left unread (PATCHES §102.1). Decoded so this type takes
	// every field the daemon publishes (the §47 wire test).
	ResetsFromClaim   bool     `json:"resets_from_claim,omitempty"`
	NotReadSinceClaim []string `json:"not_read_since_claim,omitempty"`
	// Tokenomics is the account's tokens by kind at API list prices beside
	// its meters' rise (PATCHES §119), as the page of one account shows it.
	Tokenomics proxy.AccountTokenomics `json:"tokenomics,omitempty"`
	// SessionBurn is what a running session spends on the account an hour, and
	// SessionCap the most it takes now (PATCHES §156). ResetNext is whether
	// its next reset is used once its week is spent. Decoded so this
	// type takes every field the daemon publishes (the §47 wire test).
	SessionBurn  float64 `json:"session_burn,omitempty"`
	SessionHours float64 `json:"session_hours,omitempty"`
	SessionCap   int     `json:"session_cap,omitempty"`
	ResetNext    bool    `json:"reset_next,omitempty"`
	// First is the wish of somebody who put the account first.
	First *proxy.First `json:"first,omitempty"`
	// Serving is whether the daemon serves its own Codex record, and
	// NotServingReason why not. Both are absent on every other row and from a
	// daemon that does not say.
	Serving          *bool                        `json:"serving,omitempty"`
	NotServingReason accounts.CodexServingRefusal `json:"not_serving_reason,omitempty"`
	// LoginWorkedAt is read by the daemon alone (proxy.Need). Decoded so this type takes
	// every field that the daemon publishes.
	LoginWorkedAt time.Time `json:"login_worked_at,omitzero"`
	// LoginUnusable is what keeps the login from working. MeasuredWindows is
	// the meters as they were read, sent while a mark of the daemon stands
	// among Windows as a spent one; the table shows these.
	LoginUnusable   string                 `json:"login_unusable,omitempty"`
	MeasuredWindows []accounts.UsageWindow `json:"measured_windows,omitzero"`
}

func (r srRunner) fetchServerAccountsResponse(ctx context.Context, server srServerConfig) (*http.Response, error) {
	return r.doServerAdmin(ctx, server, serverAdminCall{method: http.MethodGet, path: "/_subrouter/accounts", timeout: 15 * time.Second})
}

// remoteAccountDisplayName names a server account for people: the server's
// label (DisplayName) for OAuth, else its email, else its stable ID.
func remoteAccountDisplayName(id, label, email string, mode accounts.AuthMode) string {
	if label = strings.TrimSpace(label); label != "" && label != id && mode == accounts.AuthModeOAuth {
		return label
	}
	if name := accountEmail(id, email); name != "" {
		return name
	}
	return id
}

func remoteAccountNameKey(account remoteServerAccount) string {
	name := remoteAccountDisplayName(account.ID, account.Label, account.Email, account.AuthMode)
	return string(account.Provider) + "\x00" + strings.ToLower(name)
}

func (r srRunner) fetchServerAccounts(ctx context.Context, server srServerConfig) ([]remoteServerAccount, error) {
	res, err := r.fetchServerAccountsResponse(ctx, server)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("server accounts failed: %s", res.Status)
	}
	var out []remoteServerAccount
	err = json.NewDecoder(res.Body).Decode(&out)
	return out, err
}

func (r srRunner) fetchServerUsageStatuses(ctx context.Context, server srServerConfig) ([]remoteServerUsageStatus, bool, error) {
	return r.fetchServerUsageStatusesAt(ctx, server, usageStatusRoute)
}

// usageStatusRoute is a server's usage-status, which sweeps its accounts when
// its last sweep is over 30 s old; usageStatusSnapshotRoute is the last sweep
// as it stands, which asks no provider anything.
const (
	usageStatusRoute         = "/_subrouter/usage-status"
	usageStatusSnapshotRoute = usageStatusRoute + "?snapshot=1"
)

func (r srRunner) fetchServerUsageStatusesAt(ctx context.Context, server srServerConfig, route string) ([]remoteServerUsageStatus, bool, error) {
	res, err := r.doServerAdmin(ctx, server, serverAdminCall{method: http.MethodGet, path: route, timeout: 15 * time.Second})
	if err != nil {
		return nil, false, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		var out []remoteServerUsageStatus
		err := json.NewDecoder(res.Body).Decode(&out)
		return out, true, err
	}
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed {
		return nil, false, nil
	}
	return nil, true, &adminStatusError{lead: "server usage status failed: ", code: res.StatusCode, status: res.Status}
}

// serverStatusSections are the best-effort blocks that a box's status prints after the usage table. A box shows its token usage
// at its private address alone.
var serverStatusSections = []func(srRunner, context.Context, srServerConfig){srRunner.printBedrockStatus, srRunner.printAzureCodexStatus}

// serverUsageDisplayAccount prefers the server's own identity string, then
// the record label of an OAuth account, then the login email, so a usage row
// reads "email [plan]" rather than a stable record ID or codex-owner-<hash>.
// The stable ID stays the row's selector.
func serverUsageDisplayAccount(status remoteServerUsageStatus) string {
	if identity := strings.TrimSpace(status.AccountIdentity); identity != "" {
		return identity
	}
	if status.AuthMode == accounts.AuthModeOAuth {
		if label := strings.TrimSpace(status.Label); label != "" && label != status.ID {
			return label
		}
	}
	if email := strings.TrimSpace(status.Email); email != "" && email != status.ID {
		return email
	}
	return ""
}

func serverUsageThrottleError(message string) bool {
	return saysStatus(message, "429") || strings.Contains(strings.ToLower(message), "too many requests")
}

// unnamedRow is the row of an error that belongs to no account, such as an
// account store that cannot be read.
const unnamedRow = "server"

// usageRowsFromServerUsageStatuses are the rows of a server's accounts. box is its name,
// where this machine's commands know it by one.
func usageRowsFromServerUsageStatuses(statuses []remoteServerUsageStatus, box ...string) []srUsageRow {
	rows := make([]srUsageRow, 0, len(statuses))
	now := time.Now()
	for _, status := range statuses {
		if status.MeasuredWindows != nil {
			status.Windows = status.MeasuredWindows
		}
		// Rows may come from a cached copy; re-anchor resets to now.
		status.Windows = accounts.ResetsAsOf(status.Windows, now)
		accountID := strings.TrimSpace(status.ID)
		if accountID == "" {
			accountID = strings.TrimSpace(status.Email)
		}
		email := accountID
		if email == "" {
			if status.Error == "" {
				continue
			}
			email = unnamedRow
		}
		row := srUsageRow{
			email:                 email,
			accountID:             status.ID,
			loginEmail:            strings.TrimSpace(status.Email),
			displayAccount:        serverUsageDisplayAccount(status),
			active:                status.Active,
			authMode:              status.AuthMode,
			planType:              status.PlanType,
			quotaStatus:           status.QuotaStatus,
			accountIdentity:       status.AccountIdentity,
			quotaUsageKnown:       status.QuotaUsageKnown,
			usageFetchedAt:        status.UsageFetchedAt,
			windows:               status.Windows,
			credits:               status.Credits,
			complimentaryReset:    status.ComplimentaryReset,
			resets:                status.Resets,
			first:                 status.First,
			resetsFromClaim:       status.ResetsFromClaim,
			extraUsage:            status.ExtraUsage,
			costTier:              status.CostTier,
			costTierRank:          status.CostTierRank,
			creditsExhaustedUntil: status.CreditsExhaustedUntil,
			credit:                status.Credit,
			revokedSince:          status.RevokedSince,
			revokedKind:           status.RevokedKind,
			loginEndsAt:           status.LoginEndsAt,
			provider:              status.Provider,
			usageThrottled:        status.UsageThrottled || status.QuotaStatus == "throttled" || serverUsageThrottleError(status.Error),
			providerHealth:        status.ProviderHealth,
			authChecked:           status.AuthChecked,
			authValid:             status.AuthValid,
			providerModels:        -1,
			providerEndpoints:     append([]string(nil), status.ProviderEndpoints...),
			keyFingerprint:        status.KeyFingerprint,
			assignedSessions:      status.AssignedSessions,
			sessionsKnown:         status.SessionsKnown,
			fromServer:            true,
			box:                   cmp.Or(box...),
			serving:               status.Serving,
			servingRefusal:        status.NotServingReason,
			headroom:              leastLeft(status.Windows),
			stale:                 status.SweepCut,
			tokenomics:            status.Tokenomics,
		}
		if status.AutoReset != nil {
			row.lastClaim = status.AutoReset.Last
		}
		if status.Normalized != nil {
			row.verdict, row.headroom = status.Normalized.NewSession, status.Normalized.Headroom
			row.stale = row.stale || !status.Normalized.Fresh
		}
		row.cooked, row.cookedReason = cookedFromWindows(status.Windows)
		row.tempCooked, row.tempCookedReason = tempCookedFromWindows(status.Windows)
		if status.ProviderModels != nil {
			row.providerModels = *status.ProviderModels
		}
		if status.Provider == accounts.ProviderClaude {
			// The profile's name on the server, for the re-add hint; email
			// above prefers the account's address (PATCHES §36).
			row.serverClaudeProfile = strings.TrimSpace(status.ID)
		}
		if status.AuthMode == accounts.AuthModeOAuth && status.Provider == accounts.ProviderGrok && status.AuthChecked {
			row.providerHealth = "auth error"
			if status.AuthValid {
				row.providerHealth = "auth ok"
			}
		}
		if status.AuthMode == accounts.AuthModeAPIKey && row.providerHealth == "" && status.AuthChecked {
			row.providerHealth = "bad key"
			if status.AuthValid {
				row.providerHealth = "auth ok"
			}
		}
		if status.Provider == accounts.ProviderClaude && (row.planType == "" || strings.EqualFold(row.planType, "claude")) {
			row.planType = "unknown"
		}
		switch {
		case row.servingRefusal != "" && status.Error == (&accounts.CodexUnisolatedCredentialError{}).Error():
			// The line under the table says it, with what to do (printRowNotes).
		case status.LoginUnusable != "" && row.servingRefusal == "" && !proxy.SignInHelps(status.Error):
			row.err = errors.New(status.LoginUnusable)
		case status.Error != "":
			row.err = errors.New(status.Error)
		case status.AuthMode == accounts.AuthModeAPIKey && status.QuotaStatus == "exhausted" && status.QuotaUsageKnown:
			row.cooked, row.cookedReason = true, "provider quota exhausted"
		}
		if status.AuthMode == accounts.AuthModeAPIKey && row.planType == "" {
			row.planType = "api key"
		}
		if !status.RevokedSince.IsZero() {
			// The server excludes a revoked credential from routing; the
			// last usage reading it still carries is not capacity.
			row.cooked = true
			row.cookedReason = "OAuth credential " + revokedLabel(row)
		}
		rows = append(rows, row)
	}
	rankUsageRows(rows)
	return rows
}

func accountEmail(id, email string) string {
	if strings.TrimSpace(email) != "" {
		return strings.TrimSpace(email)
	}
	return strings.TrimSpace(id)
}

// codexLoginPin is who a server's Codex login must sign in as: email, or ""
// for whoever signs in. typed says the user named the email (`sr codex add
// <email>`), the one pin a near miss of a login the server holds is asked
// about first.
type codexLoginPin struct {
	email string
	typed bool
}

func (r srRunner) serverLoginOne(ctx context.Context, server srServerConfig, deviceAuth bool, pin codexLoginPin) error {
	expectedEmail := pin.email
	// Fail before opening OAuth when the server cannot securely accept the
	// resulting refresh-token chain. A completed login must never be discarded
	// because an old server only knows the retired SSH upload path.
	if err := r.ensureServerAccountImportAvailable(ctx, server); err != nil {
		return err
	}
	if pin.typed && expectedEmail != "" {
		confirmed, err := r.confirmNearCodexPin(expectedEmail, r.serverCodexLoginEmails(ctx, server), "on server "+server.Name)
		if err != nil {
			return err
		}
		expectedEmail = confirmed
	}
	// The one isolated login, which also serializes concurrent logins: browser
	// OAuth binds a fixed localhost callback port.
	auth, email, err := r.isolatedCodexLogin(ctx, deviceAuth, server.Name)
	if err != nil {
		return err
	}
	if expectedEmail != "" && !r.codexLoginMatchesExpected(auth, email, expectedEmail) {
		return fmt.Errorf("logged in as %s, expected %s; no account was uploaded", email, expectedEmail)
	}
	identifier, err := accounts.CodexOAuthIdentifier(auth)
	if err != nil {
		return err
	}
	account := accounts.StoredCodexAccount{
		Email:                 identifier,
		OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin,
		AddedAt:               time.Now().UTC().Format(time.RFC3339),
		Auth:                  auth,
	}

	held := r.serverHoldsCodexLogin(ctx, server, auth)
	stopProgress := r.startServerUploadProgress(email, server.Name)
	uploadErr := r.postNewCodexLogin(ctx, server, account)
	stopProgress()
	if uploadErr != nil {
		// The new login lived only in loginHome, which the login removed.
		// An upload that was never
		// sent waits on the server's address; any other failure, such as the
		// box refusing the import, on the box.
		until := server.Name + " accepts the import (the error below says why it did not)"
		if notSent, _ := requestDidNothing(uploadErr); notSent {
			until = server.Name + " answers"
		}
		r.printUploadOutcome(false, fmt.Sprintf("Upload of %s to server %s failed. The new login was not kept on this machine: sign in again once %s.", email, server.Name, until))
		return uploadErr
	}
	// The caller closes the report (printCodexAddsDone), once for a sync of
	// several.
	added := newCodexAdded(auth, email, codexAddToServer)
	added.server = server.Name
	added.again = held
	r.printCodexAdded(added)
	return nil
}

// Variables for tests.
var uploadGrace, uploadRetryInterval = 2 * time.Minute, 2 * time.Second

// postNewCodexLogin uploads a new browser login, of which this command holds
// the only copy. While the upload certainly was not sent, such as during a
// restart of the server, it is tried again for as long as that takes
// (uploadGrace). One that may have arrived is not: the import
// spends the login's refresh token (PATCHES §161).
func (r srRunner) postNewCodexLogin(ctx context.Context, server srServerConfig, account accounts.StoredCodexAccount) error {
	deadline := time.Now().Add(uploadGrace)
	for said := false; ; said = true {
		err := r.postServerAccountImport(ctx, server, serverAccountImportRequest{
			Provider: accounts.ProviderCodex,
			Codex:    &account,
		})
		if notSent, _ := requestDidNothing(err); !notSent || !time.Now().Before(deadline) {
			return err
		}
		if !said && r.errOut != nil {
			fmt.Fprintf(r.errOut, "\nThe new login could not be sent yet (%v). It is tried again for up to %s.\n", err, uploadGrace)
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(uploadRetryInterval):
		}
	}
}

// serverHoldsCodexLogin reports whether server already holds the account auth
// signs in as, so the report says "signed in again" as this machine's
// re-login does. The import's reply does not say, so it asks
// the server's account list before the upload, and names the login by the
// server's own import rule (accounts.CodexIdentifierMatchesAuth). A server
// that does not answer holds nothing here.
func (r srRunner) serverHoldsCodexLogin(ctx context.Context, server srServerConfig, auth accounts.CodexAuthFile) bool {
	// Only the report's first line waits on it; the new login waits for the
	// upload below.
	held, ok := r.serverAccountList(ctx, server)
	if !ok {
		return false
	}
	for _, account := range held {
		if account.Provider == accounts.ProviderCodex && account.AuthMode == accounts.AuthModeOAuth &&
			accounts.CodexIdentifierMatchesAuth(account.ID, auth) {
			return true
		}
	}
	return false
}

// serverAccountList is server's account list, or ok false when it does not
// answer within five seconds.
func (r srRunner) serverAccountList(ctx context.Context, server srServerConfig) ([]remoteServerAccount, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := r.fetchServerAccountsResponse(ctx, server)
	if err != nil {
		return nil, false
	}
	defer res.Body.Close()
	var held []remoteServerAccount
	if res.StatusCode < 200 || res.StatusCode >= 300 || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&held) != nil {
		return nil, false
	}
	return held, true
}

// printUploadOutcome reports a credential upload as one line the user can
// read at a glance: a green check on success, a red cross on failure. The
// failure reason itself follows on the error path, so a failed line is never
// the only signal.
func (r srRunner) printUploadOutcome(ok bool, message string) {
	if ok {
		fmt.Fprintln(r.out, uploadOutcomeLine(colorEnabled(r.out), true, message))
		return
	}
	out := r.errOut
	if out == nil {
		out = r.out
	}
	if out == nil {
		return
	}
	fmt.Fprintln(out, uploadOutcomeLine(colorEnabled(out), false, message))
}

func uploadOutcomeLine(colored, ok bool, message string) string {
	if ok {
		return style(colored, ansiGreen, "\u2713 "+message)
	}
	return style(colored, ansiRed, "\u2717 "+message)
}

func (r srRunner) startServerUploadProgress(email, serverName string) func() {
	message := fmt.Sprintf("Uploading %s to server %s...", email, serverName)
	progressOut := r.errOut
	if progressOut == nil {
		progressOut = r.out
	}
	if progressOut == nil {
		return func() {}
	}
	fmt.Fprintln(progressOut, message)
	if !writerIsTerminal(progressOut) {
		return func() {}
	}

	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		frames := []string{"|", "/", "-", "\\"}
		ticker := time.NewTicker(120 * time.Millisecond)
		defer ticker.Stop()
		i := 0
		for {
			select {
			case <-done:
				fmt.Fprint(progressOut, "\r\033[K")
				return
			case <-ticker.C:
				fmt.Fprintf(progressOut, "\r%s %s", frames[i%len(frames)], message)
				i++
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// readerIsTerminal reports whether input comes from a human. A prompt on a pipe
// would block forever, so callers use this to fail with instructions instead.
func readerIsTerminal(rd io.Reader) bool {
	file, ok := rd.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(file.Fd()))
}

func writerIsTerminal(w io.Writer) bool {
	file, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

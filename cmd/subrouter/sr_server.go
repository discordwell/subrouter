package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agy"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/internal/proxy"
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

// What the account commands do at a box that the environment names.

// addCodexToServer signs a Codex account in to a box. The email says who has to sign in: it is looked at before the login, and
// against the login before anything is stored there, so a browser that is signed in as somebody else cannot add itself.
func (r srRunner) addCodexToServer(ctx context.Context, server srServerConfig, args []string) error {
	deviceAuth, expectedEmail, err := r.parseCodexAddArgs(args)
	if err != nil {
		return err
	}
	if err := r.serverLoginOne(ctx, server, deviceAuth, codexLoginPin{email: expectedEmail, typed: true}); err != nil {
		return err
	}
	r.printCodexAddsDone()
	return nil
}

// serverLogin is upstream's word for a Codex add at the box that it names.
func (r srRunner) serverLogin(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return r.usageError("server login")
	}
	server, err := r.resolveServer(args[0])
	if err != nil {
		return err
	}
	return r.addCodexToServer(ctx, server, args[1:])
}

// addToServer is `sr add` at a box: a Codex add, as upstream's is, which takes no word but options.
func (r srRunner) addToServer(ctx context.Context, server srServerConfig, args []string) error {
	for i, word := range args {
		if !strings.HasPrefix(word, "-") && (i == 0 || args[i-1] != "--email") {
			return r.addProvider(ctx, args)
		}
	}
	return r.addCodexToServer(ctx, server, args)
}

func (r srRunner) usageAtServer(ctx context.Context, server srServerConfig, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("remote usage does not accept a day count; use %s box status %s", r.programOrSubrouter(), server.Name)
	}
	return r.serverStatusFor(ctx, server)
}

func (r srRunner) switchAtServer(ctx context.Context, server srServerConfig, args []string) error {
	selector, _, err := parseSRSwitchArgs(args, srSwitchOptions{})
	if err != nil {
		return err
	}
	if selector == "" {
		return r.serverStatusFor(ctx, server)
	}
	return r.unsupportedRemoteCommand("switch", server, "remote servers select accounts per session; use SUBROUTER_CODEX_ACCOUNT_ID for a one-off forced account")
}

// removeFromServer removes the box's Codex account of that whole name, by the one DELETE that the account-import token may send.
func (r srRunner) removeFromServer(ctx context.Context, server srServerConfig, args []string) error {
	name, err := r.removeTarget(args)
	if err != nil {
		return err
	}
	return r.deleteServerAccount(ctx, server, name, accounts.ProviderCodex)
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
	provider, label, key, err := r.askForAPIKey(args)
	if err != nil {
		return err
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

// parseAPIKeyProvider takes a name that this build does not know too, since a daemon can have been told of it (--openai-compatible).
// One that looks like a known one and a slip is taken only when the person says that it is new: its key would never be used.
func parseAPIKeyProvider(value string, isNew bool) (accounts.Provider, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch normalized {
	case "", string(accounts.ProviderCodex), "openai":
		return accounts.ProviderCodex, nil
	case string(accounts.ProviderClaude), "anthropic":
		return accounts.ProviderClaude, nil
	default:
		if owner, _, ok := providers.Find(normalized); ok {
			return owner.Name, nil
		}
		if meant, near := providerNearMiss(normalized); near && !isNew {
			return "", fmt.Errorf("there is no provider %q: did you mean %s? For one that you have declared under this name yourself, add --new", value, meant)
		}
		if providers.MayDeclare(normalized) {
			return accounts.Provider(normalized), nil
		}
		return "", fmt.Errorf("unsupported API-key provider %q, expected %s", value, proxy.APIKeyProviderList())
	}
}

// providerNearMiss is the known provider that a name is one sign at its end, or one letter, away from.
func providerNearMiss(name string) (string, bool) {
	known := []string{"codex", "openai", "claude", "anthropic"}
	for _, p := range providers.All() {
		known = append(append(known, string(p.Name)), p.Also...)
		for _, door := range p.Doors {
			known = append(append(known, door.Path), door.Also...)
		}
	}
	bare := strings.TrimRightFunc(name, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) })
	if bare != name && slices.Contains(known, bare) {
		return bare, true
	}
	closest := closestNames(name, known, func(distance, letters int) bool { return distance == 1 && letters > 3 })
	if len(closest) == 0 {
		return "", false
	}
	return closest[0], true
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

// statusShared shows the accounts of a tenant's place on a shared server: no daemon here knows them.
func (r srRunner) statusShared(ctx context.Context, server srServerConfig, opts srStatusOptions) error {
	switch {
	case opts.why || chatIDPattern.MatchString(opts.account):
		return fmt.Errorf("%s says neither why an account takes chats nor where a chat is: only whoever runs it can ask that there", server.Name)
	case opts.account != "" && !opts.json:
		return r.statusOneRemote(ctx, server, opts.account)
	}
	usage, available, err := r.fetchServerUsageStatuses(ctx, server)
	if err != nil {
		return err
	}
	if !available {
		return r.listServerAccounts(ctx, server, nil)
	}
	rows := usageRowsFromServerUsageStatuses(usage, server.Name)
	if opts.json {
		rows = slices.DeleteFunc(rows, func(row srUsageRow) bool {
			return !strings.Contains(strings.ToLower(row.email), strings.ToLower(opts.account))
		})
		return writeSRStatusJSON(r.out, rows, time.Now(), nil, "", agy.Usage{})
	}
	fmt.Fprintln(r.out, r.serverHeading(server))
	if len(rows) == 0 {
		fmt.Fprintf(r.out, "No accounts at your place there. To add one: %s add\n", r.programOrSubrouter())
		return nil
	}
	displayUsageRows(r.out, r.programOrSubrouter(), rows, false)
	printRowNotes(r.out, r.programOrSubrouter(), rows)
	printAccountCountSummary(r.out, rows)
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
	matches := make([]proxy.AccountStatus, 0)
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

func remoteAccountMatches(account proxy.AccountStatus, lowerSelector string) bool {
	for _, value := range []string{account.ID, account.Email} {
		if strings.Contains(strings.ToLower(value), lowerSelector) {
			return true
		}
	}
	return false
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

func remoteAccountNameKey(account proxy.AccountStatus) string {
	name := remoteAccountDisplayName(account.ID, account.Label, account.Email, account.AuthMode)
	return string(account.Provider) + "\x00" + strings.ToLower(name)
}

func (r srRunner) fetchServerAccounts(ctx context.Context, server srServerConfig) (out []proxy.AccountStatus, err error) {
	return out, r.readServer(ctx, server, "/_subrouter/accounts", &out)
}

// readServer reads one page of a server into page.
func (r srRunner) readServer(ctx context.Context, server srServerConfig, route string, page any) error {
	res, err := r.doServerAdmin(ctx, server, serverAdminCall{method: http.MethodGet, path: route, timeout: 15 * time.Second})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("%s of %s failed: %s", route, cmp.Or(server.Name, redactedServerURL(server.URL)), res.Status)
	}
	return json.NewDecoder(res.Body).Decode(page)
}

func (r srRunner) fetchServerUsageStatuses(ctx context.Context, server srServerConfig) ([]proxy.AccountUsageStatus, bool, error) {
	return r.fetchServerUsageStatusesAt(ctx, server, usageStatusRoute)
}

// usageStatusRoute is a server's usage-status, which sweeps its accounts when
// its last sweep is over 30 s old; usageStatusSnapshotRoute is the last sweep
// as it stands, which asks no provider anything.
const (
	usageStatusRoute         = "/_subrouter/usage-status"
	usageStatusSnapshotRoute = usageStatusRoute + "?snapshot=1"
)

func (r srRunner) fetchServerUsageStatusesAt(ctx context.Context, server srServerConfig, route string) ([]proxy.AccountUsageStatus, bool, error) {
	res, err := r.doServerAdmin(ctx, server, serverAdminCall{method: http.MethodGet, path: route, timeout: 15 * time.Second})
	if err != nil {
		return nil, false, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		var out []proxy.AccountUsageStatus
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
func serverUsageDisplayAccount(status proxy.AccountUsageStatus) string {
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
func usageRowsFromServerUsageStatuses(statuses []proxy.AccountUsageStatus, box ...string) []srUsageRow {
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
			owner:                 status.Owner,
			displayAccount:        serverUsageDisplayAccount(status),
			active:                status.Active,
			authMode:              status.AuthMode,
			planType:              status.PlanType,
			quotaStatus:           status.QuotaStatus,
			accountIdentity:       status.AccountIdentity,
			quotaUsageKnown:       status.QuotaUsageKnown,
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
			assignedSessions:      status.AssignedSessions,
			sessionsKnown:         status.SessionsKnown,
			fromServer:            true,
			box:                   cmp.Or(box...),
			serving:               status.Serving,
			servingRefusal:        status.NotServingReason,
			headroom:              leastLeft(status.Windows),
			stale:                 status.SweepCut,
			readAt:                status.UsageFetchedAt,
			running:               status.ActiveSessions,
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
func (r srRunner) serverAccountList(ctx context.Context, server srServerConfig) ([]proxy.AccountStatus, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := r.fetchServerAccountsResponse(ctx, server)
	if err != nil {
		return nil, false
	}
	defer res.Body.Close()
	var held []proxy.AccountStatus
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

func orPlaceholder(value, placeholder string) string {
	if strings.TrimSpace(value) == "" {
		return placeholder
	}
	return value
}

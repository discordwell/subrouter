package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// claudePickerTier orders the launch picker: accounts that can start a
// session now first, broken ones last.
type claudePickerTier int

const (
	claudePickerUsable claudePickerTier = iota
	claudePickerProtected
	claudePickerExhausted
	claudePickerUnknown
	claudePickerBroken
)

type claudePickerEntry struct {
	account proxy.AccountStatus
	row     srUsageRow
	hasRow  bool
	tier    claudePickerTier
}

type claudeAccountPicker struct {
	provider accounts.Provider
	entries  []claudePickerEntry
	// withUsage is false when the server exposed no usage status; the picker
	// then lists names only and has no recommendation.
	withUsage bool
	// defaultIndex is the entry Enter picks, or -1 when none is healthy.
	defaultIndex int
	// defaultReason explains a default other than "most headroom", such as
	// the account that last ran a resumed session.
	defaultReason string
}

// Claude's prompt cache is scoped to the account and expires after about
// five minutes idle, or an hour with the extended TTL. Going back to the same
// account only saves re-billing the conversation while it is still warm.
const (
	claudePromptCacheTTL         = 5 * time.Minute
	claudePromptCacheExtendedTTL = time.Hour
)

// claudePromptCacheHint says whether resuming on the same account still
// helps, given when the session last ran.
func claudePromptCacheHint(lastActive, now time.Time) string {
	idle := now.Sub(lastActive)
	switch {
	case idle < claudePromptCacheTTL:
		return "prompt cache likely warm"
	case idle < claudePromptCacheExtendedTTL:
		return "prompt cache warm only if the 1h cache TTL was used"
	default:
		return "prompt cache expired, so the account no longer matters for cost"
	}
}

// applyResumeAffinity makes the account that last ran a resumed session the
// Enter default while that is worth anything: the prompt cache may still be
// warm and the account is known healthy. Otherwise the healthiest account
// stays the default and the reason says why.
func (p *claudeAccountPicker) applyResumeAffinity(accountID string, last, now time.Time) {
	if !p.withUsage {
		// Without health data, never make an unknown account the default
		// of a pinned, no-failover launch.
		return
	}
	label, ago := accountID, formatAgo(now.Sub(last))
	at := slices.IndexFunc(p.entries, func(entry claudePickerEntry) bool { return entry.account.ID == accountID })
	if at >= 0 {
		label = p.entries[at].row.displayAccount
	}
	instead := "recommending the healthiest account instead"
	if p.defaultIndex < 0 {
		instead = "and no account has headroom right now"
	}
	switch {
	case now.Sub(last) >= claudePromptCacheExtendedTTL:
		p.defaultReason = fmt.Sprintf("%s last ran this session %s; its prompt cache has expired, so any account costs the same", label, ago)
	case at < 0:
		p.defaultReason = fmt.Sprintf("%s last ran this session (%s) but is no longer in the pool; %s", label, ago, instead)
	case p.entries[at].tier == claudePickerUsable:
		p.defaultIndex = at
		p.defaultReason = fmt.Sprintf("last ran this session, %s; %s", ago, claudePromptCacheHint(last, now))
	default:
		p.defaultReason = fmt.Sprintf("%s last ran this session (%s) but cannot take a new session now; %s", label, ago, instead)
	}
}

// claudePickerUnusableError refuses a broken account; the picker re-prompts.
type claudePickerUnusableError struct{ message string }

func (e *claudePickerUnusableError) Error() string { return e.message }

// claudeRowBroken reports a credential that cannot serve until a human fixes
// it: a dead refresh token (invalid_grant and friends) or Anthropic's
// account_on_hold restriction.
func claudeRowBroken(row srUsageRow) bool {
	return row.err != nil && (authErrorNeedsReadd(row.err) || claudeAccountOnHold(row.err))
}

func claudeAccountOnHold(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "account_on_hold")
}

func claudeRowBrokenReason(row srUsageRow) string {
	if claudeAccountOnHold(row.err) {
		if usageProvider(row) == accounts.ProviderCodex {
			return "restricted by the provider (account_on_hold)"
		}
		return "restricted by Anthropic (account_on_hold)"
	}
	if usageProvider(row) == accounts.ProviderClaude && row.err != nil {
		// The fork's repair hint names the profile and the verb that fits
		// its login (sr claude addr / add <name>, PATCHES §36.2), not the
		// provider-wide `sr add`.
		return "needs re-login (refresh token invalid or expired); " + claudeUsageRowRepair(row)
	}
	return "needs re-login (refresh token invalid or expired); re-add with: " + proxy.CodexRepair("sr", codexRowLoginEmail(row), row.box)
}

func claudePickerTierFor(row srUsageRow, hasRow bool) claudePickerTier {
	switch {
	case !hasRow:
		return claudePickerUnknown
	case claudeRowBroken(row):
		return claudePickerBroken
	case row.err != nil:
		return claudePickerUnknown
	case spentRow(row):
		return claudePickerExhausted
	case len(row.windows) == 0:
		return claudePickerUnknown
	case !takesNewSession(row):
		return claudePickerProtected
	default:
		return claudePickerUsable
	}
}

// claudePickerDisplayName keeps a profile literally named "default" from
// reading as the picker's default choice.
func claudePickerDisplayName(name string) string {
	if strings.EqualFold(strings.TrimSpace(name), "default") {
		return name + " (profile name)"
	}
	return name
}

// newAccountPicker builds the health-ordered launch picker for one
// provider's accounts. Claude and Codex share it.
func newAccountPicker(provider accounts.Provider, eligible []proxy.AccountStatus, statuses []proxy.AccountUsageStatus) claudeAccountPicker {
	picker := claudeAccountPicker{provider: provider, withUsage: len(statuses) > 0, defaultIndex: -1}
	rowsByID := map[string]srUsageRow{}
	for _, row := range usageRowsFromServerUsageStatuses(statuses) {
		if row.provider == provider && row.accountID != "" {
			rowsByID[row.accountID] = row
		}
	}
	for _, account := range eligible {
		row, ok := rowsByID[account.ID]
		if !ok {
			name := strings.TrimSpace(account.Label)
			if name == "" {
				name = account.ID
			}
			row = srUsageRow{email: name, accountID: account.ID, provider: provider, authMode: account.AuthMode}
		}
		label := strings.TrimSpace(account.Label)
		if label == "" {
			label = displayUsageAccountName(row)
		}
		row.displayAccount = claudePickerDisplayName(label)
		picker.entries = append(picker.entries, claudePickerEntry{
			account: account,
			row:     row,
			hasRow:  ok,
			tier:    claudePickerTierFor(row, ok),
		})
	}
	sort.SliceStable(picker.entries, func(i, j int) bool {
		a, b := picker.entries[i], picker.entries[j]
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.tier == claudePickerUsable || a.tier == claudePickerProtected {
			if left, right := a.row.headroom, b.row.headroom; left != right {
				return left > right
			}
		}
		return strings.ToLower(a.account.ID) < strings.ToLower(b.account.ID)
	})
	if picker.withUsage && len(picker.entries) > 0 && picker.entries[0].tier == claudePickerUsable {
		picker.defaultIndex = 0
	}
	return picker
}

func (p claudeAccountPicker) display(out io.Writer, program string) {
	if !p.withUsage {
		for i, entry := range p.entries {
			fmt.Fprintf(out, "  %d) %s\n", i+1, entry.row.displayAccount)
		}
		if p.defaultIndex >= 0 && p.defaultReason != "" {
			fmt.Fprintf(out, "Recommended: %d) %s\n  (%s)\n", p.defaultIndex+1, p.entries[p.defaultIndex].row.displayAccount, p.defaultReason)
		}
		return
	}
	rows := make([]srUsageRow, len(p.entries))
	for i, entry := range p.entries {
		rows[i] = entry.row
	}
	displayUsageRows(out, program, rows, true)
	// The table already prints each error with its fix; name the rows that
	// the picker will refuse.
	var broken []string
	for i, entry := range p.entries {
		if entry.tier == claudePickerBroken {
			broken = append(broken, fmt.Sprintf("%d", i+1))
		}
	}
	if len(broken) > 0 {
		fmt.Fprintf(out, "Unusable, cannot be picked: %s\n", strings.Join(broken, ", "))
	}
	if p.defaultIndex >= 0 {
		fmt.Fprintf(out, "Recommended: %d) %s\n", p.defaultIndex+1, p.entries[p.defaultIndex].row.displayAccount)
	} else if p.withUsage {
		fmt.Fprintln(out, "No account has headroom for a new session right now.")
	}
	if p.defaultReason != "" {
		fmt.Fprintf(out, "  (%s)\n", p.defaultReason)
	}
}

// ask shows the accounts and reads the choice, twice more after one that cannot
// serve. chosen is false when the person cancels.
func (p claudeAccountPicker) ask(in io.Reader, out io.Writer, program string, inventory []proxy.AccountStatus) (accountID string, chosen bool, err error) {
	fmt.Fprintf(out, "Choose one %s account for this PINNED process. No account failover will occur.\n", providerDisplayName(p.provider))
	p.display(out, program)
	enter := "cancel"
	if p.defaultIndex >= 0 {
		enter = fmt.Sprintf("%d", p.defaultIndex+1)
	}
	reader := bufio.NewReader(in)
	for attempt := 0; ; attempt++ {
		answer, err := promptLine(out, reader, fmt.Sprintf("Launch account (# or exact profile, Enter = %s): ", enter))
		if err != nil {
			return "", false, err
		}
		accountID, chosen, err := p.choose(strings.TrimSpace(answer), inventory)
		var unusable *claudePickerUnusableError
		if attempt >= 2 || !errors.As(err, &unusable) {
			return accountID, chosen, err
		}
		fmt.Fprintln(out, err.Error())
	}
}

// choose resolves one answer. inventory is every account of the pool, for what
// to say about one that this agent cannot use.
func (p claudeAccountPicker) choose(answer string, inventory []proxy.AccountStatus) (accountID string, chosen bool, err error) {
	if answer == "" {
		if p.defaultIndex < 0 {
			return "", false, nil
		}
		return p.entries[p.defaultIndex].account.ID, true, nil
	}
	index, isNumber, err := parsePickerNumber(answer, len(p.entries))
	if isNumber && err == nil {
		accountID = p.entries[index].account.ID
	} else if err == nil {
		eligible := make([]proxy.AccountStatus, len(p.entries))
		for i, entry := range p.entries {
			eligible[i] = entry.account
		}
		accountID, err = resolveAccountSelector(providerDisplayName(p.provider), eligible, inventory, answer)
	}
	if err == nil {
		err = p.refuseBroken(accountID)
	}
	if err != nil {
		return "", false, err
	}
	return accountID, true, nil
}

// refuseBroken rejects an account whose credential cannot serve.
func (p claudeAccountPicker) refuseBroken(accountID string) error {
	for _, entry := range p.entries {
		if entry.account.ID == accountID && entry.tier == claudePickerBroken {
			return &claudePickerUnusableError{message: fmt.Sprintf(
				"%s is unusable: %s. Pick another account.", entry.row.displayAccount, claudeRowBrokenReason(entry.row))}
		}
	}
	return nil
}

// resolveAccountSelector is the routing ID of the one account of eligible that a
// typed selector names: by its whole ID or label, or else by a part that no other
// has. all is the whole pool, where IDs of several agents can be the same; it is
// asked only to say what is wrong with an account that is not eligible. agent is
// its name for a person.
func resolveAccountSelector(agent string, eligible, all []proxy.AccountStatus, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return "", fmt.Errorf("%s account selector cannot be empty", agent)
	}
	wanted := strings.ToLower(selector)
	named := func(candidates []proxy.AccountStatus) []proxy.AccountStatus {
		whole, part := map[string]proxy.AccountStatus{}, map[string]proxy.AccountStatus{}
		for _, account := range candidates {
			id, label := strings.ToLower(strings.TrimSpace(account.ID)), strings.ToLower(strings.TrimSpace(account.Label))
			if id == wanted || label == wanted {
				whole[id] = account
			} else if strings.Contains(id, wanted) || strings.Contains(label, wanted) {
				part[id] = account
			}
		}
		if len(whole) > 0 {
			part = whole
		}
		return slices.Collect(maps.Values(part))
	}
	matches := named(eligible)
	switch {
	case len(matches) > 1:
		return "", fmt.Errorf("account selector %q is ambiguous; use the exact %s account ID or label", selector, agent)
	case len(matches) == 1:
		accountID := strings.TrimSpace(matches[0].ID)
		if !validClaudeProxyAccountID(accountID) {
			return "", fmt.Errorf("%s account %q has an invalid server routing ID", agent, selector)
		}
		return accountID, nil
	}
	if others := named(all); len(others) > 0 {
		return "", fmt.Errorf("account %q is no %s subscription but an account of %s with auth mode %s, and --account cannot pin it", selector, agent, others[0].Provider, others[0].AuthMode)
	}
	return "", fmt.Errorf("%s account %q was not found in the current account inventory", agent, selector)
}

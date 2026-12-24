package proxy

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

type AccountStatus struct {
	ID       string            `json:"id"`
	Provider accounts.Provider `json:"provider"`
	AuthMode accounts.AuthMode `json:"auth_mode"`
	// Label is the human name for the record. For an owner-identified Codex
	// account, whose ID and Email hold the opaque owner hash, it is the label
	// given at enrollment, else the login email, with a workspace suffix when
	// the record has no plan claim. The plan is never part of it
	// (AccountUsageStatus.PlanType).
	Label       string `json:"label,omitempty"`
	Email       string `json:"email,omitempty"`
	Source      string `json:"source"`
	AuthChecked bool   `json:"auth_checked"`
	AuthValid   bool   `json:"auth_valid"`
	Refreshed   bool   `json:"refreshed,omitempty"`
	Error       string `json:"error,omitempty"`
}

func (r *AccountRef) Statuses(ctx context.Context, forceRefresh bool) []AccountStatus {
	if r == nil {
		return nil
	}
	storedAccounts, _ := r.store.ListStored()
	claudeProfiles := r.claudeStore.ListProfiles()
	out := make([]AccountStatus, len(storedAccounts)+len(claudeProfiles))
	// Each account's check reads its credential under its own lock and only
	// hits the network when the token needs a refresh, so the checks are
	// independent. Run them concurrently like the usage sweep does; one at a
	// time, the per-account disk and lock work alone added up to over a
	// second on a large pool.
	sem := make(chan struct{}, accountFetchConcurrencyFor(len(out)))
	var wg sync.WaitGroup
	check := func(i int, fn func() AccountStatus) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = fn()
		}()
	}
	for i, stored := range storedAccounts {
		check(i, func() AccountStatus { return r.storedAccountStatus(ctx, stored, forceRefresh) })
	}
	for i, profile := range claudeProfiles {
		check(len(storedAccounts)+i, func() AccountStatus { return r.claudeProfileStatus(ctx, profile, forceRefresh) })
	}
	wg.Wait()
	return append(out, r.unreadableStatuses()...)
}

// unreadableStatuses is a row for each account whose record cannot be read, and
// one for the folder of the records and for the list of the Claude accounts
// when that cannot.
func (r *AccountRef) unreadableStatuses() []AccountStatus {
	var out []AccountStatus
	if _, err := r.store.ListStored(); err != nil {
		out = append(out, AccountStatus{Provider: accounts.ProviderCodex, AuthChecked: true, Error: err.Error()})
	}
	if err := r.claudeStore.ProfileListError(); err != nil {
		out = append(out, AccountStatus{
			ID: "claude.json", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Label: "the list of accounts",
			Source: r.claudeStore.ProfilesPath(), AuthChecked: true, Error: err.Error(),
		})
	}
	for _, record := range r.store.Unreadable() {
		out = append(out, AccountStatus{
			ID: record.ID(), Provider: accounts.ProviderCodex, AuthMode: record.AuthMode(), Label: record.Login, Email: record.ID(),
			Source: record.Path, AuthChecked: true, Error: record.Error(),
		})
	}
	return out
}

func (r *AccountRef) storedAccountStatus(ctx context.Context, stored accounts.StoredCodexAccount, forceRefresh bool) AccountStatus {
	status := AccountStatus{
		ID:       stored.Email,
		Provider: stored.ProviderOrDefault(),
		Label:    stored.DisplayName(),
		Email:    stored.Email,
		Source:   stored.SourcePath(r.store),
	}
	if stored.IsAPIKey() {
		status.AuthMode = accounts.AuthModeAPIKey
		return status
	}
	status.AuthMode = accounts.AuthModeOAuth
	status.AuthChecked = true
	var refreshed accounts.StoredCodexAccount
	var didRefresh bool
	var refreshErr error
	if forceRefresh {
		refreshed, didRefresh, refreshErr = r.store.RefreshStored(accounts.WithCodexRefreshReason(ctx, "account-status.force"), r.client, stored)
	} else {
		refreshed, didRefresh, refreshErr = r.store.RefreshStoredIfExpired(accounts.WithCodexRefreshReason(ctx, "account-status.if-expired"), r.client, stored)
	}
	if refreshErr != nil {
		// A refresh the caller's clock cut, or a credential store that never
		// answered, is not a verdict about the account: unchecked, not invalid
		// (sweepCut).
		if sweepCut(refreshErr) {
			status.AuthChecked = false
		}
		status.Error = refreshErr.Error()
		return status
	}
	status.AuthValid = true
	status.Refreshed = didRefresh
	if account, ok := refreshed.Account(refreshed.SourcePath(r.store)); ok {
		r.replace(account)
	}
	return status
}

func (r *AccountRef) claudeProfileStatus(ctx context.Context, profile agentclaude.Profile, forceRefresh bool) AccountStatus {
	status := AccountStatus{
		ID:          profile.Name,
		Provider:    accounts.ProviderClaude,
		AuthMode:    accounts.AuthModeOAuth,
		Email:       claudeProfileEmail(r.claudeStore, profile.Name),
		Source:      r.claudeStore.ClaudeConfigDir(profile.Name),
		AuthChecked: true,
	}
	var account accounts.Account
	var didRefresh bool
	var err error
	if forceRefresh {
		account, didRefresh, err = r.claudeStore.ForceRefreshCredential(ctx, r.client, profile)
	} else {
		account, didRefresh, err = r.claudeStore.RefreshCredentialIfExpired(ctx, r.client, profile)
	}
	if err != nil {
		// As in storedAccountStatus: a cut or a silent store is unchecked.
		if sweepCut(err) {
			status.AuthChecked = false
		}
		status.Error = err.Error()
		return status
	}
	status.AuthValid = true
	status.Refreshed = didRefresh
	r.replace(account)
	return status
}

func (r *AccountRef) warnLoginEndsSoon(name string, endsAt, now time.Time) {
	if !agentclaude.LoginEndsSoon(endsAt, now) {
		return
	}
	today := now.UTC().Format(time.DateOnly)
	if last, _ := r.loginEndWarned.Swap(name, today); last != today {
		slog.Warn("Claude login ends soon", "account", name, "when", agentclaude.LoginEndWords(endsAt), "sign_in_again", "sr claude addr "+name)
	}
}

// claudeProfileEmail reports the account email for a Claude profile.
// Email-shaped profile names pass through; anything else (push-time names
// like "daniel-raffel") is resolved from the profile instance's .claude.json
// (oauthAccount.emailAddress). Every failure — unknown profile, missing or
// unparseable file, missing field — yields "", preserving the old behavior of
// simply not knowing the email.
func claudeProfileEmail(store agentclaude.Store, name string) string {
	if strings.Contains(name, "@") {
		return name
	}
	if _, ok := store.FindProfile(name); !ok {
		return ""
	}
	dir := store.PreferredInstancePath(store.InstancePath(name))
	data, err := os.ReadFile(filepath.Join(dir, ".claude.json"))
	if err != nil {
		return ""
	}
	var config struct {
		OAuthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return ""
	}
	email := strings.ToLower(strings.TrimSpace(config.OAuthAccount.EmailAddress))
	if !strings.Contains(email, "@") {
		return ""
	}
	return email
}

func promoteUsableClaudeStatus(statuses []AccountUsageStatus) {
	activeUsable := false
	bestIdx := -1
	var best selectacct.Score
	for i := range statuses {
		status := &statuses[i]
		if status.Provider != accounts.ProviderClaude {
			continue
		}
		usable := false
		if status.AuthValid && status.Error == "" {
			score := scoreFromUsageWindows(status.Provider, status.ID, status.Windows)
			usable = scoreUsableForNewSession(score)
			if usable && (bestIdx == -1 || betterClaudeActiveCandidate(score, best)) {
				bestIdx = i
				best = score
			}
		}
		if status.Active && usable {
			activeUsable = true
		}
	}
	if activeUsable {
		return
	}
	for i := range statuses {
		if statuses[i].Provider == accounts.ProviderClaude {
			statuses[i].Active = false
		}
	}
	if bestIdx >= 0 {
		statuses[bestIdx].Active = true
	}
}

func betterClaudeActiveCandidate(left, right selectacct.Score) bool {
	if left.Headroom != right.Headroom {
		return left.Headroom > right.Headroom
	}
	if left.ShortHeadroom != right.ShortHeadroom {
		return left.ShortHeadroom > right.ShortHeadroom
	}
	if left.ShortResetAfterSeconds != right.ShortResetAfterSeconds {
		return left.ShortResetAfterSeconds > right.ShortResetAfterSeconds
	}
	return left.AccountID < right.AccountID
}

// Defer to the router rather than keeping a private rule. This was
// `Headroom >= 0.40 && ShortHeadroom >= 0.40`, which decided which Claude
// profile got marked Active using a threshold the router had already stopped
// applying -- so the account this reported as usable was routinely not the one
// traffic went to.
func scoreUsableForNewSession(score selectacct.Score) bool {
	return score.UsableForNewSession()
}

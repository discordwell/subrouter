package accounts

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/storepath"
)

// CodexHostClaim says in an account's record which host renews its login (host_id of config.json there). A refresh token is good
// once. Where a state folder was copied to a second host that runs too, both would show the same one, and the login would end.
type CodexHostClaim struct {
	Host      string `json:"host"`
	ClaimedAt string `json:"claimed_at,omitempty"`
}

// thisHost is host_id, "" on a machine that claims nothing.
func thisHost() string {
	settings, _, _, _ := config.Load(storepath.StateDir())
	return settings.Host()
}

func (a StoredCodexAccount) refreshToken() string {
	if a.ProviderOrDefault() != ProviderCodex || a.IsAPIKey() || a.Auth.Tokens == nil {
		return ""
	}
	return a.Auth.Tokens.RefreshToken
}

// settleClaim is made at each save. A login that was not in this store before begins here, so this host has it. One that was keeps the
// claim that it has, and gets this host's where it has none.
func (a *StoredCodexAccount) settleClaim(before StoredCodexAccount) {
	switch token := a.refreshToken(); {
	case token == "":
		a.HostClaim = nil
		return
	case token == before.refreshToken() && before.HostClaim != nil:
		a.HostClaim = before.HostClaim
		return
	}
	if host := thisHost(); host == "" {
		a.HostClaim = nil
	} else if a.HostClaim == nil || !strings.EqualFold(a.HostClaim.Host, host) {
		a.HostClaim = &CodexHostClaim{Host: host, ClaimedAt: time.Now().UTC().Format(time.RFC3339)}
	}
}

// CodexForeignHostClaimError is a login that another host renews.
type CodexForeignHostClaimError struct{ Account, ClaimHost string }

func (e *CodexForeignHostClaimError) Error() string {
	return fmt.Sprintf("the login of %q belongs to the host %q, which may still renew it, so this one does not. If this is that host: sr config set host_id %s. Else sign the account in again here: sr codex add", e.Account, e.ClaimHost, e.ClaimHost)
}

// refuseForeignClaim refuses whatever renews the account's login here, or gives it to a program that would.
func refuseForeignClaim(account StoredCodexAccount) error {
	if account.HostClaim == nil || account.refreshToken() == "" || strings.EqualFold(account.HostClaim.Host, thisHost()) {
		return nil
	}
	return &CodexForeignHostClaimError{Account: account.DisplayName(), ClaimHost: account.HostClaim.Host}
}

// ClaimLogins puts host_id on each login of the store that nobody has claimed, so that a copy of the folder carries it from now on.
func (s CodexStore) ClaimLogins() (claimed int, err error) {
	if thisHost() == "" {
		return 0, nil
	}
	stored, err := s.ListStored()
	for _, account := range stored {
		if account.refreshToken() == "" || account.HostClaim != nil || account.Batch != "" {
			continue
		}
		if one := s.claim(account.Email); one != nil {
			err = errors.Join(err, one)
			continue
		}
		claimed++
	}
	return claimed, err
}

func (s CodexStore) claim(email string) error {
	lock, err := s.lockStoredAccount(email)
	if err != nil {
		return err
	}
	defer lock.Close()
	account, found, err := s.findStoredExact(email)
	if err != nil || !found {
		return err
	}
	return s.saveStoredUnlocked(account)
}

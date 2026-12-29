package proxy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// renewalPatience is how long a turn waits for its account's login. A renewal
// may take longer: once the refresh token is sent the provider may have spent
// it, and the answer holds the only live one. So the renewal goes on without
// the turn. It gives up its wait for a lock at renewalLimit; the exchange
// (accounts.Exchange) and the write have clocks of their own.
const (
	renewalPatience = 15 * time.Second
	renewalLimit    = time.Minute
)

var errStillRenewing = errors.New("the login is still being renewed")

// renewal is one check of an account's login, with a new one where it has
// expired. Every turn on the account meanwhile waits for the same.
type renewal struct {
	started time.Time
	done    chan struct{}
	account accounts.Account
	err     error
}

// startBackground is process.StartBackground for work on these accounts. A deletion of their team waits for it, as for a request:
// what it learns or renews it writes into the team's folder. The caller holds the team itself, by its request or its own work.
func (r *AccountRef) startBackground(process *Lifecycle, work func()) bool {
	done := r.hold()
	started := process.StartBackground(func() { defer done(); work() })
	if !started {
		done()
	}
	return started
}

func (r *AccountRef) hold() (done func()) {
	if r == nil || r.holdTeam == nil {
		return func() {}
	}
	return r.holdTeam()
}

// Refresh returns account with a login that serves. A turn that has waited long
// enough gets an error that says nothing about the account.
func (r *AccountRef) Refresh(ctx context.Context, account accounts.Account) (accounts.Account, error) {
	return r.refreshIn(ctx, nil, account)
}

// refreshIn is Refresh in a process that waits for the renewal before it ends
// (Lifecycle.StartBackground). One that is leaving already waits for its turns,
// and then the turn waits for the renewal.
func (r *AccountRef) refreshIn(ctx context.Context, process *Lifecycle, account accounts.Account) (accounts.Account, error) {
	if r == nil || account.AuthMode != accounts.AuthModeOAuth {
		return account, nil
	}
	key := string(account.Provider) + "\x00" + account.ID + "\x00" + account.CredentialIdentity()
	r.renewalsMu.Lock()
	var renew func()
	running := r.renewals[key]
	if running == nil {
		running = &renewal{started: time.Now(), done: make(chan struct{})}
		if r.renewals == nil {
			r.renewals = map[string]*renewal{}
		}
		r.renewals[key] = running
		renew = func() {
			own, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewalLimit)
			defer cancel()
			running.account, running.err = r.renew(own, account)
			r.renewalsMu.Lock()
			delete(r.renewals, key)
			r.renewalsMu.Unlock()
			close(running.done)
		}
	}
	r.renewalsMu.Unlock()
	if renew != nil && !r.startBackground(process, renew) {
		renew()
	}
	patience := time.NewTimer(time.Until(running.started.Add(renewalPatience)))
	defer patience.Stop()
	select {
	case <-running.done:
		return running.account, running.err
	case <-ctx.Done():
		return account, ctx.Err()
	case <-patience.C:
		return account, fmt.Errorf("%w after %s: %w", errStillRenewing, renewalPatience, context.DeadlineExceeded)
	}
}

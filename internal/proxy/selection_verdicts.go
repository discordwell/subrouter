package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// A failed account selection says which accounts it considered and what each
// one looked like to it (PATCHES §131). Before, the "account selection failed"
// line carried the pool model and an error such as "no non-exhausted claude
// accounts available", and finding out whether that meant a spent week, a
// holdout, a closed queue or a mark took a second request to usage-status.
//
// A verdict is read the way selection reads the account: the scheduler
// narrowed to the request's model pool, the explicit marks for that pool, and
// the credential store's silence. It names the account by its id, and an id
// that is an email address by a stand-in (accountLabel), so the log line holds
// no address and no secret.

// selectionVerdicts is the "considered" field: every account of provider, in
// the account list's order, as "<id>: <verdict>", joined by "; ".
func (s Server) selectionVerdicts(ctx context.Context, provider accounts.Provider, poolModel string) string {
	scheduler := s.selectionScheduler(poolModel, "")
	now := time.Now()
	var parts []string
	for _, account := range s.accountListContext(ctx) {
		if account.Provider != provider {
			continue
		}
		parts = append(parts, accountLabel(account.ID)+": "+s.selectionVerdict(scheduler, account, poolModel, now))
	}
	if len(parts) == 0 {
		return "no " + string(provider) + " account"
	}
	return strings.Join(parts, "; ")
}

// selectionVerdict is one account's verdict, the first that applies, in the
// order selection refuses for: a dead or marked credential, a silent store, a
// spent window, the owner's holdout, a closed queue, a pin-only account; else
// whether it may take a new session.
func (s Server) selectionVerdict(scheduler selectacct.Scheduler, account accounts.Account, poolModel string, now time.Time) string {
	provider := schedulerAccountProvider(account.Provider)
	if account.AuthMode != accounts.AuthModeOAuth {
		if scheduler.Exhausted(provider, account.ID) {
			return "api key, held back while subscription accounts are spent"
		}
		return "api key"
	}
	if s.SchedulerRef != nil {
		if until, blocked := s.SchedulerRef.ExplicitBlockedUntilFor(provider, account.ID, poolModel, now); blocked {
			if until.IsZero() {
				return "credential refused"
			}
			return "marked unusable until " + verdictTime(until)
		}
	}
	if credentialStoreNotAnswering(account) {
		return "credential store not answering"
	}
	score := scheduler.ScoreFor(provider, account.ID)
	if scheduler.Exhausted(provider, account.ID) {
		// Headroom is the least of every window, the short one too, so a spent
		// 5h window alone also reads as zero there; the week is named when
		// nothing short explains it, or its own remainder is gone.
		short := score.ShortHeadroom <= 0
		var spent []string
		if score.Headroom <= 0 && (!short || score.WeeklyHeadroom <= 0) {
			spent = append(spent, "its week")
		}
		if short {
			spent = append(spent, "its 5h window")
		}
		verdict := "spent: " + strings.Join(spent, " and ")
		if clears, known := score.ExhaustionClearsAt(); known && !clears.IsZero() {
			verdict += " until " + verdictTime(clears)
		}
		return verdict
	}
	switch {
	case scheduler.InHoldout(provider, account.ID):
		return "inside its owner's holdout"
	case scheduler.QueueClosed(provider, account.ID):
		return "admission queue closed"
	case scheduler.PinOnly(provider, account.ID):
		return "pinned turns only"
	case !scheduler.UsableForNewSession(provider, account.ID):
		return fmt.Sprintf("usable, below the floor for new sessions (%.0f%% left)", 100*min(score.Headroom, score.ShortHeadroom))
	}
	return fmt.Sprintf("usable (%.0f%% left)", 100*min(score.Headroom, score.ShortHeadroom))
}

// accountLabel is how a verdict names an account: its id, or, for an id that
// is an email address, "account " and the first 8 hex digits of its SHA-256.
func accountLabel(id string) string {
	if !strings.Contains(id, "@") {
		return id
	}
	sum := sha256.Sum256([]byte(strings.ToLower(id)))
	return "account " + hex.EncodeToString(sum[:])[:8]
}

func verdictTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

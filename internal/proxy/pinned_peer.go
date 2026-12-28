package proxy

import (
	"errors"
	"fmt"

	"github.com/discordwell/subrouter/internal/relay"
)

// A client's account pin on a peer (PATCHES §124). A pin (X-Subrouter-Account
// or X-Subrouter-Account-ID) names one account and is served by it or fails.
// It used to fail with "requested account not found" whenever this daemon did
// not hold the account, so a client pinned to an account that moved to a box
// lost it the moment it moved. Now a pin that no local account matches goes
// to the peers, each in turn, with the pin on the forward: a peer that says it
// does not hold the account means the next one, and any other answer is the
// answer. A pin to a local account is never forwarded, a §31 target is not a
// pin, and a lease, X-Subrouter-No-Retry or a request another daemon forwarded
// keeps today's answer. Peers that cannot be reached hold the turn (PATCHES
// §58), so a stopped peer is woken (§122) and serves it once it answers.

// pinNotHeldReason is X-Subrouter-Reason on the 503 a daemon answers for a
// pin to an account it does not have.
const pinNotHeldReason = relay.ReasonNotHeld

// pinnedAccountNotFoundError is selection finding no local account for a
// client pin. peersAsked: every peer the caller may use said it does not
// hold it either.
type pinnedAccountNotFoundError struct {
	accountID  string
	peersAsked bool
}

func (e pinnedAccountNotFoundError) Error() string {
	if e.peersAsked {
		return fmt.Sprintf("requested account %q not found here or on any peer", e.accountID)
	}
	return fmt.Sprintf("requested account %q not found", e.accountID)
}

func pinnedAccountNotFound(err error) bool {
	var notFound pinnedAccountNotFoundError
	return errors.As(err, &notFound)
}

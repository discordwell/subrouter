package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gorilla/websocket"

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

type peerPinKey struct{}

// withPeerPin marks r's forwards to carry account as the client's pin.
func withPeerPin(r *http.Request, account string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), peerPinKey{}, account))
}

// peerPin is the pin a forward of this request carries, or "".
func peerPin(ctx context.Context) string {
	pin, _ := ctx.Value(peerPinKey{}).(string)
	return pin
}

// pinOnPeers is what asking the peers for a pinned account came to.
type pinOnPeers int

const (
	// pinNotAsked: no peer was asked, or the turn ended in a way that leaves
	// the local answer standing (the client left, or a peer may be running
	// the turn, so it is neither sent again nor held).
	pinNotAsked pinOnPeers = iota
	// pinServed: a peer's answer went to the client.
	pinServed
	// pinHeldNowhere: every peer the caller may use said it does not hold
	// the account.
	pinHeldNowhere
	// pinUnreached: a peer that may hold the account could not be asked; the
	// turn is held.
	pinUnreached
)

// servePinAcrossPeers asks each peer this caller may use for the pinned
// account, untargeted, until one serves it. The peers whose last usage read
// listed the account are asked first, in configuration order, then the rest
// (PATCHES §127). A first-round peer that cannot be reached holds the turn
// before the rest are asked, so a stopped peer that never listed the account
// is not woken for it.
func (s Server) servePinAcrossPeers(w http.ResponseWriter, r *http.Request, agentType, sessionID, account string, turn *remotePoolTurn) pinOnPeers {
	// A socket's refused upgrade is not relayed, so a pinned upgrade keeps
	// the local answer.
	if !s.peerForwardingAllowed(r) || websocket.IsWebSocketUpgrade(r) {
		return pinNotAsked
	}
	body, ok := replayableForwardBody(r)
	if !ok {
		return pinNotAsked
	}
	pinned := withPeerPin(r, account)
	asked := false
	for _, round := range peersByListing(s.peers(), account) {
		unreached := false
		for _, p := range round {
			if p.frontAsks(r) {
				asked = true // and the client reads this answer only when they have said no, too
				continue
			}
			if !s.peerOpenTo(p, r) {
				continue
			}
			if turn.mayRun.has(p.name()) {
				return pinNotAsked
			}
			if !turn.peerUsable(s, p, r) {
				unreached = unreached || p.worthWaitingFor()
				continue
			}
			out := s.serveOnePeerAttempt(w, pinned, p, agentType, sessionID, body, remotePoolHoldNone, "")
			switch {
			case out.Served:
				return pinServed
			case out.clientGone():
				return pinNotAsked
			case out.PinNotHeld:
				asked = true
			case out.Unreachable:
				turn.recordFailure(p.name(), "", out)
				if !out.NeverSent {
					return pinNotAsked
				}
				unreached = unreached || p.worthWaitingFor()
			default:
				return pinNotAsked
			}
		}
		if unreached {
			return pinUnreached
		}
	}
	if asked {
		return pinHeldNowhere
	}
	return pinNotAsked
}

// peersByListing splits peers, each half in configuration order, into those
// whose last good usage body lists account and the rest. A round with no peer
// is dropped, so with no listing at all every peer is in one round, as before
// §127.
func peersByListing(peers []*RemotePool, account string) [][]*RemotePool {
	var listed, rest []*RemotePool
	for _, p := range peers {
		if usageLists(p.cachedUsage().Body, account) {
			listed = append(listed, p)
		} else {
			rest = append(rest, p)
		}
	}
	var rounds [][]*RemotePool
	for _, round := range [][]*RemotePool{listed, rest} {
		if len(round) > 0 {
			rounds = append(rounds, round)
		}
	}
	return rounds
}

// usageLists reports whether a peer's usage-status body has a row for
// account. A body that does not decode lists nothing.
func usageLists(body []byte, account string) bool {
	var rows []remotePoolAccountUsage
	if len(body) == 0 || json.Unmarshal(body, &rows) != nil {
		return false
	}
	for _, row := range rows {
		if strings.EqualFold(strings.TrimSpace(row.ID), account) {
			return true
		}
	}
	return false
}

// pinNotHeldBy reports a peer's answer that it does not hold pin: its 503
// with pinNotHeldReason, or, from a daemon that predates that reason, its 503
// whose text says so. What it reads of the body stays for the client.
func pinNotHeldBy(resp *http.Response, pin string) bool {
	if resp.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	if resp.Header.Get(subrouterReasonHeader) == pinNotHeldReason {
		return true
	}
	if resp.Header.Get(subrouterReasonHeader) != "account_selection" {
		return false
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	return strings.HasPrefix(string(head), pinnedAccountNotFoundError{accountID: pin}.Error())
}

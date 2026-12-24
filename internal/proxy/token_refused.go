package proxy

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const tokenRefusedReason = "token_refused"

// refusesToken reports an answer with which the peer itself refuses this
// machine's token (relay.Refusal), and what it is to the turn: the same as a
// peer whose dial failed. It ran nothing, and may take the next turn. No client
// reads it.
func (p *RemotePool) refusesToken(response *http.Response) (peerForwardOutcome, bool) {
	if !p.refusal.Heard(response.StatusCode, response.Header, time.Now()) {
		return peerForwardOutcome{}, false
	}
	return peerForwardOutcome{Status: response.StatusCode, Unreachable: true, NeverSent: true,
		Switch: accountSwitch{switchTransient, tokenRefusedReason}}, true
}

// worthWaitingFor reports a peer that a turn may be held for: not one that
// nothing here can start (PATCHES §132), nor one that goes on refusing this
// machine's token.
func (p *RemotePool) worthWaitingFor() bool {
	return !p.downAtCheck() && !p.refusal.Lasts(time.Now())
}

// tokenRefusals is what a refusal of r adds for the peers that just refused this
// machine's token, or "": they may have room.
func (s Server) tokenRefusals(r *http.Request) string {
	var names []string
	for _, p := range s.peers() {
		if p.refusal.Stands(time.Now()) {
			names = append(names, strconv.Quote(p.name()))
		}
	}
	switch {
	case len(names) == 0:
		return ""
	case servingAccountHidden(r):
		return "; another box did not take this one's token"
	}
	return fmt.Sprintf("; box %s did not take this machine's token (if that lasts, run \"subrouter token list\" there to see what became of it, and put a new one in with \"sr box add <name> --token-file <file>\")",
		strings.Join(names, " and "))
}

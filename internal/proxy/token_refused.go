package proxy

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const tokenRefusedReason = "token_refused"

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

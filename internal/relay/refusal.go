package relay

import (
	"net/http"
	"sync"
	"time"
)

// refusalPasses is how long a box may refuse this machine's token before that is
// taken for good. A box that writes its list of tokens anew, or has not read it
// yet, knows the token again within seconds.
const refusalPasses = time.Minute

// Refusal is what one box says of this machine's token.
type Refusal struct {
	mu          sync.Mutex
	since, last time.Time
}

// Heard takes in an answer of the box, and reports one with which the box itself
// refuses the token: it has run nothing. No client may read it. Claude Code and
// Codex take a 401 for their own login's, and change to another one.
//
// A provider's 401 that a box passes on carries PoolHeader or
// TargetRefusedHeader. A box refuses a token with a 401 alone: its 403s to a
// turn are a provider's, or about the turn.
func (f *Refusal) Heard(status int, header http.Header, now time.Time) bool {
	refused := status == http.StatusUnauthorized && header.Get(PoolHeader) == "" && header.Get(TargetRefusedHeader) == ""
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case !refused:
		f.since, f.last = time.Time{}, time.Time{}
		return false
	case now.Sub(f.last) > cacheLasts():
		f.since = now // nobody asked for so long that this is another one
	}
	f.last = now
	return true
}

// Lasts reports a box that refuses the token for good, as far as is known: no
// turn waits for it.
func (f *Refusal) Lasts(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.since.IsZero() && now.Sub(f.since) > refusalPasses
}

// Stands reports a box that refused the token when it was last asked, just now.
func (f *Refusal) Stands(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.last.IsZero() && now.Sub(f.last) < refusalPasses
}

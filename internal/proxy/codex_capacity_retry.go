package proxy

import (
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// How Codex turns are tried again when the model is at capacity (PATCHES section 27).
//
// OpenAI's "Selected model is at capacity" is probabilistic load shedding: pressing
// retry a few times usually gets the same request through, often on the same account.
// So the proxy does that, but only before any output reached the client.
//
// The session's prompt cache lives on its account, and moving a turn to another one
// re-bills the whole conversation as uncached input. So there are two ladders:
//
//   - A conversation above the failover's size cap waits on its own account, over HTTP
//     and on a socket alike: jittered gaps of about 0.5, 1, 2, 4 and 8 seconds, then
//     about 9. The account is not marked, and only time and the client end the wait.
//   - A shorter one is tried once more on its account, and then on others. Accounts
//     that failed are marked at capacity for the model. So it leaves only after its
//     account refused it twice in a row, as every other session there does
//     (CapacityStickyEvictFailures).
const (
	// codexCapacityQuickBudget bounds the second ladder, and the first one where a
	// regional egress or Azure takes over after it.
	codexCapacityQuickBudget = 10 * time.Second
	// codexCapacityStayMaxWait bounds the first one otherwise: inside Codex CLI's
	// 5-minute stream idle timeout, so that the client gets a clean refusal.
	codexCapacityStayMaxWait = 4 * time.Minute
	// codexCapacitySameAccountRetries is how many times the failover ladder
	// retries on the account that just shed the request before moving on.
	codexCapacitySameAccountRetries = 1
	// codexCapacityStayFirstGap and codexCapacityStayMaxGap shape the ramp of the
	// wait on the same account: the gap doubles from the first to the max.
	codexCapacityStayFirstGap = 500 * time.Millisecond
	codexCapacityStayMaxGap   = 8 * time.Second
	codexCapacityStayInterval = 9 * time.Second
)

// codexCapacityBudget is how long a turn may take from its first try to its last one.
// stays is for one that keeps its account.
func (s *Server) codexCapacityBudget(stays bool) time.Duration {
	if c := s.CodexOverloadFailover; c != nil && c.budget > 0 {
		return c.budget
	}
	if stays && !s.CodexEgress.configured() && !s.AzureCodex.configured() {
		return codexCapacityStayMaxWait
	}
	return codexCapacityQuickBudget
}

// stayDelay is the gap before retry number retry (0-based) of a conversation that
// keeps its account. The jitter keeps a burst of shed requests from coming back in
// lockstep.
func (c *CodexOverloadFailoverConfig) stayDelay(retry int) time.Duration {
	if c != nil && c.sameAccountGap != nil {
		return c.sameAccountGap()
	}
	if retry < 5 {
		return codexJitter(min(codexCapacityStayFirstGap<<retry, codexCapacityStayMaxGap), 0.2)
	}
	return codexJitter(codexCapacityStayInterval, 0.1)
}

func (c *CodexOverloadFailoverConfig) sameAccountDelay() time.Duration {
	if c != nil && c.sameAccountGap != nil {
		return c.sameAccountGap()
	}
	return 250*time.Millisecond + rand.N(500*time.Millisecond)
}

// codexOverloadSwitchDelay is the pause before retrying on the next account:
// 100-400ms, so a burst of failed requests does not stampede the accounts that
// are still healthy in the same instant the pool shed load. Upstream #373.
func codexOverloadSwitchDelay() time.Duration {
	return 100*time.Millisecond + rand.N(300*time.Millisecond)
}

func (c *CodexOverloadFailoverConfig) switchDelay() time.Duration {
	if c != nil && c.switchGap != nil {
		return c.switchGap()
	}
	return codexOverloadSwitchDelay()
}

// enterOverloadHold counts a request that waits out an overload on its own
// account, for /_subrouter/health, until the returned func is called.
func (s *Server) enterOverloadHold() func() {
	s.recoveryCounters.add("held", time.Now())
	if s.overloadHeld == nil {
		return func() {}
	}
	s.overloadHeld.Add(1)
	return func() { s.overloadHeld.Add(-1) }
}

// Reconnect capacity model (fork plumbing, not upstream's):
// capacity marks are per (model, tier) pool, and a websocket turn's model
// arrives in its response.create, after the upgrade was placed. Codex's
// upgrade carries no model (ExtractModel reads only X-Subrouter-Model /
// X-Model, and a GET has no body), so the reconnect after a 1012 capacity
// reroute read the marks of model "" -- none -- and the rule's second exit
// never fired for it: the session reconnected onto the shedding account
// every time, and after the 3-reroute budget its capacity failures reached
// the client. Upstream c9303d3 has the same gap. The reroute now records the
// model it marked against the session, and the reconnect's placement reads
// that model's marks. Only the marks: the quota pool model is untouched, and
// the rule's semantics (per-pool marks, two in a row, first success clears)
// are upstream's as written; this only lets the rule see the session.

// noteCapacityModel records the model pool a session's websocket reroute
// just marked.
func (r *codexOverloadReroutes) noteCapacityModel(key, model string) {
	if r == nil || key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.entries[key]; ok {
		entry.model = model
		r.entries[key] = entry
	}
}

// capacityModel is the model the session's last websocket reroute marked,
// "" when it has none inside the reroute window.
func (r *codexOverloadReroutes) capacityModel(key string) string {
	if r == nil || key == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[key]
	if !ok || !entry.expiresAt.After(time.Now()) {
		return ""
	}
	return entry.model
}

// codexCapacityMarksModel is the model whose capacity marks a Codex
// placement reads: the request's own, or, for a websocket upgrade that names
// none, the model the session's last capacity reroute marked.
func (s Server) codexCapacityMarksModel(model, agentType, sessionID string, r *http.Request) string {
	if model != "" || r == nil || !websocket.IsWebSocketUpgrade(r) {
		return model
	}
	return s.codexOverloadRerouteCounts.capacityModel(azureCodexSessionKeyFor(agentType, sessionID))
}

package proxy

import (
	"cmp"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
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
//     capacity_pause. The account is not marked, and only capacity_wait and the client
//     end the wait. Its 4 minutes are inside Codex CLI's 5-minute stream idle timeout,
//     so that the client gets a clean refusal.
//   - A shorter one is tried once more on its account, and then on others. Accounts
//     that failed are marked at capacity for the model. So it leaves only after its
//     account refused it twice in a row, as every other session there does
//     (CapacityStickyEvictFailures).
const (
	// codexCapacityQuickBudget bounds the second ladder, and the first one where a
	// regional egress or Azure takes over after it.
	codexCapacityQuickBudget = 10 * time.Second
	// codexCapacitySameAccountRetries is how many times the failover ladder
	// retries on the account that just shed the request before moving on.
	codexCapacitySameAccountRetries = 1
	// codexCapacityStayFirstGap and codexCapacityStayMaxGap shape the ramp of the
	// wait on the same account: the gap doubles from the first to the max.
	codexCapacityStayFirstGap = 500 * time.Millisecond
	codexCapacityStayMaxGap   = 8 * time.Second
)

// A roomWait is how a turn waits at its account while the provider has no room for it: for how long, and with which pause between its
// tries once the first few, which come sooner, are over. A Claude turn has none of its own unless somebody asks for one.
type roomWait struct {
	most, pause time.Duration
	// asked: the client says so, for this turn. Then it stays at its account, whatever its length and whatever else could take it.
	asked bool
	// leads: somebody has said how long. Then that is all of the wait, and the front passes on what it ends with. Else the front, which
	// waits too, brings the turn again until its own eight minutes are over.
	leads bool
}

func roomWaitFor(provider accounts.Provider) roomWait {
	switch rules := config.InForce(); accountProviderFor(provider) {
	case accounts.ProviderCodex:
		return roomWait{most: rules.CapacityWait.Duration, pause: rules.CapacityPause.Duration, leads: rules.CapacityWait != config.Default().CapacityWait}
	case accounts.ProviderClaude:
		return roomWait{most: rules.OverloadWait.Duration, pause: rules.OverloadPause.Duration, leads: rules.OverloadWait.Duration > 0}
	}
	return roomWait{}
}

// What a client sends to have its turns wait otherwise, as upstream's sr and its daemon know them. None goes to a provider.
const (
	// RetryHeader is "interval=2s,max-wait=20m", or one of the two.
	RetryHeader = "X-Subrouter-Retry"
	// CapacityRetryHeader is "persist", a try each second for as long as CapacityRetryBudgetHeader says, or "default". Both are for Codex.
	CapacityRetryHeader       = "X-Subrouter-Capacity-Retry"
	CapacityRetryBudgetHeader = "X-Subrouter-Capacity-Retry-Budget"

	// LeastRetryPause and MostRetryWait bound what a client may ask for. A longest wait of 0 is the most there is.
	LeastRetryPause = 500 * time.Millisecond
	MostRetryWait   = time.Hour
	mostPersist     = 10 * time.Minute
	persistFor      = 2 * time.Minute
	// claudeOverloadWait is for a client that names the pause alone.
	claudeOverloadWait = 8 * time.Minute
	// longestRetryAfter bounds how far a provider's Retry-After stretches one pause.
	longestRetryAfter = 15 * time.Second
)

// roomWaitOf is roomWaitFor with what the client asks for, where its word counts (clients_choose_waits). What cannot be read says nothing.
func roomWaitOf(r *http.Request, provider accounts.Provider) roomWait {
	wait, caller := roomWaitFor(provider), callerIn(r)
	if wait.pause == 0 || !choosesWaits(caller) {
		return wait
	}
	length := func(text string) (time.Duration, bool) {
		d, err := time.ParseDuration(strings.TrimSpace(text))
		if seconds, not := strconv.ParseFloat(strings.TrimSpace(text), 64); not == nil {
			d, err = time.Duration(seconds*float64(time.Second)), nil
		}
		return d, err == nil && d >= 0
	}
	if accountProviderFor(provider) == accounts.ProviderCodex {
		switch strings.ToLower(strings.TrimSpace(r.Header.Get(CapacityRetryHeader))) {
		case "persist":
			most, _ := length(r.Header.Get(CapacityRetryBudgetHeader))
			wait.most, wait.pause, wait.asked = max(wait.most, min(cmp.Or(most, persistFor), mostPersist)), time.Second, true
		case "default":
			usual := config.Default()
			wait = roomWait{most: usual.CapacityWait.Duration, pause: usual.CapacityPause.Duration}
		}
	}
	for part := range strings.SplitSeq(r.Header.Get(RetryHeader), ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch d, ok := length(value); {
		case ok && key == "interval" && d > 0:
			wait.pause, wait.asked = min(max(d, LeastRetryPause), MostRetryWait), true
		case ok && key == "max-wait":
			wait.most, wait.asked = min(cmp.Or(d, MostRetryWait), MostRetryWait), true
		}
	}
	if wait.asked {
		wait.most, wait.leads = cmp.Or(wait.most, claudeOverloadWait), true
	}
	return wait
}

func choosesWaits(caller requestCaller) bool {
	switch config.InForce().ClientsChooseWaits {
	case "on":
		return true
	case "off":
		return false
	}
	return caller.role == accesstoken.RolePeer || caller.place == hereOverTCP || caller.place == hereOnSocket || caller.place == atControlSock
}

// claudePause is the pause before a Claude turn's next try, and false once its wait is over. It counts from the turn's first try.
func (w roomWait) claudePause(header http.Header, tried int, waited time.Duration, now time.Time) (time.Duration, bool) {
	pause := w.pause
	if tried < 4 {
		pause = min(time.Second<<tried, pause)
	}
	if retryAt := parseRetryAfter(strings.TrimSpace(claudeHeaderGet(header, "Retry-After")), now); !retryAt.IsZero() {
		pause = max(pause, min(retryAt.Sub(now), longestRetryAfter))
	}
	return min(pause, w.most-waited), waited < w.most
}

// codexCapacityBudget is how long a turn may take from its first try to its last one.
// stays is for one that keeps its account.
func (s *Server) codexCapacityBudget(stays bool, wait roomWait) time.Duration {
	if c := s.CodexOverloadFailover; c != nil && c.budget > 0 {
		return c.budget
	}
	if stays && (wait.asked || wait.most < codexCapacityQuickBudget || !s.CodexEgress.configured() && !s.azurePays()) {
		return wait.most
	}
	return codexCapacityQuickBudget
}

// stayDelay is the gap before retry number retry (0-based) of a conversation that
// keeps its account. The jitter keeps a burst of shed requests from coming back in
// lockstep.
func (c *CodexOverloadFailoverConfig) stayDelay(retry int, wait roomWait) time.Duration {
	if c != nil && c.sameAccountGap != nil {
		return c.sameAccountGap()
	}
	if retry < 5 {
		return codexJitter(min(codexCapacityStayFirstGap<<retry, codexCapacityStayMaxGap, wait.pause), 0.2)
	}
	return codexJitter(wait.pause, 0.1)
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
func (s *Server) enterOverloadHold(provider accounts.Provider) func() {
	held := s.overloadHeld
	if provider == accounts.ProviderClaude {
		held = s.claudeHeld
	} else {
		s.recoveryCounters.add("held", time.Now())
	}
	if held == nil {
		return func() {}
	}
	held.Add(1)
	return func() { held.Add(-1) }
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

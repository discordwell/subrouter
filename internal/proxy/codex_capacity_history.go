package proxy

import (
	"cmp"
	"net/http"
	"slices"
	"time"
)

// CodexCapacityEvent is a line of codex-capacity-events.jsonl: a try of a turn for which OpenAI had no room, and once for each turn that
// had one what became of it. An owner of several exits sees there which region, model and tier is short of room.
type CodexCapacityEvent struct {
	Time      time.Time `json:"time"`
	Transport string    `json:"transport"` // http or websocket
	Region    string    `json:"region,omitempty"`
	Account   string    `json:"account,omitempty"`
	Model     string    `json:"model,omitempty"`
	Tier      string    `json:"tier,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Agent     string    `json:"agent,omitempty"`
	Session   string    `json:"session,omitempty"`
	Outcome   string    `json:"outcome"`
	// Attempts is how many tries failed so, on every outcome but a try's own.
	Attempts int `json:"attempts,omitempty"`
}

const (
	capacityTryFailed   = "attempt_failed"
	capacityAbsorbed    = "absorbed"       // the client got its answer
	capacityVisible     = "client_visible" // it got the failure, or its socket was closed for another try
	capacityFailedOther = "failed_other"   // it got another error
)

// CodexCapacityHistory is the file's name in the folder of the daemon's records. It and the one before it take 16 MB at most, which is
// some 60,000 lines: in upstream's program they could grow to 160 MB, and did.
const (
	CodexCapacityHistory     = "codex-capacity-events.jsonl"
	codexCapacityHistoryMost = 8 << 20
)

// happened writes an event down.
func (c *codexCapacityRecord) happened(event CodexCapacityEvent) {
	if c != nil {
		event.Time = time.Now().UTC()
		c.events.add(event)
	}
}

// lacksRoom notes a try of this turn that failed for want of room, or at an exit that is not there. slot is its region.
func (a *upstreamAttempt) lacksRoom(slot int, reason string) {
	a.mu.Lock()
	a.shed, a.shedLast = a.shed+1, true
	a.mu.Unlock()
	a.server.codexCapacity.happened(a.capacityEvent(slot, reason, capacityTryFailed))
}

// hadRoom notes a try that did not.
func (a *upstreamAttempt) hadRoom() {
	a.mu.Lock()
	a.shedLast = false
	a.mu.Unlock()
}

func (a *upstreamAttempt) capacityEvent(slot int, reason, outcome string) CodexCapacityEvent {
	return CodexCapacityEvent{Transport: "http", Region: a.server.codexRegions.name(slot), Account: a.current().ID, Model: a.poolModel, Tier: a.tier,
		Reason: reason, Agent: a.agent, Session: a.session, Outcome: outcome}
}

// capacityOutcomeTransport is around everything that is done for a turn of Codex, and writes down what the client got if a try failed.
type capacityOutcomeTransport struct {
	base    http.RoundTripper
	attempt *upstreamAttempt
}

func (t capacityOutcomeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(req)
	a := t.attempt
	a.mu.Lock()
	tries, last, slot := a.shed, a.shedLast, a.region.last
	a.mu.Unlock()
	if tries == 0 || req.Context().Err() != nil {
		return response, err
	}
	outcome := capacityFailedOther
	if err == nil {
		served, tagged := routedResponseAccount(response)
		switch elsewhere := tagged && served.ID == ""; { // by a way that is paid, after every try
		case last && !elsewhere:
			outcome = capacityVisible
		case codexSuccessStatus(response.StatusCode):
			outcome = capacityAbsorbed
		}
	}
	event := a.capacityEvent(max(slot, 0), "", outcome)
	event.Attempts = tries
	a.server.codexCapacity.happened(event)
	return response, err
}

// lacksRoom is the same for a turn on a socket.
func (c *socketRelay) lacksRoom(reason string) {
	c.shed++
	c.capacityHappened(CodexCapacityEvent{Reason: reason, Outcome: capacityTryFailed})
}

// capacityOver ends the turn in flight, if a try of it failed for want of room.
func (c *socketRelay) capacityOver(outcome, reason string) {
	if c.shed > 0 {
		c.capacityHappened(CodexCapacityEvent{Reason: reason, Outcome: outcome, Attempts: c.shed})
		c.shed = 0
	}
}

func (c *socketRelay) capacityHappened(event CodexCapacityEvent) {
	event.Transport, event.Region, event.Account = "websocket", c.codexRegions.name(c.link.currentRegion()), c.account.ID
	event.Model, event.Tier, event.Agent, event.Session = c.model(), c.turns.currentTier(), c.agent, c.session
	c.codexCapacity.happened(event)
}

// CodexCapacityPath is that file as a page: how often a model had no room, by region and by what became of the turn, over the last quarter
// of an hour, hour and day, and the last turns whose client saw it. How often it was at each account stands on MetricsPath.
const CodexCapacityPath = "/_subrouter/codex-capacity"

type codexCapacityCount struct {
	Outcome string `json:"outcome"`
	Region  string `json:"region,omitempty"`
	Last15m int    `json:"last_15m"`
	Last1h  int    `json:"last_1h"`
	Last24h int    `json:"last_24h"`
}

const capacityVisibleShown = 50

func (s Server) handleCodexCapacity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	now, counts, visible := time.Now(), []*codexCapacityCount{}, []CodexCapacityEvent{}
	path := s.codexCapacity.events.path
	for _, event := range readHistory[CodexCapacityEvent](path) {
		age := now.Sub(event.Time)
		if age > 24*time.Hour {
			continue
		}
		at := slices.IndexFunc(counts, func(c *codexCapacityCount) bool { return c.Outcome == event.Outcome && c.Region == event.Region })
		if at < 0 {
			at, counts = len(counts), append(counts, &codexCapacityCount{Outcome: event.Outcome, Region: event.Region})
		}
		counts[at].Last24h++
		if age <= time.Hour {
			counts[at].Last1h++
		}
		if age <= 15*time.Minute {
			counts[at].Last15m++
		}
		if event.Outcome == capacityVisible {
			visible = append(visible, event)
		}
	}
	slices.SortFunc(counts, func(a, b *codexCapacityCount) int {
		return cmp.Or(cmp.Compare(a.Outcome, b.Outcome), cmp.Compare(a.Region, b.Region))
	})
	slices.Reverse(visible)
	writeJSON(w, map[string]any{"generated_at": now.UTC().Format(time.RFC3339),
		"events": map[string]any{"path": path, "counts": counts, "recent_client_visible": visible[:min(capacityVisibleShown, len(visible))]}})
}

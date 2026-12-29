package proxy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/session"
)

type webSocketModelState struct {
	mu      sync.RWMutex
	model   string
	pending []string
	// Voice events are not Responses turns. Pass their errors through without
	// replay, quota reroutes, or Responses token accounting.
	realtime bool
	// outputForwarded is set once the current response has sent the client
	// something it renders or records (codexStreamVisibleOutput). From then
	// on a failure must pass through: a 1012 reroute (or the fork quota
	// filter's 1013) would make Codex replay response.create and duplicate
	// the partial answer. Upstream #373.
	outputForwarded bool
	// pendingTiers parallels pending with each response.create's
	// service_tier, the capacity pool a failure of that turn is marked in.
	pendingTiers []string
	// regionRetry lets a connection that can dial other regions retry a
	// self-contained pre-output capacity turn in another region, up to
	// codexWebSocketRegionRetries times per turn (upstream #666).
	regionRetry       bool
	regionRetriesUsed int
	// pendingBodies parallels pending with each response.create's body, until
	// its client has something of the answer, so that a refused turn can go out
	// again without it. It is nil for one too large to be read whole.
	pendingBodies [][]byte
	// usageClient labels this connection's token usage rows; it is resolved
	// once per connection at the upgrade.
	usageClient         func() string
	usageClientBlocking bool
	// usageSessionKey names the session for token usage switch accounting,
	// "" when the session id is one-shot.
	usageSessionKey string
	// requestBytes is the longest response.create this connection sent and
	// inputTokens the input tokens its last finished turn reported: together
	// the conversation's size for the failover's size cap. A turn chained with
	// previous_response_id sends only its new input, so the reported usage
	// carries the size once the first turn has finished.
	requestBytes int64
	inputTokens  int64
	// pendingStarts parallels pending with when each response.create
	// arrived, and headFirstByte is when the upstream first answered the
	// turn in flight: the turn's latency for token usage.
	pendingStarts []time.Time
	headFirstByte time.Time
	turns         webSocketTurnGate
}

// noteUpstreamMessage marks the first upstream message of the turn in flight.
func (s *webSocketModelState) noteUpstreamMessage(now time.Time) {
	s.mu.Lock()
	if len(s.pendingStarts) > 0 && s.headFirstByte.IsZero() {
		s.headFirstByte = now
	}
	s.mu.Unlock()
}

// turnTiming is the turn in flight's time to first upstream message and its
// duration so far, from its response.create.
func (s *webSocketModelState) turnTiming(now time.Time) (ttfb time.Duration, ttfbOK bool, duration time.Duration, durationOK bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pendingStarts) == 0 || s.pendingStarts[0].IsZero() {
		return 0, false, 0, false
	}
	started := s.pendingStarts[0]
	if !s.headFirstByte.IsZero() {
		ttfb, ttfbOK = s.headFirstByte.Sub(started), true
	}
	return ttfb, ttfbOK, now.Sub(started), true
}

// turnSent is when the turn in flight was sent, now with none.
func (s *webSocketModelState) turnSent() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pendingStarts) == 0 {
		return time.Now()
	}
	return s.pendingStarts[0]
}

func (s *webSocketModelState) noteOutput(body []byte) {
	if !codexStreamVisibleOutput(body) {
		return
	}
	s.mu.Lock()
	s.outputForwarded = true
	if len(s.pendingBodies) > 0 {
		s.pendingBodies[0] = nil
	}
	s.mu.Unlock()
}

func (s *webSocketModelState) hasForwardedOutput() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.outputForwarded
}

func (s *webSocketModelState) admitTurn(body, head []byte) bool {
	model, ok := codexWebSocketTurnStart(body, head)
	if !ok {
		return true
	}
	if !s.turns.admit() {
		return false
	}
	tier := codexWebSocketRequestServiceTier(body)
	s.mu.Lock()
	if model == "" {
		model = s.model
	}
	s.pending = append(s.pending, model)
	s.pendingTiers = append(s.pendingTiers, tier)
	s.pendingBodies = append(s.pendingBodies, body)
	s.pendingStarts = append(s.pendingStarts, time.Now())
	s.requestBytes = max(s.requestBytes, int64(len(body)))
	s.mu.Unlock()
	return true
}

// currentTier is the service tier of the turn in flight.
func (s *webSocketModelState) currentTier() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pendingTiers) > 0 {
		return s.pendingTiers[0]
	}
	return ""
}

func (s *webSocketModelState) current() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pending) > 0 {
		return s.pending[0]
	}
	return s.model
}

// complete dequeues the finished turn and returns its release (finish).
func (s *webSocketModelState) complete() func() {
	s.mu.Lock()
	if len(s.pending) > 0 {
		s.pending = s.pending[1:]
	}
	if len(s.pendingTiers) > 0 {
		s.pendingTiers = s.pendingTiers[1:]
	}
	if len(s.pendingStarts) > 0 {
		s.pendingStarts = s.pendingStarts[1:]
	}
	if len(s.pendingBodies) > 0 {
		s.pendingBodies = s.pendingBodies[1:]
	}
	s.headFirstByte = time.Time{}
	s.outputForwarded = false
	s.regionRetriesUsed = 0
	s.mu.Unlock()
	return s.turns.finish()
}

// again is the response.create of the turn in flight, to go out once more, or nil
// where nothing has it whole.
func (s *webSocketModelState) again() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headFirstByte = time.Time{}
	if len(s.pendingBodies) > 0 {
		return s.pendingBodies[0]
	}
	return nil
}

// turnRetryable reports a region-retry turn in flight whose client has seen
// none of its output and whose retry budget is not spent, so the relay may
// replay it in another region without duplicating text.
func (s *webSocketModelState) turnRetryable() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pendingBodies) == 0 || s.pendingBodies[0] == nil || s.outputForwarded {
		return false
	}
	return s.regionRetry && s.regionRetriesUsed < codexWebSocketRegionRetries &&
		!codexWebSocketCreateChained(s.pendingBodies[0])
}

// codexWebSocketRegionRetries bounds the region retries of one turn: the
// client did not opt into an open-ended wait.
const codexWebSocketRegionRetries = 3

// spendRegionRetry takes one region retry of the turn in flight; false when
// the budget is spent.
func (s *webSocketModelState) spendRegionRetry() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.regionRetry || s.regionRetriesUsed >= codexWebSocketRegionRetries {
		return false
	}
	s.regionRetriesUsed++
	return true
}

func codexWebSocketRequestModelEvent(body []byte) (string, bool) {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil || !strings.EqualFold(stringField(event, "type"), "response.create") {
		return "", false
	}
	if model := session.NormalizeModel(stringField(event, "model")); model != "" {
		return model, true
	}
	response, _ := event["response"].(map[string]any)
	return session.NormalizeModel(stringField(response, "model")), true
}

func codexWebSocketResponseFinished(body []byte) bool {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return false
	}
	return codexWebSocketFinishingEventType(stringField(event, "type"))
}

func codexWebSocketFinishingEventType(eventType string) bool {
	switch strings.ToLower(eventType) {
	case "error", "response.completed", "response.failed", "response.incomplete", "response.done":
		return true
	default:
		return false
	}
}

// codexWebSocketTurnStart is codexWebSocketRequestModelEvent for a message that
// may not have been inspected. A nil body is one too large for the global
// inspect budget (webSocketMessageObserver); head is then its first bytes,
// which still name the event when its type comes early.
func codexWebSocketTurnStart(body, head []byte) (model string, ok bool) {
	if body == nil {
		return "", strings.EqualFold(webSocketEventType(head), "response.create")
	}
	return codexWebSocketRequestModelEvent(body)
}

// codexWebSocketTurnFinished is codexWebSocketResponseFinished in the same way.
func codexWebSocketTurnFinished(body, head []byte) bool {
	if body == nil {
		return codexWebSocketFinishingEventType(webSocketEventType(head))
	}
	return codexWebSocketResponseFinished(body)
}

// codexWebSocketTurnCompleted is codexWebSocketResponseCompleted for a message
// that may not have been inspected (codexWebSocketTurnFinished).
func codexWebSocketTurnCompleted(body, head []byte) bool {
	if body == nil {
		return strings.EqualFold(webSocketEventType(head), "response.completed")
	}
	return codexWebSocketResponseCompleted(body)
}

// A socketRefusal is what a message on a socket of OpenAI says of the turn that it ends.
type socketRefusal int

const (
	notRefused     socketRefusal = iota // or for the request's own fault, which the client has to hear
	refusedSpent                        // the account has met a limit, or its plan has no Codex
	refusedPausing                      // too many requests at once: the account serves again in a moment
	refusedNoRoom                       // the model is at capacity, or the provider has trouble
)

func codexSocketRefusal(body []byte) socketRefusal {
	var event map[string]any
	if json.Unmarshal(body, &event) != nil || codexChatGPTModelUnsupportedMap(event) {
		return notRefused
	}
	class, capacity := codexTurnFailure(body)
	code, message := codexFailureCodeAndMessage(event)
	passing := cmp.Or(code, codexFailureErrorType(event)) == "rate_limit_exceeded" && !usageLimitMessage(message)
	status, _ := numberField(event, "status")
	switch {
	case usageLimitMap(event), class == codexFailureQuota && !passing:
		return refusedSpent
	case class == codexFailureQuota, class == codexFailureServer && status == http.StatusTooManyRequests && !capacity:
		return refusedPausing
	case class == codexFailureServer:
		return refusedNoRoom
	}
	return notRefused
}

// codexSocketPoolFailed is codexOverloadFailure for a message on a socket: a status that is about the
// request or the login says nothing of the model's room, unless the message names that.
func codexSocketPoolFailed(body []byte) bool {
	var event struct{ Status int }
	_ = json.Unmarshal(body, &event)
	_, capacity := codexTurnFailure(body)
	return capacity || event.Status == 0 || codexEgressPoolFailed(event.Status)
}

// codexPauseNamed is how long the account pauses by the message that says so, 0 when it names no time. It is
// in a field, in the headers beside the error, or in the words, where Codex itself looks for it.
func codexPauseNamed(body []byte) time.Duration {
	var event map[string]any
	_ = json.Unmarshal(body, &event)
	if named := codexRetryHintMap(event, 0); named > 0 {
		return named
	}
	headers, _ := event["headers"].(map[string]any)
	for name := range headers {
		if seconds, ok := numberField(headers, name); ok && seconds > 0 && strings.EqualFold(name, "Retry-After") {
			return time.Duration(seconds * float64(time.Second))
		}
	}
	_, message := codexFailureCodeAndMessage(event)
	_, words, _ := strings.Cut(strings.ToLower(message), "try again in ")
	word, _, _ := strings.Cut(words, " ")
	word = strings.TrimRight(word, ".,")
	named, err := time.ParseDuration(word)
	if err != nil {
		named, _ = time.ParseDuration(word + "s") // "30 seconds"
	}
	return max(named, 0)
}

// webSocketEventType reads a JSON event's top-level "type" from the head of a
// message that may be cut short. It returns "" when the head is not a JSON
// object, or ends before the type does.
func webSocketEventType(head []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(head))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		if key, _ := token.(string); key == "type" {
			value, err := decoder.Token()
			if err != nil {
				return ""
			}
			eventType, _ := value.(string)
			return eventType
		}
		var skipped json.RawMessage
		if err := decoder.Decode(&skipped); err != nil {
			return ""
		}
	}
	return ""
}

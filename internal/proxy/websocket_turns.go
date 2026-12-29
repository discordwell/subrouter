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

// socketTurn is a turn that a client has sent and that is not answered to its end.
type socketTurn struct {
	model string
	tier  string // its service_tier: the capacity pool that a failure is marked in
	sent  time.Time
	// create is the message that began it, until its client has something of the answer, so that a refused
	// turn can go out again without the client. It is nil for one that was too large to be held whole, and
	// free gives its room back.
	create []byte
	free   func()
	// chained: it goes on from an answer that only its connection knows.
	chained bool
}

func (t *socketTurn) drop() {
	if t.free != nil {
		t.free()
	}
	t.create, t.free = nil, nil
}

type webSocketModelState struct {
	mu    sync.RWMutex
	model string
	// pending is the turns under way, the oldest first.
	pending []socketTurn
	// Voice events are not Responses turns. Pass their errors through without
	// replay, quota reroutes, or Responses token accounting.
	realtime bool
	// outputForwarded is set once the current response has sent the client
	// something it renders or records (codexStreamVisibleOutput). From then
	// on a failure must pass through: a new start would make Codex replay
	// response.create and duplicate the partial answer. Upstream #373.
	outputForwarded bool
	// regionRetry lets a connection that can dial other regions retry a
	// self-contained pre-output capacity turn in another region, up to
	// codexWebSocketRegionRetries times per turn (upstream #666).
	regionRetry       bool
	regionRetriesUsed int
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
	// headFirstByte is when the upstream first answered the turn in flight:
	// its latency for token usage.
	headFirstByte time.Time
	turns         webSocketTurnGate
	// answer is what OpenAI calls the answer under way, "" until it has begun, and past the one before it.
	// heard: the client knows how past ended. If not, past refused the turn in flight, which went out again.
	answer, past string
	heard        bool
	// refusedBy is the kind of message that did so, until the turn's next answer begins.
	refusedBy string
}

// head is the turn in flight, zero with none.
func (s *webSocketModelState) head() socketTurn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pending) == 0 {
		return socketTurn{}
	}
	return s.pending[0]
}

// noteUpstreamMessage marks the first upstream message of the turn in flight.
func (s *webSocketModelState) noteUpstreamMessage(now time.Time) {
	s.mu.Lock()
	if len(s.pending) > 0 && s.headFirstByte.IsZero() {
		s.headFirstByte = now
	}
	s.mu.Unlock()
}

// turnTiming is the turn in flight's time to first upstream message and its
// duration so far, from its response.create.
func (s *webSocketModelState) turnTiming(now time.Time) (ttfb time.Duration, ttfbOK bool, duration time.Duration, durationOK bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pending) == 0 {
		return 0, false, 0, false
	}
	started := s.pending[0].sent
	if !s.headFirstByte.IsZero() {
		ttfb, ttfbOK = s.headFirstByte.Sub(started), true
	}
	return ttfb, ttfbOK, now.Sub(started), true
}

// turnSent is when the turn in flight was sent, now with none.
func (s *webSocketModelState) turnSent() time.Time {
	if turn := s.head(); !turn.sent.IsZero() {
		return turn.sent
	}
	return time.Now()
}

// noteOutput is told of each message that the client gets.
func (s *webSocketModelState) noteOutput(e codexEvent) {
	if s.hasForwardedOutput() || !codexStreamVisibleOutput(e.body) {
		return
	}
	s.mu.Lock()
	s.outputForwarded = true
	if len(s.pending) > 0 {
		s.pending[0].drop()
	}
	s.mu.Unlock()
}

func (s *webSocketModelState) hasForwardedOutput() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.outputForwarded
}

// admitTurn takes note of a turn that the client begins, false for one that has to go
// to the process that comes after this one.
func (s *webSocketModelState) admitTurn(m *webSocketMessage) bool {
	turn, ok := codexTurnStart(m)
	if !ok {
		return true
	}
	if !s.turns.admit() {
		return false
	}
	turn.create, turn.free = m.keep()
	s.mu.Lock()
	if turn.model == "" {
		turn.model = s.model
	}
	s.pending = append(s.pending, turn)
	s.requestBytes = max(s.requestBytes, int64(len(m.body)))
	s.mu.Unlock()
	return true
}

// busy is whether a turn is under way.
func (s *webSocketModelState) busy() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pending) > 0
}

// currentTier is the service tier of the turn in flight.
func (s *webSocketModelState) currentTier() string { return s.head().tier }

func (s *webSocketModelState) current() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pending) > 0 {
		return s.pending[0].model
	}
	return s.model
}

// An answerOwner is the turn that a message of OpenAI is for.
type answerOwner int

const (
	turnInFlight answerOwner = iota // or no turn at all
	turnBefore                      // which its client takes for ended
	refusedTry                      // the turn in flight, before it went out again
	unknownTurn                     // one of these two
)

// whose tells the answers of a connection apart. They come one after another. Each begins with
// response.created, which names it, and its end names it too, though an "error" seldom does. An answer can
// have two ends, an "error" and then another one, but never two of a kind. response.metadata is about the turn.
func (s *webSocketModelState) whose(e codexEvent) answerOwner {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch part := strings.HasPrefix(e.kind, "response.") && e.kind != "response.metadata"; {
	case e.answer != "" && e.answer == s.past && s.heard:
		return turnBefore
	case e.answer != "" && e.answer == s.past:
		return refusedTry
	case e.kind == "response.created":
		s.answer, s.refusedBy = e.answer, ""
	case s.refusedBy == "", s.refusedBy == e.kind, !part && !e.ends():
	case !e.ends(): // the next answer has not begun
		return refusedTry
	case e.answer == "", s.past == "":
		return unknownTurn
	}
	return turnInFlight
}

// complete dequeues the turn that e ends and returns its release (finish).
func (s *webSocketModelState) complete(e codexEvent) func() {
	s.mu.Lock()
	if len(s.pending) > 0 {
		s.pending[0].drop()
		s.pending = s.pending[1:]
	}
	s.past, s.answer, s.heard, s.refusedBy = cmp.Or(e.answer, s.answer), "", true, ""
	s.headFirstByte = time.Time{}
	s.outputForwarded = false
	s.regionRetriesUsed = 0
	s.mu.Unlock()
	return s.turns.finish(e.became())
}

// ends lets go of every turn that is still under way when the socket closes.
func (s *webSocketModelState) ends() {
	s.mu.Lock()
	for i := range s.pending {
		s.pending[i].drop()
	}
	s.mu.Unlock()
	s.turns.releaseAll()
}

// again is the turn in flight, to go out once more after e refused it. only: no other turn is under way, whose
// answer would come first.
func (s *webSocketModelState) again(e codexEvent) (turn socketTurn, only bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.past, s.answer, s.heard, s.refusedBy = cmp.Or(e.answer, s.answer), "", false, e.kind
	s.headFirstByte = time.Time{}
	if len(s.pending) > 0 {
		turn = s.pending[0]
	}
	return turn, len(s.pending) == 1
}

// turnRetryable reports a region-retry turn in flight whose client has seen
// none of its output and whose retry budget is not spent, so the relay may
// replay it in another region without duplicating text.
func (s *webSocketModelState) turnRetryable() bool {
	turn := s.head()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return turn.create != nil && !turn.chained && !s.outputForwarded &&
		s.regionRetry && s.regionRetriesUsed < codexWebSocketRegionRetries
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

// codexTurnStart reads a message of the client that begins a turn.
func codexTurnStart(m *webSocketMessage) (turn socketTurn, ok bool) {
	if m.body == nil {
		return socketTurn{sent: time.Now()}, strings.EqualFold(webSocketEventType(m.head), "response.create")
	}
	type fields struct {
		Model    string `json:"model"`
		Tier     string `json:"service_tier"`
		Previous string `json:"previous_response_id"`
	}
	var event struct {
		Type string `json:"type"`
		fields
		Response fields `json:"response"` // where some clients put them
	}
	_ = json.Unmarshal(m.body, &event) // a field of another kind is as good as none
	first := func(x, y string) string { return strings.TrimSpace(cmp.Or(x, y)) }
	return socketTurn{
		model: cmp.Or(session.NormalizeModel(event.Model), session.NormalizeModel(event.Response.Model)),
		tier:  strings.ToLower(first(event.Tier, event.Response.Tier)),
		sent:  time.Now(), chained: first(event.Previous, event.Response.Previous) != "",
	}, strings.EqualFold(event.Type, "response.create")
}

// codexEvent is a message of OpenAI on a socket, read once for all who ask about it.
type codexEvent struct {
	body   []byte // nil for one that is not held whole
	kind   string // its type, in lower case
	answer string // the id of the answer that it is of, "" where it names none
	// fields is all of it, for one that may speak of a failure. The many pieces of an answer have none.
	fields map[string]any
}

func readCodexEvent(m *webSocketMessage) codexEvent {
	if m.body == nil {
		return codexEvent{kind: strings.ToLower(webSocketEventType(m.head))}
	}
	var event struct {
		Type     string `json:"type"`
		Of       string `json:"response_id"`
		Response struct {
			ID string `json:"id"`
		} `json:"response"`
	}
	_ = json.Unmarshal(m.body, &event)
	e := codexEvent{body: m.body, kind: strings.ToLower(event.Type), answer: cmp.Or(event.Response.ID, event.Of)}
	if piece := strings.HasPrefix(e.kind, "response.") && !e.ends(); !piece && !e.completes() {
		_ = json.Unmarshal(m.body, &e.fields)
	}
	return e
}

func (e codexEvent) completes() bool { return e.kind == "response.completed" }

// ends is whether it is the last one of its turn. One that is missed would hold up each later restart to
// its deadline (PATCHES §38).
func (e codexEvent) ends() bool {
	switch e.kind {
	case "error", "response.completed", "response.failed", "response.incomplete", "response.done":
		return true
	}
	return false
}

// A socketRefusal is what a message on a socket of OpenAI says of the turn that it ends.
type socketRefusal int

const (
	notRefused     socketRefusal = iota // or for the request's own fault, which the client has to hear
	refusedSpent                        // the account has met a limit, or its plan has no Codex
	refusedPausing                      // too many requests at once: the account serves again in a moment
	refusedNoRoom                       // the model is at capacity, or the provider has trouble
)

func (e codexEvent) refusal() socketRefusal {
	if e.fields == nil || codexChatGPTModelUnsupportedMap(e.fields) {
		return notRefused
	}
	class, capacity := codexTurnFailure(e.body)
	code, message := codexFailureCodeAndMessage(e.fields)
	passing := cmp.Or(code, codexFailureErrorType(e.fields)) == "rate_limit_exceeded" && !usageLimitMessage(message)
	switch {
	case usageLimitMap(e.fields), class == codexFailureQuota && !passing:
		return refusedSpent
	case class == codexFailureQuota, class == codexFailureServer && e.status() == http.StatusTooManyRequests && !capacity:
		return refusedPausing
	case class == codexFailureServer:
		return refusedNoRoom
	}
	return notRefused
}

// became is what became of the turn that e ends, for a new build's trial (trial.go).
func (e codexEvent) became() outcome {
	switch {
	case e.refusal() != notRefused, credentialUnauthorizedMap(e.fields), codexChatGPTModelUnsupportedMap(e.fields):
		return turnElsewhere
	case e.kind == "error", e.kind == "response.failed":
		return turnWrong
	}
	return turnServed
}

// status is the HTTP status that an error on a socket carries, 0 without one.
func (e codexEvent) status() int {
	status, _ := numberField(e.fields, "status")
	return int(status)
}

// poolFailed is codexOverloadFailure for a message on a socket: a status that is about the request or the
// login says nothing of the model's room, unless the message names that.
func (e codexEvent) poolFailed() bool {
	_, capacity := codexTurnFailure(e.body)
	return capacity || e.status() == 0 || codexEgressPoolFailed(e.status())
}

// pause is how long the account pauses by the message that says so, 0 when it names no time. It is
// in a field, in the headers beside the error, or in the words, where Codex itself looks for it.
func (e codexEvent) pause() time.Duration {
	if named := codexRetryHintMap(e.fields, 0); named > 0 {
		return named
	}
	headers, _ := e.fields["headers"].(map[string]any)
	for name := range headers {
		if seconds, ok := numberField(headers, name); ok && seconds > 0 && strings.EqualFold(name, "Retry-After") {
			return time.Duration(seconds * float64(time.Second))
		}
	}
	_, message := codexFailureCodeAndMessage(e.fields)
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

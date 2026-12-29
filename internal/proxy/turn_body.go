package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/pieces"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// A turn's request body is in memory once, and only while the turn may still
// have to send it again (PATCHES §152). keepTurnBody reads it, everything
// inside shares it (session.Body), and the first byte of the answer to the
// client lets it go: no hold, retry or failover sends a turn again after that.

// bodyLimitWithoutMemoryLimit is what all turns may keep when the process has
// no GOMEMLIMIT.
const bodyLimitWithoutMemoryLimit = 1 << 30

// helpWithoutMemoryLimit is what may stay of them for the chats' next turns then.
const helpWithoutMemoryLimit = 128 << 20

// bodyBudget bounds the bodies of all turns that have no answer yet, whatever
// they wait for: an upstream, a queue, a paused account or a hold. A process has
// one, in its Lifecycle.
type bodyBudget struct {
	mu    sync.Mutex
	limit int64
	kept  int64
	turns int
	// later is bodies that no turn needs any more. They may take help bytes, and no
	// more than the turns leave of the limit.
	later pieces.Kept
	help  int64
	// machine, when set, is what the memory limit of this process follows.
	machine *machineMemory
}

// machineMemory is why the limit of a process can be lower than its setting for a while.
// An update has two workers side by side, and the old one stays for as long as its answers
// go on. After three updates in seven minutes 275 MiB of a box of 4 GB were left, and it
// may not swap (2026-12-27).
type machineMemory struct {
	most  int64        // the setting
	spare int64        // what stays free for everybody
	left  func() int64 // what the machine could give now, 0 when that is not known
	asked time.Time
}

// LimitMemory sets the limit of this process, which its bodies go by too. The most that an int64 holds is none.
func (l *Lifecycle) LimitMemory(most int64) {
	if l == nil {
		debug.SetMemoryLimit(most)
		return
	}
	b := l.bodies
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine != nil {
		if b.machine.most == most {
			return // the limit may be lower now, where the machine is short
		}
		b.machine.most = most
	}
	debug.SetMemoryLimit(most)
	b.limit, b.help = bodyShares(most)
}

// FollowMemory has this process take less than its limit where the machine has less: it
// keeps less for later turns, and collects its garbage sooner. A tenth of the machine
// stays free. No turn is refused for it.
func (l *Lifecycle) FollowMemory(total int64, left func() int64) {
	if most := debug.SetMemoryLimit(-1); total > 0 {
		l.bodies.mu.Lock()
		l.bodies.machine = &machineMemory{most: most, spare: total / 10, left: left}
		l.bodies.mu.Unlock()
	}
}

// follow looks at the machine once a second at most, and when bodies come or go: only with
// them does this process grow by much. b.mu is held.
func (b *bodyBudget) follow() {
	m := b.machine
	if m == nil || m.most == math.MaxInt64 || time.Since(m.asked) < time.Second {
		return
	}
	m.asked = time.Now()
	left := m.left()
	if left <= 0 {
		return
	}
	use := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(use)
	own := int64(use[0].Value.Uint64() - use[1].Value.Uint64()) // what Go's limit is held against
	limit := min(m.most, max(m.most/4, own+left-m.spare))
	if was := debug.SetMemoryLimit(-1); limit != was && (limit == m.most || max(limit-was, was-limit) > m.most/50) {
		debug.SetMemoryLimit(limit)
		b.help = limit / 3
	}
}

// newBodyBudget goes by the limit that the process has now.
func newBodyBudget() *bodyBudget {
	limit, help := bodyShares(debug.SetMemoryLimit(-1))
	return &bodyBudget{limit: limit, help: help}
}

// bodyShares is what the bodies of a process with that limit may take. They get a third of
// it: the collector needs room for garbage beside them. With all of it full a
// daemon with 0.5 GB of its own stayed at 2,483 MiB of 2,500 (2026-12-27). What is only a
// help gets less where nobody has said what the machine can spare.
func bodyShares(most int64) (limit, help int64) {
	if most != math.MaxInt64 {
		return most / 3, most / 3
	}
	return bodyLimitWithoutMemoryLimit, helpWithoutMemoryLimit
}

// leaves drops what no turn needs, since each chat goes on at the next process, which
// needs the room.
func (b *bodyBudget) leaves() {
	b.later.Leave()
	debug.FreeOSMemory()
}

func (s Server) bodyBudget() *bodyBudget {
	if s.bodies != nil {
		return s.bodies
	}
	if s.Lifecycle != nil {
		return s.Lifecycle.bodies
	}
	return newBodyBudget()
}

// take reserves size bytes. A turn that finds nothing kept is always let in,
// so a body larger than the limit is served alone and not refused for ever.
func (b *bodyBudget) take(size int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.kept > 0 && b.kept+size > b.limit {
		return false
	}
	b.kept += size
	b.turns++
	return true
}

func (b *bodyBudget) add(size int64, turns int) {
	b.mu.Lock()
	b.kept += size
	b.turns += turns
	b.follow()
	b.later.Shrink(min(b.help, b.limit-b.kept))
	b.mu.Unlock()
}

func (b *bodyBudget) status() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return map[string]int64{"turns": int64(b.turns), "kept_bytes": b.kept, "limit_bytes": b.limit, "for_later_bytes": b.later.Bytes()}
}

// turnBodies is every body one turn keeps: the client's, and any rewrite of
// it (Fable to Opus). A nil turnBodies keeps nothing and charges nobody.
type turnBodies struct {
	budget *bodyBudget

	mu       sync.Mutex
	bodies   []*session.Body
	coming   *pieces.Coming
	reserved int64 // taken from the budget and not yet used by a body
	charged  int64
	counted  bool
	released bool
}

type turnBodiesKey struct{}

func turnBodiesFrom(ctx context.Context) *turnBodies {
	turn, _ := ctx.Value(turnBodiesKey{}).(*turnBodies)
	return turn
}

// reserve takes room for a body before a byte of it is read.
func (t *turnBodies) reserve(size int64) bool {
	if !t.budget.take(size) {
		return false
	}
	t.mu.Lock()
	t.reserved, t.charged, t.counted = size, size, true
	t.mu.Unlock()
	return true
}

func (t *turnBodies) keep(data []byte) *session.Body {
	body := session.NewBody(data)
	if t == nil {
		return body
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.released {
		return body
	}
	t.bodies = append(t.bodies, body)
	more := max(body.Size()-t.reserved, 0)
	t.reserved = max(t.reserved-body.Size(), 0)
	t.charged += more
	turns := 0
	if !t.counted {
		t.counted, turns = true, 1
	}
	t.budget.add(more, turns)
	return body
}

// helps notes a body that stays for the chat's next turn once this one is answered.
// Only now, when it has what is here of it, others make room for the turn: before,
// the oldest was often the very one that it goes on from.
func (t *turnBodies) helps(coming *pieces.Coming) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.coming = coming; t.released {
		coming.Close()
	}
	t.budget.add(0, 0)
}

func (t *turnBodies) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.released {
		return
	}
	t.released = true
	for _, body := range t.bodies {
		body.Release()
	}
	t.bodies = nil
	if t.coming != nil {
		t.coming.Close()
	}
	if t.counted {
		t.budget.add(-t.charged, -1)
	}
}

var errBodyTooLarge = fmt.Errorf("request body is larger than %d MiB", replayablePostMaxBodyBytes>>20)

// keepBody is r's whole body, read the first time the turn asks for it. A body
// that is too large is left as it was.
func keepBody(r *http.Request) (*session.Body, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	if body := session.BodyFrom(r.Body); body != nil {
		return body, nil
	}
	if r.ContentLength > replayablePostMaxBodyBytes {
		return nil, errBodyTooLarge
	}
	data, err := readBody(r.Body, r.ContentLength)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > replayablePostMaxBodyBytes {
		r.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(data), r.Body), Closer: r.Body}
		return nil, errBodyTooLarge
	}
	if err := r.Body.Close(); err != nil {
		return nil, err
	}
	body := turnBodiesFrom(r.Context()).keep(data)
	body.Attach(r)
	return body, nil
}

// readBody reads a body of a declared length into a buffer of that length:
// io.ReadAll throws away as many bytes again while its buffer grows.
func readBody(from io.Reader, length int64) ([]byte, error) {
	if length <= 0 {
		return io.ReadAll(io.LimitReader(from, replayablePostMaxBodyBytes+1))
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(from, data); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	// The end is read too: a transcript of the request waits for it.
	rest, err := io.ReadAll(io.LimitReader(from, replayablePostMaxBodyBytes+1-length))
	if err != nil {
		return nil, err
	}
	return append(data, rest...), nil
}

// replayedBody is the body getBody replays, without a copy when it is a kept
// one.
func replayedBody(ctx context.Context, getBody func() (io.ReadCloser, error)) (*session.Body, bool) {
	if getBody == nil {
		return nil, false
	}
	rc, err := getBody()
	if err != nil {
		return nil, false
	}
	if body := session.BodyFrom(rc); body != nil {
		return body, true
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, false
	}
	return turnBodiesFrom(ctx).keep(data), true
}

// keepsWholeBody is a request whose body is read before anything looks at it:
// one with JSON to inspect. The front reads what it carries itself. Any other body is
// kept only if a later step asks, and else streamed.
func (s Server) keepsWholeBody(r *http.Request) bool {
	if r.ContentLength <= 0 || r.ContentLength > replayablePostMaxBodyBytes {
		return false
	}
	return strings.Contains(r.Header.Get("Content-Type"), "json")
}

const (
	bodyMemoryReason     = "request_memory_full"
	bodyMemoryRetryAfter = "5"
)

// keepTurnBody wraps the provider proxy, outside the hold.
func (s Server) keepTurnBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A caller the proxy will refuse is refused with its body unread:
		// reading first would let anyone who can reach the listener make it
		// keep 128 MiB per request.
		caller, authorized := s.proxyCaller(r)
		if !authorized {
			next.ServeHTTP(w, r)
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			next.ServeHTTP(w, withRelayTurn(r))
			return
		}
		turn := &turnBodies{budget: s.bodyBudget()}
		defer turn.release()
		r = r.WithContext(context.WithValue(r.Context(), turnBodiesKey{}, turn))
		r = withRelayTurn(r)
		if brought := relayTurnOf(r.Context()); brought != nil {
			if brought.number != "" {
				turns := s.Lifecycle.turns
				if !turns.Come(brought.number) {
					w.Header().Set(relay.AgainHeader, "taken_back")
					http.Error(w, errTakenBack.Error(), http.StatusServiceUnavailable)
					return
				}
				defer turns.End(brought.number)
				brought.body.part = func() { turns.Part(brought.number) }
				brought.body.begin = func() bool { return turns.Begin(brought.number) }
			}
			brought.body.later, brought.body.caller = &turn.budget.later, caller.label+" "+r.Header.Get(ClientNameHeader)
			if brought.keptBack {
				brought.body.say = func(lacks string) {
					w.Header().Set(relay.LacksHeader, lacks)
					w.WriteHeader(http.StatusEarlyHints) // the 100 goes when the body is read
					w.Header().Del(relay.LacksHeader)
				}
			}
			// The relay's word for a packed body's length, which is reserved
			// and then allocated before a byte of it is unpacked.
			if r.ContentLength > replayablePostMaxBodyBytes {
				http.Error(w, errBodyTooLarge.Error(), http.StatusRequestEntityTooLarge)
				return
			}
			// Read when the turn is served here, and not at all when its
			// session goes to another box (PATCHES §153).
			if r.ContentLength > 0 && !turn.reserve(r.ContentLength) {
				s.refuseForBodyMemory(w, r)
				return
			}
			if r.ContentLength > 0 && !brought.keptBack {
				// It is on its way in any case. net/http hears that the agent has left only
				// once all of it is read, and a turn that waited for its account ran after
				// that for nobody.
				go brought.body.load()
			}
		} else if s.keepsWholeBody(r) {
			if !turn.reserve(r.ContentLength) {
				s.refuseForBodyMemory(w, r)
				return
			}
			if _, err := keepBody(r); err != nil {
				http.Error(w, "buffer retryable request body: "+err.Error(), http.StatusBadGateway)
				return
			}
		}
		next.ServeHTTP(&answerWriter{ResponseWriter: w, turn: turn}, r)
	})
}

// refuseForBodyMemory answers a turn there is no room for. A front brings it again, and
// Claude Code and Codex send a 503 again themselves. A body that is on its way is read and
// dropped first: net/http resets a connection whose upload it did not take, and the client
// would see the reset and not the answer.
func (s Server) refuseForBodyMemory(w http.ResponseWriter, r *http.Request) {
	if s.Logger != nil {
		status := s.bodyBudget().status()
		s.Logger.Warn("turn refused: the requests waiting for an answer fill the memory set aside for them",
			"path", r.URL.Path, "content_length", r.ContentLength,
			"turns", status["turns"], "kept_bytes", status["kept_bytes"], "limit_bytes", status["limit_bytes"])
	}
	if relayed := relayTurnOf(r.Context()); relayed == nil {
		_, _ = io.Copy(io.Discard, r.Body)
	} else {
		w.Header().Set(relay.AgainHeader, bodyMemoryReason)
		if !relayed.keptBack {
			_, _ = io.Copy(io.Discard, relayed.body.from)
		}
	}
	w.Header().Set("Retry-After", bodyMemoryRetryAfter)
	w.Header().Set(subrouterReasonHeader, bodyMemoryReason)
	http.Error(w, "subrouter: too many requests are waiting for an answer to keep this one in memory as well; send it again in a few seconds", http.StatusServiceUnavailable)
}

// answerWriter lets the turn's bodies go when the answer to the client starts.
type answerWriter struct {
	http.ResponseWriter
	turn *turnBodies
}

func (w *answerWriter) WriteHeader(status int) {
	if status >= http.StatusOK {
		w.turn.release()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *answerWriter) Write(p []byte) (int, error) {
	w.turn.release()
	return w.ResponseWriter.Write(p)
}

func (w *answerWriter) Flush() { _ = w.FlushError() }

func (w *answerWriter) FlushError() error {
	w.turn.release()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *answerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

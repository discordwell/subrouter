package proxy

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// errCodexWebSocketTurnRetry says an upstream Codex websocket turn failed
// for a server-side reason (capacity, overload) before the client saw any of
// its output, on a connection that can retry it in another egress region
// (upstream #666). The failure is not delivered and the client socket stays
// open: the relay replays the turn's response.create upstream itself.
// Closing 1012 instead would make Codex reconnect and print "continue (the
// model was at capacity)" once per failure. Upstream also replayed turns
// without a budget for clients on its autonomous retry policy (#505), which
// this fork does not port (PATCHES §27 declines client-held capacity waits).
var errCodexWebSocketTurnRetry = errors.New("codex websocket turn is retried behind the open client socket")

const (
	codexWebSocketTurnRetryBase = 500 * time.Millisecond
	codexWebSocketTurnRetryMax  = 30 * time.Second
)

// codexWebSocketTurnRetryDelay is the wait before the attempt'th replay:
// exponential from codexWebSocketTurnRetryBase, capped at
// codexWebSocketTurnRetryMax, jittered into its upper half so sessions that
// failed together do not replay together.
func codexWebSocketTurnRetryDelay(attempt int) time.Duration {
	d := codexWebSocketTurnRetryMax
	if attempt < 16 {
		d = min(codexWebSocketTurnRetryBase<<attempt, codexWebSocketTurnRetryMax)
	}
	return d/2 + rand.N(d/2+1)
}

func (s Server) webSocketTurnRetryDelay(attempt int) time.Duration {
	if s.codexWebSocketTurnRetryDelay != nil {
		return s.codexWebSocketTurnRetryDelay(attempt)
	}
	return codexWebSocketTurnRetryDelay(attempt)
}

// webSocketUpstreamLink is the upstream side of one proxied websocket. Data
// frames to the upstream are written through it so a region retry can
// resend a turn, or swap in a freshly dialed connection, without racing the
// client-to-upstream copy.
type webSocketUpstreamLink struct {
	mu     sync.Mutex
	conn   *websocket.Conn
	closed bool
	// done closes when the client side is finished; a retry waiting on a
	// backoff stops there.
	done chan struct{}
	// redial opens a new upstream connection on the same account, nil when
	// the connection has no region retry.
	redial func(context.Context) (*websocket.Conn, error)
	// region is the slot the current connection went out of; regional says
	// the dial could have gone elsewhere (codex_websocket_regions.go).
	region      int
	regional    bool
	rotate      bool
	regionTried map[int]struct{}
}

func newWebSocketUpstreamLink(conn *websocket.Conn) *webSocketUpstreamLink {
	return &webSocketUpstreamLink{conn: conn, done: make(chan struct{})}
}

func (l *webSocketUpstreamLink) current() *websocket.Conn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.conn
}

// write runs a write of a client's message on the connection. It holds the link, so that a
// turn that goes out again, or another connection, never comes in between. A message that broke
// off ends the link: whatever is written after it would make it look whole.
func (l *webSocketUpstreamLink) write(write func(*websocket.Conn) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return websocket.ErrCloseSent
	}
	err := write(l.conn)
	if err != nil {
		l.closed = true
		close(l.done)
	}
	return err
}

func (l *webSocketUpstreamLink) send(body []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return websocket.ErrCloseSent
	}
	return l.conn.WriteMessage(websocket.TextMessage, body)
}

// swap replaces the upstream connection; false (and conn closed) when the
// client already went away.
func (l *webSocketUpstreamLink) swap(conn *websocket.Conn) bool {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = conn.Close()
		return false
	}
	old := l.conn
	l.conn = conn
	l.mu.Unlock()
	_ = old.Close()
	return true
}

func (l *webSocketUpstreamLink) close() {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.done)
	}
	conn := l.conn
	l.mu.Unlock()
	_ = conn.Close()
}

// wait sleeps d unless the request or the client ends first.
func (l *webSocketUpstreamLink) wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-l.done:
		return false
	case <-timer.C:
		return true
	}
}

// retryCodexWebSocketTurn replays the turn in flight until it is accepted
// upstream, the client goes away, or the request ends. There is no attempt
// count. connAlive says the upstream connection survived the failure (it
// delivered a failure event), so the turn is resent on it; otherwise, or when
// a resend fails, the link redials the same account, which only a
// self-contained response.create survives. False means the turn cannot be
// retried here and the caller falls back to closing 1012.
func (s Server) retryCodexWebSocketTurn(ctx context.Context, link *webSocketUpstreamLink, modelState *webSocketModelState, agentType, sessionID, accountID string, connAlive bool) bool {
	turn, _ := modelState.again(codexEvent{}) // on another connection, which has nothing of the refused answer
	if turn.create == nil || link.redial == nil {
		return false
	}
	chained := turn.chained
	if modelState.regionRetry && chained {
		// Only the old connection holds the previous response, and the
		// client did not opt into waiting on it.
		return false
	}
	if connAlive && !chained && link.regional {
		// A self-contained turn that hit capacity redials out of the next
		// healthy region; a resend on the same socket stays in the region
		// that just refused it.
		link.requestRotate()
		connAlive = false
	}
	for attempt := 0; ; attempt++ {
		if !modelState.spendRegionRetry() {
			return false
		}
		if !link.wait(ctx, s.webSocketTurnRetryDelay(attempt)) {
			return false
		}
		if !connAlive {
			if chained {
				return false
			}
			conn, err := link.redial(ctx)
			if err != nil {
				if errors.As(err, new(webSocketRedialCredentialError)) {
					if s.Logger != nil {
						s.Logger.Warn("codex websocket turn retry hit a rejected credential; closing 1012 so the session reconnects",
							"agent", agentType, "session", sessionID, "account", accountID, "attempt", attempt, "error", err)
					}
					return false
				}
				if s.Logger != nil {
					s.Logger.Warn("codex websocket turn retry could not redial upstream; waiting",
						"agent", agentType, "session", sessionID, "account", accountID, "attempt", attempt, "error", err)
				}
				continue
			}
			if !link.swap(conn) {
				return false
			}
		}
		if err := link.send(turn.create); err != nil {
			connAlive = false
			continue
		}
		if s.Logger != nil {
			s.Logger.Info("codex websocket turn resent behind the open client socket",
				"agent", agentType, "session", sessionID, "account", accountID, "attempt", attempt, "redialed", !connAlive)
		}
		return true
	}
}

// webSocketRedialCredentialError is a redial the upstream refused with 401:
// the account's credential is dead, so retrying it cannot succeed.
type webSocketRedialCredentialError struct{ err error }

func (e webSocketRedialCredentialError) Error() string {
	return "upstream rejected the credential: " + e.err.Error()
}
func (e webSocketRedialCredentialError) Unwrap() error { return e.err }

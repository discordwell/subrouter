package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// silentAfter is how long a connection is kept on which the box confirms
// nothing. The box's kernel confirms, not its daemon, so a box that is only slow
// is waited for. A variable only so that a test can shrink it.
var silentAfter = time.Minute

const (
	dialTimeout = 5 * time.Second
	// A tailnet that is up answers at once.
	nearTimeout = 2 * time.Second
	// nearAgain is how long a tailnet address that failed is tried last.
	nearAgain = time.Minute
	// A box asks for the body once it has decided, which may take it a wait on
	// another box. After this the body is sent unasked.
	askTimeout = 15 * time.Second
	// The box closes a connection idle for 620 s. This side goes first.
	idleTimeout = 10 * time.Minute
	// A box that said nothing for quietAfter is asked whether it is there before
	// a turn goes to it: a stopped one may take the connection and the turn, and
	// never answer (PATCHES §122).
	quietAfter = time.Minute
	// unwatched is the longest gap between two looks at a box, or at this
	// machine's own way out, that belong together. After a longer one this
	// machine slept.
	unwatched = 2 * time.Minute
)

// Box is one machine as a front reaches it, or the daemon in this process.
type Box struct {
	Name string
	// Here is the daemon in this process. Nothing else but Pin and Used is set
	// then.
	Here http.Handler
	// Used is when the daemon in this process last served a chat that is still
	// on one of its accounts. Zero for none.
	Used func(agent, session string) time.Time
	Pin  string

	token     string
	base      *url.URL
	near      string // its tailnet address, tried first while onTailnet
	onTailnet func() bool
	transport *http.Transport
	fresh     *http.Transport // the same, with a new connection each time
	unpacks   atomic.Bool     // the box's build takes a compressed body
	downUntil atomic.Int64    // Relay's alone, Unix nanoseconds

	nearLast  atomic.Int64 // the tailnet address is tried last until then
	connected atomic.Int64 // when a new connection to it was last complete
	word      atomic.Int64 // when it last said anything on any connection
	asking    askOnce

	mu      sync.Mutex
	reached time.Time     // when it last answered
	since   time.Time     // the first failure of this silence, zero for none
	last    time.Time     // the latest one
	back    chan struct{} // closed when it answers again, nil while it does
	wrong   error         // what answers at its address is not this box
}

// At is where a box is, and how it knows this machine.
type At struct {
	Name, Address, Pin, Token string
	// Near is its tailnet address, host:port, and OnTailnet whether this machine
	// is on the tailnet now. The owner, 2026-11-19: "if I have Tailscale on, it
	// should prefer Tailscale".
	Near      string
	OnTailnet func() bool
}

// NewBox reaches a box over TLS. pinned is the policy that takes the
// certificate with one fingerprint and no other (proxy.PinnedTLSConfig).
func NewBox(at At, pinned func(fingerprint string) *tls.Config) (*Box, error) {
	base, err := url.Parse(strings.TrimSpace(at.Address))
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || strings.Trim(base.Path, "/") != "" || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("a box is https://host:port, not %q", at.Address)
	}
	pin := strings.ToLower(strings.TrimSpace(at.Pin))
	if len(pin) != 64 || strings.Trim(pin, "0123456789abcdef") != "" {
		return nil, fmt.Errorf("box %s: its certificate's fingerprint must be 64 hex characters (subrouter fingerprint prints it on the box)", base.Host)
	}
	base.Path = ""
	b := &Box{Name: at.Name, Pin: pin, token: at.Token, base: base, near: at.Near, onTailnet: at.OnTailnet}
	if b.Name == "" {
		b.Name = base.Host
	}
	config := pinned(pin)
	config.ServerName = base.Hostname()
	b.transport = &http.Transport{
		DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return b.dial(ctx, network, address, config)
		},
		ExpectContinueTimeout: askTimeout,
		// One connection per turn (HTTP/1.1): on one that is shared, a lost
		// packet of one turn's upload holds up every other turn.
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     idleTimeout,
		DisableCompression:  true,
		WriteBufferSize:     64 << 10,
	}
	b.fresh = b.transport.Clone()
	b.fresh.DisableKeepAlives = true
	return b, nil
}

// Know has the box take this machine by token.
func (b *Box) Know(token string) { b.token = token }

// ParseBox reads https://host:port#<certificate fingerprint>.
func ParseBox(address string, pinned func(fingerprint string) *tls.Config) (*Box, error) {
	at, pin, ok := strings.Cut(strings.TrimSpace(address), "#")
	if !ok {
		return nil, fmt.Errorf("a box is https://host:port#FINGERPRINT, not %q", address)
	}
	return NewBox(At{Address: at, Pin: pin}, pinned)
}

// dial opens a connection to the box, over the tailnet first while this machine
// is on it.
func (b *Box) dial(ctx context.Context, network, address string, config *tls.Config) (net.Conn, error) {
	public := func() (net.Conn, error) { return b.connect(ctx, network, address, dialTimeout, config, false) }
	near := func() (net.Conn, error) { return b.connect(ctx, network, b.near, nearTimeout, config, true) }
	if b.near == "" || !b.onTailnet() {
		return public()
	}
	if time.Now().UnixNano() < b.nearLast.Load() {
		conn, err := public()
		if err == nil || ctx.Err() != nil {
			return conn, err
		}
		if conn, nearErr := near(); nearErr == nil {
			b.nearLast.Store(0)
			return conn, nil
		}
		return nil, err
	}
	if conn, err := near(); err == nil || ctx.Err() != nil {
		return conn, err
	}
	conn, err := public()
	if err == nil {
		b.nearLast.Store(time.Now().Add(nearAgain).UnixNano())
	}
	return conn, err
}

func (b *Box) connect(ctx context.Context, network, address string, limit time.Duration, config *tls.Config, near bool) (net.Conn, error) {
	dialer := net.Dialer{Timeout: limit, Control: giveUpAfter(silentAfter),
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: silentAfter / 4, Interval: silentAfter / 4, Count: 3}}
	raw, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	conn := tls.Client(raw, config)
	shaking, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if err := conn.HandshakeContext(shaking); err != nil {
		_ = raw.Close()
		if ctx.Err() == nil && !lineFailed(err) {
			err = errWrongBox{err}
		}
		return nil, err
	}
	b.connected.Store(time.Now().UnixNano())
	return &boxConn{Conn: conn, box: b, near: near}, nil
}

// errWrongBox: something answers at the box's address, and it is not the box.
type errWrongBox struct{ error }

func (e errWrongBox) Unwrap() error { return e.error }

// lineFailed tells a connection that broke or fell silent from an answer.
func lineFailed(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || closedByTheBox(err) || errors.As(err, new(net.Error))
}

// closedByTheBox tells a closed connection from one on which the box fell
// silent (silentAfter): that box may be running the turn.
func closedByTheBox(err error) bool {
	// net.ErrClosed: net/http read the box's close first, and closed this end.
	for _, closed := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE, net.ErrClosed} {
		if errors.Is(err, closed) {
			return true
		}
	}
	// net/http has no name for a connection it saw closed while it was idle.
	return strings.Contains(err.Error(), "server closed idle connection")
}

var errLeftTailnet = errors.New("this machine is no longer on the tailnet")

// ownFailure is this machine having no way out: no route, no address. It says
// nothing about a box (PATCHES §54).
func ownFailure(err error) bool {
	for _, own := range []error{syscall.ENETUNREACH, syscall.ENETDOWN, syscall.EADDRNOTAVAIL, errLeftTailnet} {
		if errors.Is(err, own) {
			return true
		}
	}
	return false
}

// boxConn notes each word of the box. One over the tailnet takes nothing more
// once this machine has left it: the tunnel still looks open, and what is
// refused before its first byte goes out on another connection.
type boxConn struct {
	net.Conn
	box  *Box
	near bool
}

func (c *boxConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.box.word.Store(time.Now().UnixNano())
	}
	return n, err
}

func (c *boxConn) Write(p []byte) (int, error) {
	if c.near && !c.box.onTailnet() {
		return 0, errLeftTailnet
	}
	return c.Conn.Write(p)
}

// answered: the box is there. Whoever waits for it goes on.
func (b *Box) answered() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reached = time.Now()
	b.since, b.last, b.wrong = time.Time{}, time.Time{}, nil
	if b.back != nil {
		close(b.back)
		b.back = nil
	}
}

// failed: a try that began at began did not reach the box. It counts for nothing
// when the box has answered since.
func (b *Box) failed(began time.Time, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reached.After(began) {
		return
	}
	if b.back == nil {
		b.back = make(chan struct{})
	}
	if b.wrong = nil; errors.As(err, new(errWrongBox)) {
		b.wrong = err
		return
	}
	if ownFailure(err) {
		return
	}
	now := time.Now().Round(0) // the wall clock: a Mac's other one stops while it sleeps (PATCHES §54)
	if b.since.IsZero() || now.Sub(b.last) > unwatched {
		b.since = now
	}
	b.last = now
}

// awaited is nil while the box answers, and else closed once it does again.
func (b *Box) awaited() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.back
}

func (b *Box) failing() bool { return b.awaited() != nil }

func (b *Box) notOurs() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.wrong
}

// silence is the stretch in which the box was looked for and said nothing.
func (b *Box) silence() (since, last time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	since, last = b.since, b.last
	if word := time.Unix(0, b.word.Load()); !since.IsZero() && word.After(since) {
		since = word
	}
	return since, last
}

// quiet: nothing was heard of the box lately, so a turn should not be the first
// to find out.
func (b *Box) quiet() bool {
	return time.Since(time.Unix(0, b.word.Load())) > quietAfter
}

// ask is one question to the box whether it is there, over a connection that is
// open or a new one. Only the box's own answer counts, and a box that is
// leaving gives one too.
func (b *Box) ask(ctx context.Context, over http.RoundTripper, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, b.base.String()+"/_subrouter/ready", nil)
	if err != nil {
		return err
	}
	response, err := over.RoundTrip(request)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	_ = response.Body.Close()
	own := response.Header.Get(PackedHeader) != ""
	if b.unpacks.Store(own); !own && response.StatusCode != http.StatusOK {
		return fmt.Errorf("asked whether it is ready, it answered %s", response.Status)
	}
	return nil
}

// knock asks over a new connection, and notes what comes of it.
func (b *Box) knock(ctx context.Context) error {
	began := time.Now()
	err := b.ask(ctx, b.fresh, 2*dialTimeout)
	switch {
	case err == nil:
		b.answered()
	case ctx.Err() == nil:
		b.failed(began, err)
	}
	return err
}

// askOnce lets every turn that finds a box quiet wait for one question.
type askOnce struct {
	mu  sync.Mutex
	now *question
}

type question struct {
	done chan struct{}
	err  error
}

// there asks a box that has been quiet whether it is there. An open connection
// that gives no answer may have died alone, so a new one decides.
func (b *Box) there(ctx context.Context) error {
	if !b.quiet() {
		return nil
	}
	b.asking.mu.Lock()
	q := b.asking.now
	if q == nil {
		q = &question{done: make(chan struct{})}
		b.asking.now = q
		// On its own clock: a client that leaves ends its own wait alone.
		go func() {
			if b.ask(context.Background(), b.transport, nearTimeout) == nil {
				b.answered()
			} else {
				b.transport.CloseIdleConnections()
				q.err = b.knock(context.Background())
			}
			b.asking.mu.Lock()
			b.asking.now = nil
			b.asking.mu.Unlock()
			close(q.done)
		}()
	}
	b.asking.mu.Unlock()
	select {
	case <-q.done:
		return q.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

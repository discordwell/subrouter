package relay

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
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
	// A tailnet that is up answers at once, and so does an open connection.
	nearTimeout = 2 * time.Second
	// nearAgain is how long a tailnet address that failed is tried last.
	nearAgain = time.Minute
	// A box asks for the body once it has decided, which may take it a wait on
	// another box. Nothing leaves before that, for as long as a turn may wait.
	askTimeout = DefaultWait
	// The box closes a connection idle for 620 s. This side goes first.
	idleTimeout = 10 * time.Minute
)

// ThisMachine is the name of the daemon in the front's process. No box can have
// it.
const ThisMachine = "(this machine)"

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
	dialTCP   func(ctx context.Context, network, address string) (net.Conn, error)
	transport *http.Transport
	fresh     *http.Transport // the same, with a new connection each time
	unpacks   atomic.Bool     // the box's build takes a compressed body
	joins     atomic.Bool     // and one in pieces

	refusal *Refusal // what it says of this machine's token

	nearLast atomic.Int64 // the tailnet address is tried last until then
	heard    atomic.Int64 // when it last said anything on any connection

	mu      sync.Mutex
	silence *silence      // nil while the box is there (watch.go)
	counted Silence       // zero once it answers
	looking chan struct{} // closed once the look under way has ended, nil for none
}

// At is where a box is, and how it knows this machine.
type At struct {
	Name, Address, Pin, Token string
	// Near is its tailnet address, host:port, and OnTailnet whether this machine
	// is on the tailnet now. The owner, 2026-11-19: "if I have Tailscale on, it
	// should prefer Tailscale".
	Near      string
	OnTailnet func() bool
	// Refusal is where the daemon in this process keeps what the box says of this
	// machine's token, nil without one.
	Refusal *Refusal
}

// NewBox reaches a box over TLS. pinned is the policy that takes the
// certificate with one fingerprint and no other (proxy.PinnedTLSConfig). A box without a pin
// has a certificate that an authority vouches for, or a plain http address, which config.json
// allows on this machine and on the tailnet alone. Its address stands for it then.
func NewBox(at At, pinned func(fingerprint string) *tls.Config) (*Box, error) {
	base, err := url.Parse(strings.TrimSpace(at.Address))
	unpinned := err == nil && at.Pin == ""
	if unpinned {
		sum := sha256.Sum256([]byte(base.Scheme + "://" + base.Host))
		at.Pin = hex.EncodeToString(sum[:])
	}
	if err != nil || base.Scheme != "https" && !(unpinned && base.Scheme == "http") || base.Host == "" || base.User != nil || strings.Trim(base.Path, "/") != "" || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("a box is https://host:port, not %q", at.Address)
	}
	pin := strings.ToLower(strings.TrimSpace(at.Pin))
	if len(pin) != 64 || strings.Trim(pin, "0123456789abcdef") != "" {
		return nil, fmt.Errorf("box %s: its certificate's fingerprint must be 64 hex characters (subrouter fingerprint prints it on the box)", base.Host)
	}
	base.Path = ""
	b := &Box{Name: at.Name, Pin: pin, token: at.Token, base: base, near: at.Near, onTailnet: at.OnTailnet, refusal: at.Refusal}
	if b.refusal == nil {
		b.refusal = &Refusal{}
	}
	if b.Name == "" {
		b.Name = base.Host
	}
	b.dialTCP = (&net.Dialer{Control: giveUpAfter(silentAfter),
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: silentAfter / 4, Interval: silentAfter / 4, Count: 3}}).DialContext
	config := pinned(pin)
	config.ServerName = base.Hostname()
	if base.Scheme == "http" {
		config = nil
	} else if unpinned {
		config = &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, ServerName: base.Hostname()}
	} else if check := config.VerifyPeerCertificate; check != nil {
		config.VerifyPeerCertificate = func(raw [][]byte, chains [][]*x509.Certificate) error {
			if err := check(raw, chains); err != nil {
				return errWrongBox{err}
			}
			return nil
		}
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		return b.dial(ctx, network, address, config)
	}
	b.transport = &http.Transport{
		DialContext:           dial,
		DialTLSContext:        dial,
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

// Do sends the box a turn of a client that can reach this machine and not that
// box, over the front's own connections. The answer has all the time that it
// needs: a connection ends when the box's machine confirms nothing.
func (b *Box) Do(request *http.Request) (*http.Response, error) {
	request.GetBody = nil // with one net/http would send some turns again
	return b.transport.RoundTrip(request)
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
	dialing, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	raw, err := b.dialTCP(dialing, network, address)
	if err != nil {
		return nil, err
	}
	if config == nil {
		return &boxConn{Conn: raw, box: b, near: near}, nil
	}
	conn := tls.Client(raw, config)
	shaking, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if err := conn.HandshakeContext(shaking); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return &boxConn{Conn: conn, box: b, near: near}, nil
}

// errWrongBox: what answers at the box's address showed another certificate.
// Any other handshake that fails is a line that broke, as in a restart.
type errWrongBox struct{ error }

func (e errWrongBox) Unwrap() error { return e.error }

var errLeftTailnet = errors.New("this machine is no longer on the tailnet")

// ownFailure is this machine having no way out: no route, no address. It never
// counts against a box (PATCHES §54).
func ownFailure(err error) bool {
	return errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.ENETDOWN) || errors.Is(err, syscall.EADDRNOTAVAIL)
}

// boxConn notes each word of the box. One over the tailnet takes nothing more
// once this machine has left it: the tunnel still looks open, and what is
// refused before its first byte goes out on another connection.
type boxConn struct {
	net.Conn
	box    *Box
	near   bool
	heard  atomic.Int64           // when the box last spoke on it
	worker atomic.Pointer[string] // the process at its other end, nil until it has said so
}

func (c *boxConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		now := time.Now().UnixNano()
		c.heard.Store(now)
		c.box.heard.Store(now)
	}
	return n, err
}

func (c *boxConn) Write(p []byte) (int, error) {
	if c.near && !c.box.onTailnet() {
		return 0, errLeftTailnet
	}
	return c.Conn.Write(p)
}

// ask is one question to the box whether it is there. Only its own answer
// counts, and a box that is leaving gives one too.
func (b *Box) ask(ctx context.Context, over http.RoundTripper) error {
	_, err := b.question(ctx, over, "")
	return err
}

// takesPacked learns from the head of its answer how the box takes a long body.
func (b *Box) takesPacked(header http.Header) bool {
	how := header.Get(PackedHeader)
	b.unpacks.Store(how != "")
	b.joins.Store(how == PackedPieces)
	return how != ""
}

// question is ask with one about a turn beside it (HasHeader).
func (b *Box) question(ctx context.Context, over http.RoundTripper, has string) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	var conn *boxConn
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(got httptrace.GotConnInfo) { conn, _ = got.Conn.(*boxConn) }})
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, b.base.String()+"/_subrouter/ready", nil)
	if err != nil {
		return nil, err
	}
	if has != "" {
		request.Header.Set(HasHeader, has)
		request.Header.Set("Authorization", "Bearer "+b.token)
	}
	response, err := over.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if conn != nil {
		conn.noteWorker(response.Header)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	if !b.takesPacked(response.Header) && response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("asked whether it is ready, it answered %s", response.Status)
	}
	return response.Header, nil
}

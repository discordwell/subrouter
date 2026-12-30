package relay

import (
	"cmp"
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
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/config"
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
	// IdleTimeout ends a connection that nobody uses. A box keeps one for longer
	// (workerIdleTimeout in cmd/subrouter), so this side goes first.
	IdleTimeout = 10 * time.Minute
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

	token     atomic.Pointer[string]
	base      *url.URL
	near      string      // its tailnet address, tried first while onTailnet
	onTailnet func() bool // never nil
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
	// Near is its tailnet IP, which is dialed on the port of Address. The owner,
	// 2026-11-19: "if I have Tailscale on, it should prefer Tailscale".
	Near string
	// NearAlone goes there and nowhere else, for who asks whether that way works.
	NearAlone bool
	// OnTailnet is whether this machine is on the tailnet now, nil for never. Without
	// it nothing goes to Near, nor by plain http to any other machine.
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
	b := &Box{Name: at.Name, Pin: pin, base: base, onTailnet: at.OnTailnet, refusal: at.Refusal}
	b.Know(at.Token)
	if b.refusal == nil {
		b.refusal = &Refusal{}
	}
	if at.Near != "" {
		b.near = net.JoinHostPort(at.Near, cmp.Or(base.Port(), map[string]string{"https": "443", "http": "80"}[base.Scheme]))
	}
	if b.onTailnet == nil {
		b.onTailnet = func() bool { return false }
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
	if at.NearAlone {
		dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return b.connect(ctx, network, b.near, nearTimeout, config, true)
		}
	}
	b.transport = &http.Transport{
		DialContext:           dial,
		DialTLSContext:        dial,
		ExpectContinueTimeout: askTimeout,
		// One connection per turn (HTTP/1.1): on one that is shared, a lost
		// packet of one turn's upload holds up every other turn.
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     IdleTimeout,
		DisableCompression:  true,
		WriteBufferSize:     64 << 10,
	}
	b.fresh = b.transport.Clone()
	b.fresh.DisableKeepAlives = true
	return b, nil
}

// Know has the box take this machine by token, from the next request on.
func (b *Box) Know(token string) { b.token.Store(&token) }

func (b *Box) shows() string {
	if token := b.token.Load(); token != nil {
		return *token
	}
	return ""
}

// ParseBox reads https://host:port#<certificate fingerprint>.
func ParseBox(address string, pinned func(fingerprint string) *tls.Config) (*Box, error) {
	at, pin, ok := strings.Cut(strings.TrimSpace(address), "#")
	if !ok {
		return nil, fmt.Errorf("a box is https://host:port#FINGERPRINT, not %q", address)
	}
	return NewBox(At{Address: at, Pin: pin}, pinned)
}

// dial opens a connection to the box, over the tailnet first while this machine is on it. The
// public way begins beside it once the tailnet has failed or has said nothing for nearTimeout,
// and the first that is through counts: a tunnel can take a connection and stay silent, and a
// box that is only slow gets through on either. After that the public way comes first for a while.
func (b *Box) dial(ctx context.Context, network, address string, config *tls.Config) (net.Conn, error) {
	if b.near == "" || !b.onTailnet() {
		return b.connect(ctx, network, address, dialTimeout, config, false)
	}
	ctx, over := context.WithCancel(ctx)
	defer over()
	type way struct {
		conn net.Conn
		err  error
		near bool
	}
	var won atomic.Bool
	ended := make(chan way, 2)
	try := func(near bool) {
		at, limit := address, dialTimeout
		if near {
			at, limit = b.near, nearTimeout
		}
		conn, err := b.connect(ctx, network, at, limit, config, near)
		if err == nil && !won.CompareAndSwap(false, true) {
			_ = conn.Close()
			return
		}
		ended <- way{conn, err, near}
	}
	nearFirst := time.Now().UnixNano() >= b.nearLast.Load()
	go try(nearFirst)
	late := time.After(nearTimeout)
	var failure error
	for tried, failed := 1, 0; failed < tried; {
		select {
		case <-late:
		case w := <-ended:
			if w.err == nil {
				if w.near {
					b.nearLast.Store(0)
				} else if nearFirst {
					b.nearLast.Store(time.Now().Add(nearAgain).UnixNano())
				}
				return w.conn, nil
			}
			if failed++; failure == nil || !w.near {
				failure = w.err
			}
		}
		if tried == 1 && ctx.Err() == nil {
			tried = 2
			go try(!nearFirst)
		}
	}
	return nil, failure
}

func (b *Box) connect(ctx context.Context, network, address string, limit time.Duration, config *tls.Config, near bool) (net.Conn, error) {
	dialing, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	raw, err := b.dialTCP(dialing, network, address)
	if err != nil {
		return nil, err
	}
	if config == nil {
		tunnel, err := b.inTheClear(raw)
		if err != nil {
			_ = raw.Close()
			return nil, err
		}
		return &boxConn{Conn: raw, box: b, near: tunnel}, nil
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

// inTheClear is whether a connection without TLS goes through the tailnet's tunnel, which
// encrypts it, and an error for one that may carry nothing: plain http goes to this machine
// and through the tunnel alone (2026-09-29). While Tailscale is up, this machine takes an
// answer from one of its addresses through its interface only. The connection says where it
// went, whatever name was dialed, and nothing has been sent by then.
func (b *Box) inTheClear(conn net.Conn) (tunnel bool, err error) {
	at, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
	ip := at.Addr().Unmap().WithZone("")
	switch {
	case ip.IsLoopback():
		return false, nil
	case !config.TailscaleAddress(ip.String()):
		return false, errors.New("plain http goes only to this machine or over Tailscale")
	case !b.onTailnet():
		return false, errors.New("plain http goes there over Tailscale alone, and this machine has no Tailscale address (one in fd7a:115c:a1e0::/48) now")
	}
	return true, nil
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
	near   bool                   // through the tailnet's tunnel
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
		request.Header.Set("Authorization", "Bearer "+b.shows())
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

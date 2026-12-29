//go:build edge

package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"runtime"
)

// memNet is the network of one made-up world. Each machine has an address, and names lead to the providers.
type memNet struct {
	mu        sync.Mutex
	names     map[string]string // host name -> address
	owner     map[string]int32  // address -> machine
	listeners map[string]*memListener
	conns     map[*memConn]bool
	port      int
	made      int   // connections, twice
	between   int64 // bytes that machines have sent each other
	// away says what a dial from one machine to an address gets. A nil function means that the way is open.
	away func(from int32, name string) error
	// lag is how long a thin line takes for a kilobyte.
	lag func(from int32, name string) time.Duration
	// heard is when a machine last got something from another one, on whichever connection.
	heard   map[string]time.Time
	unknown func(name string) // hears of each name that somebody looks for and nobody has
	// passes is asked about each packet between two machines, and one that it does not let through breaks its connection.
	passes func(from int32, name string) bool
}

// private is how an address begins in the network that Tailscale makes between somebody's machines.
const private = "100.64.0."

// errSilent is a way on which every packet is lost: nothing fails, and nothing answers.
var errSilent = fmt.Errorf("silent")

// errTakes is a machine that is stopped behind an address which still takes connections.
var errTakes = fmt.Errorf("it takes connections and never answers")

// errBreaks is a way on which each new connection is made and then reset, before a word was said on it.
var errBreaks = fmt.Errorf("its connections break")

func newMemNet() *memNet {
	return &memNet{names: map[string]string{}, owner: map[string]int32{}, listeners: map[string]*memListener{}, conns: map[*memConn]bool{}, heard: map[string]time.Time{}, port: 40000}
}

func (n *memNet) address(machine int32) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	for ip, m := range n.owner {
		if m == machine && !strings.HasPrefix(ip, private) {
			return ip
		}
	}
	return "127.0.0.1"
}

// sockets counts the Unix sockets that this process has bound, and workFolder is where it works. It is read here, since a goroutine of a
// made-up machine that asks gets that machine's settings, which name none.
var (
	sockets    atomic.Int64
	workFolder = os.Getenv("EDGE_WORK")
)

// socketAt is who listens at a Unix socket: its file. Whoever renames the file takes the listener along, and a file whose
// listener has gone refuses.
func socketAt(path string) (string, error) {
	var file syscall.Stat_t
	err := syscall.Stat(path, &file)
	return fmt.Sprint("socket ", file.Ino), err
}

// listenUnix binds a real socket, since the program looks at the file, and answers there itself. It binds in a folder with a
// short path, for a socket's may have 104 bytes.
func (n *memNet) listenUnix(path string) (net.Listener, error) {
	l := &memListener{n: n, conns: make(chan net.Conn), done: make(chan struct{}), at: path, unix: true}
	short := filepath.Join(workFolder, fmt.Sprintf("s%d.%d", os.Getpid(), sockets.Add(1)))
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		err = syscall.Bind(fd, &syscall.SockaddrUnix{Name: short})
		_ = syscall.Close(fd)
	}
	if err == nil {
		err = syscall.Rename(short, path)
	}
	file, statErr := socketAt(path)
	if err = errors.Join(err, statErr); err != nil {
		return nil, &net.OpError{Op: "listen", Net: "unix", Err: err}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.listeners[file] = l
	return l, nil
}

func (n *memNet) dialUnix(ctx context.Context, path string) (net.Conn, error) {
	fail := func(err error) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Addr: text(path), Err: err}
	}
	file, err := socketAt(path)
	if err != nil {
		return fail(err)
	}
	n.mu.Lock()
	l := n.listeners[file]
	n.mu.Unlock()
	if l == nil {
		return fail(syscall.ECONNREFUSED)
	}
	at := &net.UnixAddr{Name: path, Net: "unix"}
	a, b := newPipe(), newPipe()
	from := runtime.EdgeMachine()
	near := &memConn{n: n, r: a, w: b, from: from, within: true, local: &net.UnixAddr{Net: "unix"}, remote: at}
	far := &memConn{n: n, r: b, w: a, from: from, within: true, local: at, remote: &net.UnixAddr{Net: "unix"}, by: l}
	if err := n.offer(ctx, l, near, far); err != nil {
		return fail(err)
	}
	return near, nil
}

// offer hands a new connection to who listens, and counts both its ends.
func (n *memNet) offer(ctx context.Context, l *memListener, near, far *memConn) error {
	select {
	case l.conns <- far:
	case <-l.done:
		return syscall.ECONNREFUSED
	case <-ctx.Done():
		return ctx.Err()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.made += 2
	near.number, far.number = n.made, n.made+1
	n.conns[near], n.conns[far] = true, true
	return nil
}

// Addrs is the addresses of the machine that asks. In a tailnet it has one that only Tailscale gives out.
func (n *memNet) Addrs() (all []net.Addr) {
	from := runtime.EdgeMachine()
	n.mu.Lock()
	defer n.mu.Unlock()
	if from > 0 && n.owner[fmt.Sprint(private, from)] == from {
		all = append(all, &net.IPNet{IP: net.ParseIP(fmt.Sprintf("fd7a:115c:a1e0::%d", from)), Mask: net.CIDRMask(128, 128)})
	}
	return all
}

func (n *memNet) Listen(network, address string) (net.Listener, error) {
	if network == "unix" {
		return n.listenUnix(address)
	}
	if !strings.HasPrefix(network, "tcp") {
		return nil, &net.OpError{Op: "listen", Net: network, Err: syscall.EAFNOSUPPORT}
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	m := runtime.EdgeMachine()
	l := &memListener{n: n, conns: make(chan net.Conn), done: make(chan struct{}), at: address}
	n.mu.Lock()
	defer n.mu.Unlock()
	everywhere := host == "" || host == "0.0.0.0" || host == "::"
	for ip, owner := range n.owner {
		if owner == m && (everywhere || host == ip) {
			n.listeners[ip+":"+port] = l // a new worker takes the door over from the one before it
		}
	}
	if everywhere || strings.HasPrefix(host, "127.") || host == "localhost" {
		n.listeners[fmt.Sprintf("%d/%s", m, port)] = l
	}
	return l, nil
}

func (n *memNet) Dial(ctx context.Context, d *net.Dialer, network, address string) (net.Conn, error) {
	if d.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.Timeout)
		defer cancel()
	}
	fail := func(err error) (net.Conn, error) {
		if err == context.DeadlineExceeded {
			err = net.EdgeTimeout
		}
		return nil, &net.OpError{Op: "dial", Net: "tcp", Addr: text(address), Err: err}
	}
	if network == "unix" {
		return n.dialUnix(ctx, address)
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fail(err)
	}
	from := runtime.EdgeMachine()
	n.mu.Lock()
	ip, named := n.names[host]
	if !named {
		ip = host
	}
	for name, at := range n.names {
		if at == ip {
			host = name
		}
	}
	local := strings.HasPrefix(ip, "127.") || ip == "localhost"
	key := ip + ":" + port
	if local {
		key = fmt.Sprintf("%d/%s", from, port)
	}
	l, away := n.listeners[key], n.away
	n.port++
	mine := net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: n.port}
	n.mu.Unlock()
	takes, breaks := false, false
	if !local {
		mine.IP = net.ParseIP(n.address(from))
		if strings.HasPrefix(ip, private) {
			mine.IP = net.ParseIP(fmt.Sprint(private, from))
		}
		if away != nil {
			switch err := away(from, host); err {
			case nil:
			case errTakes, errBreaks:
				takes, breaks = true, err == errBreaks
			case errSilent:
				<-ctx.Done()
				return fail(ctx.Err())
			default:
				if dns, ok := err.(*net.DNSError); ok && !named {
					_ = dns // an address needs no lookup, but its way is as dead
					return fail(syscall.ENETUNREACH)
				}
				return fail(err)
			}
		}
		if net.ParseIP(ip) == nil {
			if n.unknown != nil {
				n.unknown(host)
			}
			return fail(&net.DNSError{Err: "no such host", Name: host, IsNotFound: true})
		}
	}
	if l == nil && !takes {
		return fail(syscall.ECONNREFUSED)
	}
	theirs := net.TCPAddr{IP: net.ParseIP(ip), Port: 0}
	fmt.Sscan(port, &theirs.Port)
	a, b := newPipe(), newPipe()
	if !local && n.lag != nil {
		a.lag = n.lag(from, host)
		b.lag = a.lag
	}
	if takes {
		near := &memConn{n: n, r: a, w: b, from: from, to: host, local: &mine, remote: &theirs}
		a.lose(!breaks)
		b.lose(!breaks)
		return near, nil
	}
	near := &memConn{n: n, r: a, w: b, from: from, to: host, within: local, local: &mine, remote: &theirs}
	far := &memConn{n: n, r: b, w: a, from: from, to: host, within: local, local: &theirs, remote: &mine, by: l}
	near.gives, near.limited = givesUp(d)
	far.gives, _ = givesUp(&net.Dialer{})
	if err := n.offer(ctx, l, near, far); err != nil {
		return fail(err)
	}
	return near, nil
}

// listener is who answers at an address of a machine's own.
func (n *memNet) listener(machine int32, address string) *memListener {
	_, port, _ := net.SplitHostPort(address)
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.listeners[fmt.Sprintf("%d/%s", machine, port)]
}

// connected reports whether anybody still has a connection to l.
func (n *memNet) connected(l *memListener) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for c := range n.conns {
		if c.by == l {
			return true
		}
	}
	return false
}

// lose ends the connections that a machine opened to others: with a reset, or in silence, as when its lid was closed.
func (n *memNet) lose(from int32, to string, silent bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	// In the order in which they were made: a map with pointers in it has another order in each process.
	for _, c := range slices.SortedFunc(maps.Keys(n.conns), func(a, b *memConn) int { return a.number - b.number }) {
		if c.from == from && !c.within && (to == "" || strings.HasPrefix(c.to, to)) {
			c.r.lose(silent)
			c.w.lose(silent)
			delete(n.conns, c)
			if silent {
				c.dies(c.gives)
			}
		}
	}
}

// crawls makes what comes back on the connections that a machine has to another one slow from now on: a kilobyte takes
// this long. What it sends arrives as before.
func (n *memNet) crawls(from int32, to string, lag time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for c := range n.conns {
		if c.from == from && !c.within && c.to == to && c.by == nil {
			c.r.mu.Lock()
			c.r.lag = lag
			c.r.mu.Unlock()
		}
	}
}

// holdsUp keeps what a machine sends on the connections that it has to another one on the way for a while, as a network
// does that changes its route. New connections are not affected.
func (n *memNet) holdsUp(from int32, to string, d time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for c := range n.conns {
		if c.from == from && !c.within && c.to == to && c.by == nil {
			c.w.mu.Lock()
			c.w.stuck = time.Now().Add(d)
			c.w.mu.Unlock()
		}
	}
}

// givesUp is how long the system lets a connection be silent that this dialer made: its keep-alive, by Go's defaults.
func givesUp(d *net.Dialer) (silent time.Duration, limited bool) {
	switch k := d.KeepAliveConfig; {
	case k.Enable:
		return k.Idle + time.Duration(k.Count)*k.Interval, d.Control != nil
	case d.KeepAlive < 0:
		return 100 * time.Hour, false
	case d.KeepAlive > 0:
		return 10 * d.KeepAlive, d.Control != nil
	}
	return 10 * 15 * time.Second, d.Control != nil
}

// dies ends a silent connection as the system does. While something that was sent on it is not confirmed, Linux goes on
// sending it for a quarter of an hour, unless the program set a limit.
func (c *memConn) dies(after time.Duration) {
	const sending = 15 * time.Minute
	end := func() { c.r.fail(syscall.ETIMEDOUT); c.w.fail(syscall.ETIMEDOUT) }
	first := min(after, sending)
	time.AfterFunc(first, func() {
		switch waits := !c.limited && c.w.unconfirmed(); {
		case waits && first < sending:
			time.AfterFunc(sending-first, end)
		case !waits && first < after:
			time.AfterFunc(after-first, end)
		default:
			end()
		}
	})
}

type text string

func (text) Network() string  { return "tcp" }
func (t text) String() string { return string(t) }

type memListener struct {
	n     *memNet
	at    string
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
	unix  bool
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() {
		close(l.done)
		l.n.mu.Lock()
		defer l.n.mu.Unlock()
		for at, now := range l.n.listeners {
			if now == l {
				delete(l.n.listeners, at)
			}
		}
	})
	return nil
}

func (l *memListener) Addr() net.Addr {
	if l.unix {
		return &net.UnixAddr{Name: l.at, Net: "unix"}
	}
	host, port, _ := net.SplitHostPort(l.at)
	a := &net.TCPAddr{IP: net.ParseIP(host)}
	fmt.Sscan(port, &a.Port)
	return a
}

// memPipe is one direction of a connection. It holds as much as a socket's buffers do.
type memPipe struct {
	mu             sync.Mutex
	cond           *sync.Cond
	buf            []byte
	lag            time.Duration
	stuck          time.Time // until then nothing arrives, and then everything does
	comes          []packet  // what is still on the way
	ended, reset   bool
	silent, sent   bool  // sent: something went into the silence
	failed         error // how the system ended it
	readBy, sentBy time.Time
	readT, sentT   *time.Timer
}

type packet struct {
	at   time.Time
	data []byte
}

const pipeHolds = 256 << 10

// arrive takes in what has come by now.
func (p *memPipe) arrive() {
	for len(p.comes) > 0 && !time.Now().Before(p.comes[0].at) {
		p.buf = append(p.buf, p.comes[0].data...)
		p.comes = p.comes[1:]
	}
}

func newPipe() *memPipe {
	p := &memPipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *memPipe) lose(silent bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if silent {
		p.silent, p.buf, p.comes = true, nil, nil // what is under way gets lost too
	} else {
		p.reset = true
	}
	p.cond.Broadcast()
}

func (p *memPipe) fail(err error) { p.mu.Lock(); p.failed = err; p.cond.Broadcast(); p.mu.Unlock() }

func (p *memPipe) unconfirmed() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.sent }

func past(t time.Time) bool { return !t.IsZero() && !time.Now().Before(t) }

func (p *memPipe) read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		p.arrive()
		switch {
		case past(p.readBy):
			return 0, os.ErrDeadlineExceeded
		case p.reset:
			return 0, syscall.ECONNRESET
		case p.failed != nil:
			return 0, p.failed
		case len(p.buf) > 0:
			n := copy(b, p.buf)
			p.buf = p.buf[n:]
			p.cond.Broadcast()
			return n, nil
		case p.ended && !p.silent && len(p.comes) == 0:
			return 0, io.EOF
		case len(b) == 0:
			return 0, nil
		}
		p.cond.Wait()
	}
}

func (p *memPipe) write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sent := 0
	for {
		p.arrive()
		switch {
		case past(p.sentBy):
			return sent, os.ErrDeadlineExceeded
		case p.reset:
			return sent, syscall.ECONNRESET
		case p.failed != nil:
			return sent, p.failed
		case p.ended:
			return sent, syscall.EPIPE
		case p.silent && len(p.buf) == 0 && len(b)-sent <= pipeHolds:
			p.sent = true
			return len(b), nil
		case (p.lag > 0 || time.Now().Before(p.stuck) || len(p.comes) > 0) && !p.silent:
			way := 0
			for _, c := range p.comes {
				way += len(c.data)
			}
			if way >= pipeHolds {
				break // whoever sends waits, as at a full socket
			}
			from := time.Now()
			if p.stuck.After(from) {
				from = p.stuck
			}
			if n := len(p.comes); n > 0 {
				from = p.comes[n-1].at // behind what is under way
			}
			p.comes = append(p.comes, packet{from.Add(p.lag * time.Duration(len(b)) / 1024), append([]byte(nil), b...)})
			time.AfterFunc(time.Until(p.comes[len(p.comes)-1].at), func() { p.mu.Lock(); p.cond.Broadcast(); p.mu.Unlock() })
			return len(b), nil
		case len(p.buf) < pipeHolds:
			n := min(len(b)-sent, pipeHolds-len(p.buf))
			p.buf = append(p.buf, b[sent:sent+n]...)
			sent += n
			p.cond.Broadcast()
			if sent == len(b) {
				return sent, nil
			}
		}
		p.cond.Wait()
	}
}

func (p *memPipe) deadline(at *time.Time, timer **time.Timer, t time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if *timer != nil {
		(*timer).Stop()
	}
	*at, *timer = t, nil
	if !t.IsZero() {
		*timer = time.AfterFunc(max(0, time.Until(t)), func() { p.mu.Lock(); p.cond.Broadcast(); p.mu.Unlock() })
	}
	p.cond.Broadcast()
}

type memConn struct {
	n             *memNet
	r, w          *memPipe
	from          int32
	to            string
	within        bool // it never left its machine
	number        int
	gives         time.Duration // how long the system lets it be silent
	limited       bool          // also when something was sent on it
	local, remote net.Addr
	by            *memListener // who accepted it, at the far end
}

func (c *memConn) Read(b []byte) (int, error) {
	n, err := c.r.read(b)
	if n > 0 && !c.within && c.by == nil {
		c.n.mu.Lock()
		c.n.heard[fmt.Sprint(c.from, " ", c.to)] = time.Now()
		c.n.mu.Unlock()
	}
	if err != nil && err != io.EOF {
		err = &net.OpError{Op: "read", Net: "tcp", Source: c.local, Addr: c.remote, Err: err}
	}
	return n, err
}

func (c *memConn) Write(b []byte) (int, error) {
	if c.n.passes != nil && !c.within && !c.n.passes(c.from, c.to) {
		c.r.lose(false)
		c.w.lose(false)
	}
	n, err := c.w.write(b)
	if !c.within && !slices.Contains(providers, c.to) {
		c.n.mu.Lock()
		c.n.between += int64(n)
		c.n.mu.Unlock()
	}
	if err != nil {
		err = &net.OpError{Op: "write", Net: "tcp", Source: c.local, Addr: c.remote, Err: err}
	}
	return n, err
}

func (c *memConn) CloseWrite() error {
	c.w.mu.Lock()
	c.w.ended = true
	c.w.cond.Broadcast()
	c.w.mu.Unlock()
	return nil
}

func (c *memConn) Close() error {
	c.n.mu.Lock()
	delete(c.n.conns, c)
	c.n.mu.Unlock()
	_ = c.CloseWrite()
	c.r.mu.Lock() // what the other side still sends finds nobody
	c.r.ended = true
	c.r.buf, c.r.comes = nil, nil
	c.r.cond.Broadcast()
	c.r.mu.Unlock()
	return nil
}
func (c *memConn) LocalAddr() net.Addr  { return c.local }
func (c *memConn) RemoteAddr() net.Addr { return c.remote }
func (c *memConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}
func (c *memConn) SetReadDeadline(t time.Time) error {
	c.r.deadline(&c.r.readBy, &c.r.readT, t)
	return nil
}
func (c *memConn) SetWriteDeadline(t time.Time) error {
	c.w.deadline(&c.w.sentBy, &c.w.sentT, t)
	return nil
}

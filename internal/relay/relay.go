// Package relay is what runs on a client machine that has no accounts of its
// own (PATCHES §153). Claude Code and Codex know one address, and it answers
// there. It sends each turn straight to the box that holds the session's
// account, over TLS with the box's certificate pinned.
//
// It decides nothing. A box says where a session goes, by the ranking it uses
// for every turn, and the relay keeps to that until a box says otherwise. All
// boxes are alike to it. A session it knows nothing of goes to any of them, by
// a hash of its id. If that session is warm on another box, the first one says
// so.
package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/session"
)

// silentAfter is how long a connection is kept on which the box confirms
// nothing. The box's kernel confirms, not its daemon, so a box that is only slow
// is waited for. A variable only so that a test can shrink it.
var silentAfter = time.Minute

const (
	dialTimeout = 5 * time.Second
	// A box asks for the body once it has decided, which may take it a wait on
	// another box. After this the body is sent unasked.
	askTimeout = 15 * time.Second
	// The box closes a connection idle for 620 s. This side goes first.
	idleTimeout = 10 * time.Minute
	// warmConnections are kept open to each box, so a turn starts with no
	// handshake: two round trips.
	warmConnections = 4
	warmEvery       = 4 * time.Minute
	rewarmAfter     = 5 * time.Second

	// downFor is how long a box that could not be reached is tried last.
	downFor       = 10 * time.Second
	patienceEvery = time.Second
	// placeStays is how long a session's place is worth a body sent unasked:
	// inside the hour its prompt cache lasts, its box keeps it.
	placeStays   = 50 * time.Minute
	placesKept   = 8192
	movesPerTurn = 3

	bodyMax         = 128 << 20 // what a box can send twice
	bodyCompressMin = 32 << 10
)

// Box is one box as the relay reaches it.
type Box struct {
	base      *url.URL
	pin       string
	transport *http.Transport
	fresh     *http.Transport // the same, with a new connection each time
	downUntil atomic.Int64    // Unix nanoseconds
	unpacks   atomic.Bool     // the box's build takes a compressed body
	refusal   Refusal
}

// ParseBox reads https://host:port#<certificate fingerprint>. pinned is the TLS
// policy that takes that certificate and no other (proxy.PinnedTLSConfig).
func ParseBox(address string, pinned func(fingerprint string) *tls.Config) (*Box, error) {
	base, err := url.Parse(strings.TrimSpace(address))
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || strings.Trim(base.Path, "/") != "" || base.RawQuery != "" {
		return nil, fmt.Errorf("a box is https://host:port#FINGERPRINT, not %q", address)
	}
	pin := strings.ToLower(base.Fragment)
	if len(pin) != 64 || strings.Trim(pin, "0123456789abcdef") != "" {
		return nil, fmt.Errorf("box %s: the part after # must be its certificate's fingerprint, 64 hex characters (subrouter fingerprint prints it on the box)", base.Host)
	}
	base.Fragment, base.Path = "", ""
	dialer := &net.Dialer{Timeout: dialTimeout, Control: giveUpAfter(silentAfter),
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: silentAfter / 4, Interval: silentAfter / 4, Count: 3}}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       pinned(pin),
		TLSHandshakeTimeout:   dialTimeout,
		ExpectContinueTimeout: askTimeout,
		// One connection per turn (HTTP/1.1): on one that is shared, a lost
		// packet of one turn's upload holds up every other turn.
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     idleTimeout,
		DisableCompression:  true,
		WriteBufferSize:     64 << 10,
	}
	fresh := transport.Clone()
	fresh.DisableKeepAlives = true
	return &Box{base: base, pin: pin, transport: transport, fresh: fresh}, nil
}

// Relay is the client machine's one address.
type Relay struct {
	// rewarm asks KeepWarm for fresh connections now.
	rewarm chan struct{}
	// Patience is how long a turn of a warm session waits for its own box to
	// come back, as after a restart, before it goes on with another, where its
	// cache is rebuilt.
	Patience time.Duration

	boxes   []*Box
	token   string
	logger  *slog.Logger
	proxy   *httputil.ReverseProxy
	places  places
	started time.Time
}

// New returns a relay to boxes, which it is known to by token.
func New(boxes []*Box, token string, logger *slog.Logger) (*Relay, error) {
	if len(boxes) == 0 {
		return nil, errors.New("name at least one box")
	}
	seen := map[string]bool{}
	for _, box := range boxes {
		if seen[box.pin] {
			return nil, fmt.Errorf("box %s is named twice", box.base.Host)
		}
		seen[box.pin] = true
	}
	if token = strings.TrimSpace(token); token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("the token is empty or malformed")
	}
	if logger == nil {
		logger = slog.Default()
	}
	r := &Relay{rewarm: make(chan struct{}, 1), Patience: 30 * time.Second, boxes: boxes, token: token, logger: logger, started: time.Now()}
	r.proxy = &httputil.ReverseProxy{
		Rewrite:       func(*httputil.ProxyRequest) {},
		Transport:     sender{r},
		FlushInterval: -1,
		ErrorHandler:  r.failed,
		ErrorLog:      slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	return r, nil
}

// turn is one request as it is tried on the boxes.
type turn struct {
	body []byte
	// packed is body as it crosses to a box that unpacks it, or nil.
	packed func() []byte
	key    placeKey
	// session and model are what the body names, for a box to decide on
	// before it has the body. Empty when the head names them.
	session, model string
}

type turnKey struct{}

func (r *Relay) ServeHTTP(w http.ResponseWriter, in *http.Request) {
	switch {
	case in.URL.Path == "/_subrouter/health":
		r.health(w)
		return
	case strings.HasPrefix(in.URL.Path, "/_subrouter/"):
		http.Error(w, "this is a relay; ask a box", http.StatusNotFound)
		return
	}
	var whole bytes.Buffer
	if in.ContentLength > 0 && in.ContentLength <= bodyMax {
		whole.Grow(int(in.ContentLength) + bytes.MinRead)
	}
	if _, err := whole.ReadFrom(io.LimitReader(in.Body, bodyMax+1)); err != nil {
		http.Error(w, "the request body was cut", http.StatusBadRequest)
		return
	}
	body := whole.Bytes()
	if len(body) > bodyMax {
		http.Error(w, "the request body is too large", http.StatusRequestEntityTooLarge)
		return
	}
	t := &turn{body: body, packed: sync.OnceValue(func() []byte { return pack(in.Header, body) })}
	id := session.ExtractRoutingID(in)
	named, model := session.NamedInBody(in.Header, body)
	if in.Header.Get("X-Subrouter-Model") == "" {
		t.model = model
	}
	if id == "" {
		id, t.session = named, named
	}
	t.key = placeKey{agent: session.ExtractAgentType(in), session: id, subagent: in.Header.Get("X-Claude-Code-Agent-Id")}
	in.Body = http.NoBody
	in.ContentLength = 0
	r.proxy.ServeHTTP(w, in.WithContext(context.WithValue(in.Context(), turnKey{}, t)))
}

// errNotSent is a failure of a box that has not run the turn.
type errNotSent struct{ err error }

func (e errNotSent) Error() string { return e.err.Error() }
func (e errNotSent) Unwrap() error { return e.err }

// errClosedMeanwhile is a failure on a connection that was open and idle, with
// nothing of an answer: the box closed it as the turn went out. A box that
// reloads or stops can do that.
type errClosedMeanwhile struct{ err error }

// closedByTheBox tells a closed connection from one on which the box fell
// silent (silentAfter): that box may be running the turn.
func closedByTheBox(err error) bool {
	for _, closed := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE} {
		if errors.Is(err, closed) {
			return true
		}
	}
	// net/http has no name for a connection it saw closed while it was idle.
	return strings.Contains(err.Error(), "server closed idle connection")
}

func (e errClosedMeanwhile) Error() string { return e.err.Error() }
func (e errClosedMeanwhile) Unwrap() error { return e.err }

type sender struct{ *Relay }

// RoundTrip sends the turn to its box, and on to another when the box says so
// or cannot take it. A turn whose body a box may have read is sent nowhere
// else: it may be running there.
func (r sender) RoundTrip(out *http.Request) (*http.Response, error) {
	t := out.Context().Value(turnKey{}).(*turn)
	box, settled := r.places.find(t.key, time.Now())
	if box == nil {
		box = r.anyBox(t.key.session)
	}
	failed, reconnected := map[*Box]bool{}, map[*Box]bool{}
	var refused *http.Response
	var closed []string // the boxes that refuse the token
	var last error
	waitUntil := time.Now()
	if settled {
		waitUntil = waitUntil.Add(r.Patience)
	}
	for moves := 0; box != nil; {
		response, asked, err := r.try(out, t, box, settled, moves < movesPerTurn, failed, reconnected[box])
		if errors.As(err, new(errClosedMeanwhile)) && !reconnected[box] && out.Context().Err() == nil {
			// Sent once more, to the same box on a connection that is certainly
			// new. The client would do the same on an error, a second or more
			// later.
			reconnected[box] = true
			continue
		}
		var notSent errNotSent
		stopping := err == nil && nothingRan(response)
		refusesToken := err == nil && box.refusal.Heard(response.StatusCode, response.Header, time.Now())
		waits := (errors.As(err, &notSent) || stopping) && time.Now().Before(waitUntil) || refusesToken && !box.refusal.Lasts(time.Now())
		if waits && settled && out.Context().Err() == nil {
			if response != nil {
				_ = response.Body.Close()
			}
			box.downUntil.Store(time.Now().Add(downFor).UnixNano())
			select {
			case <-time.After(patienceEvery):
			case <-out.Context().Done():
				return nil, out.Context().Err()
			}
			continue
		}
		switch {
		case err != nil && out.Context().Err() != nil:
			return nil, err
		case errors.As(err, &notSent):
			r.logger.Warn("box not reached; the turn goes to another", "box", box.base.Host, "error", err)
			box.downUntil.Store(time.Now().Add(downFor).UnixNano())
			last = err
		case err != nil:
			return nil, err
		case response.StatusCode == http.StatusMisdirectedRequest && response.Header.Get(GoToHeader) != "":
			next := r.boxWithPin(response.Header.Get(GoToHeader))
			_ = response.Body.Close()
			if next == nil || moves >= movesPerTurn {
				return nil, errors.New("the boxes do not agree on where this session goes")
			}
			moves++
			r.logger.Info("session goes to another box", "session", t.key.session, "from", box.base.Host, "to", next.base.Host)
			r.places.set(t.key, next, time.Now())
			// Placed there: it is waiting for this turn.
			box, settled = next, true
			continue
		case refusesToken:
			_ = response.Body.Close()
			r.logger.Warn("box does not take this machine's token", "box", box.base.Host)
			box.downUntil.Store(time.Now().Add(downFor).UnixNano())
			closed = append(closed, box.base.Host)
		case !asked && tookNothing(response.StatusCode), stopping:
			if refused != nil {
				_ = refused.Body.Close()
			}
			refused = response
		default:
			if refused != nil {
				_ = refused.Body.Close()
			}
			if response.StatusCode < http.StatusInternalServerError {
				r.places.set(t.key, box, time.Now())
			}
			return response, nil
		}
		failed[box] = true
		box, settled = r.next(failed), false
	}
	switch {
	case len(closed) > 0:
		return nil, shutOut(closed, refused, last)
	case refused != nil:
		return refused, nil
	}
	return nil, last
}

// errShutOut is the end of a turn that a box would not take from this machine:
// what the client reads.
type errShutOut struct{ message string }

func (e errShutOut) Error() string { return e.message }

// shutOut says which boxes refuse the token, what helps, and what became of the
// others: the last one's refusal, or why it was not reached.
func shutOut(closed []string, refused *http.Response, last error) error {
	message := strings.Join(closed, " and ") + " did not take this machine's token. If that lasts, run \"subrouter token list\" on the box to see what became of it. " +
		"\"subrouter token mint <name> --role membership\" there makes a new one. Put it in the relay's --token-file and restart the relay."
	if refused != nil {
		said, _ := io.ReadAll(io.LimitReader(refused.Body, 4<<10))
		_ = refused.Body.Close()
		message += " The other box says: " + strings.TrimSpace(string(said))
	} else if last != nil {
		message += " The other box cannot be reached."
	}
	return errShutOut{message}
}

// tookNothing: an answer that another box may give otherwise, to a turn whose
// body was never asked for.
func tookNothing(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable
}

// nothingRan: the box is stopping, and says that it did not take the turn.
func nothingRan(response *http.Response) bool {
	return response.StatusCode == http.StatusServiceUnavailable && response.Header.Get(ReasonHeader) == ReasonDraining
}

// try sends the turn to one box. asked reports that the box has, or was sent,
// the body.
func (r *Relay) try(out *http.Request, t *turn, box *Box, settled, mayMove bool, failed map[*Box]bool, reconnect bool) (response *http.Response, asked bool, err error) {
	var sent, reused, answered atomic.Bool
	trace := &httptrace.ClientTrace{
		Got100Continue:       func() { sent.Store(true) },
		GotFirstResponseByte: func() { answered.Store(true) },
		GotConn: func(got httptrace.GotConnInfo) {
			if reused.Store(got.Reused); !got.Reused {
				select {
				case r.rewarm <- struct{}{}:
				default:
				}
			}
		},
	}
	upgrade := out.Header.Get("Upgrade") != ""
	hold := len(t.body) > 0 && !settled
	if !hold {
		trace.WroteHeaders = func() { sent.Store(true) }
	}
	request := out.Clone(httptrace.WithClientTrace(quiet{out.Context()}, trace))
	request.URL.Scheme, request.URL.Host, request.Host = box.base.Scheme, box.base.Host, box.base.Host
	header := request.Header
	header.Del("X-Api-Key")
	header.Del("Expect")
	header.Set("Authorization", "Bearer "+r.token)
	if t.session != "" {
		header.Set("X-Subrouter-Session", t.session)
	}
	if t.model != "" {
		header.Set("X-Subrouter-Model", t.model)
	}
	var reaches []string
	for _, other := range r.boxes {
		if mayMove && !failed[other] {
			reaches = append(reaches, other.pin)
		}
	}
	header.Set(ReachesHeader, strings.Join(reaches, ","))
	body := t.body
	if box.unpacks.Load() {
		if packed := t.packed(); packed != nil {
			body = packed
			header.Set(PackedHeader, PackedZstd+" "+strconv.Itoa(len(t.body)))
		}
	}
	request.Body, request.ContentLength = http.NoBody, 0
	if len(body) > 0 {
		request.Body, request.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		// A connection the box closed while it was idle is replaced unnoticed.
		request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		if hold {
			header.Set("Expect", "100-continue")
		}
	}
	transport := box.transport
	if reconnect {
		transport = box.fresh
	}
	response, err = transport.RoundTrip(request)
	asked = sent.Load() && !upgrade
	if err != nil && reused.Load() && !answered.Load() && closedByTheBox(err) {
		err = errClosedMeanwhile{err}
	}
	switch {
	case err != nil && !asked:
		return nil, false, errNotSent{err}
	case err != nil:
		return nil, true, fmt.Errorf("the box failed after it was sent the turn: %w", err)
	}
	box.downUntil.Store(0)
	return response, asked, nil
}

// quiet ends with the client's request and carries nothing else of it.
// ReverseProxy would pass the box's "100 Continue" on to a client that asked
// for none.
type quiet struct{ context.Context }

func (quiet) Value(any) any { return nil }

func (r *Relay) boxWithPin(pin string) *Box {
	for _, box := range r.boxes {
		if box.pin == strings.ToLower(pin) {
			return box
		}
	}
	return nil
}

// anyBox is where a session nobody has placed goes first: the same box each
// time, and as many sessions to one box as to another.
func (r *Relay) anyBox(sessionID string) *Box {
	now := time.Now().UnixNano()
	return slices.MinFunc(r.boxes, func(a, b *Box) int {
		if aDown, bDown := a.downUntil.Load() > now, b.downUntil.Load() > now; aDown != bDown {
			if aDown {
				return 1
			}
			return -1
		}
		return bytes.Compare(weight(a.pin, sessionID), weight(b.pin, sessionID))
	})
}

func weight(pin, sessionID string) []byte {
	sum := sha256.New()
	_ = binary.Write(sum, binary.BigEndian, uint32(len(pin)))
	_, _ = io.WriteString(sum, pin+sessionID)
	return sum.Sum(nil)
}

func (r *Relay) next(failed map[*Box]bool) *Box {
	for _, box := range r.boxes {
		if !failed[box] {
			return box
		}
	}
	return nil
}

// failed answers a turn no box answered, as a server error that Claude Code
// and Codex try again.
func (r *Relay) failed(w http.ResponseWriter, in *http.Request, err error) {
	if in.Context().Err() != nil {
		return
	}
	r.logger.Warn("turn failed", "path", in.URL.Path, "error", err)
	status, message := http.StatusBadGateway, "subrouter relay: the box failed during this turn. Retry."
	switch {
	case errors.As(err, new(errNotSent)):
		status, message = http.StatusServiceUnavailable, "subrouter relay: no box can be reached. Retry shortly."
	case errors.As(err, new(errShutOut)):
		status, message = http.StatusServiceUnavailable, "subrouter relay: "+err.Error()
	}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": message}})
}

func (r *Relay) health(w http.ResponseWriter) {
	type state struct {
		Box string `json:"box"`
		Up  bool   `json:"up"`
	}
	var boxes []state
	up := false
	for _, box := range r.boxes {
		s := state{box.base.Host, box.downUntil.Load() <= time.Now().UnixNano()}
		boxes, up = append(boxes, s), up || s.Up
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": up, "relay": true, "boxes": boxes, "sessions": r.places.count()})
}

// KeepWarm holds connections to each box open until ctx ends, and learns which
// boxes are up.
func (r *Relay) KeepWarm(ctx context.Context) {
	for {
		var asking sync.WaitGroup
		for _, box := range r.boxes {
			for range warmConnections {
				asking.Go(func() { r.warm(ctx, box) })
			}
		}
		asking.Wait()
		wait := warmEvery
		if slices.ContainsFunc(r.boxes, func(box *Box) bool { return box.downUntil.Load() > time.Now().UnixNano() }) {
			wait = downFor
		}
		// Not at once again: the connections just opened are new too.
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(wait, rewarmAfter)):
		}
		select {
		case <-ctx.Done():
			return
		case <-r.rewarm:
		case <-time.After(wait):
		}
	}
}

func (r *Relay) warm(ctx context.Context, box *Box) {
	ctx, cancel := context.WithTimeout(ctx, 2*dialTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, box.base.String()+"/_subrouter/ready", nil)
	if err != nil {
		return
	}
	response, err := box.transport.RoundTrip(request)
	if err != nil {
		if ctx.Err() != context.Canceled {
			box.downUntil.Store(time.Now().Add(2 * downFor).UnixNano())
		}
		return
	}
	box.unpacks.Store(response.Header.Get(PackedHeader) != "")
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	_ = response.Body.Close()
	box.downUntil.Store(0)
}

// placeKey is a session, or one of its subagents, which is placed on its own.
type placeKey struct{ agent, session, subagent string }

// places is where each session's last turn went.
type places struct {
	mu   sync.Mutex
	at   map[placeKey]place
	last time.Time
}

type place struct {
	box  *Box
	used time.Time
}

// find is the session's box, and whether its body can be sent there unasked. A
// subagent not seen before starts at its session's box.
func (p *places) find(key placeKey, now time.Time) (box *Box, settled bool) {
	if key.session == "" {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if known, ok := p.at[key]; ok {
		return known.box, now.Sub(known.used) < placeStays
	}
	key.subagent = ""
	return p.at[key].box, false
}

func (p *places) set(key placeKey, box *Box, now time.Time) {
	if key.session == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at == nil {
		p.at = map[placeKey]place{}
	}
	p.at[key] = place{box, now}
	if len(p.at) <= placesKept {
		return
	}
	// Half go, the longest unused first. A box still knows a warm one.
	used := make([]time.Time, 0, len(p.at))
	for _, known := range p.at {
		used = append(used, known.used)
	}
	slices.SortFunc(used, time.Time.Compare)
	middle := used[len(used)/2]
	for key, known := range p.at {
		if known.used.Before(middle) {
			delete(p.at, key)
		}
	}
}

func (p *places) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.at)
}

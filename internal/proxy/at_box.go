package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// AtPath gives another box a command through this daemon: AtPath, the box's name, and the path that the box serves. Only
// control.sock has it. The box gets the request with the admin token of its record, near first and then by its address, and by
// the second way only if no connection to the first was made. So nothing is sent twice.
const AtPath = "/_subrouter/at/"

// AtFailedHeader is on an answer that is this daemon's own, because the box gave none: "not sent" when the box certainly did
// not get the request, else "no answer".
const (
	AtFailedHeader = "X-Subrouter-At-Failed"
	AtNotSent      = "not sent"
	// AtPlaceHeader is the Place of the record that a command began with. If the record says another one by now, the box is not asked.
	AtPlaceHeader = "X-Subrouter-At-Place"
)

// What `sr` sends a box is small. A login is the largest of it.
const maxCommandBody = 4 << 20

func (s Server) box(name string) (config.Box, bool) {
	if s.Boxes != nil {
		for _, box := range s.Boxes() {
			if strings.EqualFold(box.Name, name) {
				return box, true
			}
		}
	}
	return config.Box{}, false
}

func (s Server) handleAtBox(w http.ResponseWriter, r *http.Request) {
	name, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, AtPath), "/")
	fail := func(status int, sent bool, message string) {
		w.Header().Set(AtFailedHeader, AtNotSent)
		if sent {
			w.Header().Set(AtFailedHeader, "no answer")
		}
		http.Error(w, message, status)
	}
	box, known := s.box(name)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCommandBody))
	token := box.AdminToken
	if box.Token != "" && r.Method == http.MethodGet && path == "_subrouter/usage-status" {
		token = box.Token // a peer's token reads names and usage from anywhere, and gives no command
	}
	switch {
	case !known:
		fail(http.StatusNotFound, false, fmt.Sprintf("there is no box %q", name))
		return
	case err != nil:
		fail(http.StatusBadRequest, false, "the request cannot be read")
		return
	case !s.takenFromAfar(path):
		fail(http.StatusNotFound, false, box.Name+" takes this only on the machine itself, so nothing was sent; run it there, without the name of the box")
		return
	case token == "":
		fail(http.StatusForbidden, false, box.Name+" gets no commands from here: its record has no admin token (sr box add "+box.Name+" --admin-token-file <file|->)")
		return
	case r.Header.Get(AtPlaceHeader) != "" && r.Header.Get(AtPlaceHeader) != box.Place():
		fail(http.StatusConflict, false, "the record of "+box.Name+" has another address or pin than when this began")
		return
	case box.InTheClear() && holdsClaudeLogin(path, body):
		fail(http.StatusForbidden, false, "a Claude login goes over https alone, and "+box.Name+" is known by plain http")
		return
	}
	target, _ := url.Parse(box.Address) // checked when the settings were read
	target.Path, target.RawQuery = strings.TrimSuffix(target.Path, "/")+"/"+path, r.URL.RawQuery
	var sent atomic.Bool
	ctx := httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Store(true) }})
	request, err := http.NewRequestWithContext(ctx, r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		fail(http.StatusBadRequest, false, "the request cannot be passed on")
		return
	}
	if kind := r.Header.Get("Content-Type"); kind != "" {
		request.Header.Set("Content-Type", kind)
	}
	request.Header.Set("Authorization", "Bearer "+string(token))
	response, err := commandLink(box, nearThenAddress).client.Do(request)
	if err != nil {
		fail(http.StatusBadGateway, sent.Load(), box.Name+" "+whyNoAnswer(err))
		return
	}
	defer response.Body.Close()
	maps.Copy(w.Header(), response.Header)
	for _, hop := range []string{"Connection", "Transfer-Encoding", AtFailedHeader} {
		w.Header().Del(hop)
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

// takenFromAfar reports a route that a box serves at its public address, where the commands from here come: one of the table's that
// is marked for it, and never a turn.
func (s Server) takenFromAfar(path string) bool {
	return strings.HasPrefix(path, "_subrouter/") && slices.ContainsFunc(s.routeTable(), func(r serverRoute) bool {
		return r.pattern == "/"+path && (r.public || r.publicAdmin)
	})
}

func holdsClaudeLogin(path string, body []byte) bool {
	var login accountImportRequest
	return strings.HasSuffix(path, "account-import") && json.Unmarshal(body, &login) == nil && login.Claude != nil
}

// whyNoAnswer says it without the address, which the reader knows, and what a wrong certificate means.
func whyNoAnswer(err error) string {
	var transport *url.Error
	if errors.As(err, &transport) {
		err = transport.Err
	}
	if errors.Is(err, errPeerPinMismatch) {
		return "shows another certificate than its pin, and got nothing. Somebody may stand in its place. Take a new pin only on the box itself (subrouter fingerprint)"
	}
	return "does not answer: " + err.Error()
}

// The ways to a box.
type boxWay int

const (
	nearThenAddress boxWay = iota
	byAddress
	nearAlone
)

// commandLink is a link to a box for one request, by that way. It has no limit for the answer, since a claim takes minutes and
// whoever asks has a limit of its own.
func commandLink(box config.Box, way boxWay) *RemotePool {
	p := NewRemotePool(box.Address, string(box.AdminToken), "").WithFingerprint(box.Pin).WithName(box.Name)
	transport := p.client.Transport.(*http.Transport)
	transport.DisableKeepAlives, transport.ResponseHeaderTimeout = true, 0
	dial := transport.DialContext
	if p.URL.Scheme == "http" {
		dial = inTheClear(dial)
	}
	transport.DialContext = dial
	near, err := netip.ParseAddrPort(net.JoinHostPort(box.Near, peerPort(p.URL)))
	switch {
	case way == byAddress || box.Near == "" || err != nil:
	case way == nearAlone:
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dial(ctx, network, near.String())
		}
	default:
		p.dialTailnetFirst(near, thisHost.onTailnet)
	}
	return p
}

// inTheClear lets plain http go to this machine and over Tailscale, which encrypts it, and nowhere else (2026-09-29). While
// Tailscale is up, this machine takes an answer from one of its addresses through its interface alone. The connection says where it
// went, whatever name was dialed, and nothing has been sent by then.
func inTheClear(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if at := conn.RemoteAddr().String(); isLoopbackRemote(at) || tailscaleAddress(at).IsValid() && thisHost.onTailnet() {
			return conn, nil
		}
		_ = conn.Close()
		return nil, errors.New("plain http goes only to this machine or over Tailscale")
	}
}

// BoxWays is what each way to a box says to a command: "" when it takes one, else why not. Near is NoNear without a Tailscale
// address, and NotOnTailnet while this machine is not on it itself.
type BoxWays struct {
	Near    string `json:"near,omitempty"`
	Address string `json:"address,omitempty"`
}

const (
	NoNear       = "it has no Tailscale address here"
	NotOnTailnet = "this machine is not on the tailnet"
	TokenRefused = "the admin token is refused"
	NoPublic     = "public_admin is off there"
)

// boxWays keeps the last look at the ways for a minute, for as long as the boxes are the same.
type boxWays struct {
	mu    sync.Mutex
	at    time.Time
	boxes []config.Box
	ways  map[string]BoxWays
}

const waysKept = time.Minute

// look asks each box that takes commands from here for its drain state, by each way by itself. It is done when somebody looks:
// a hole matters to a person, and nobody is there to read it otherwise.
func (b *boxWays) look(ctx context.Context, boxes []config.Box) map[string]BoxWays {
	b.mu.Lock()
	defer b.mu.Unlock()
	if time.Since(b.at) < waysKept && sameBoxes(b.boxes, boxes) {
		return b.ways
	}
	ways, asked := make([]BoxWays, len(boxes)), sync.WaitGroup{}
	for i, box := range boxes {
		if box.AdminToken == "" {
			continue
		}
		asked.Go(func() { ways[i].Address = askWay(ctx, box, byAddress) })
		switch {
		case box.Near == "":
			ways[i].Near = NoNear
		case !thisHost.onTailnet():
			ways[i].Near = NotOnTailnet
		default:
			asked.Go(func() { ways[i].Near = askWay(ctx, box, nearAlone) })
		}
	}
	asked.Wait()
	all := map[string]BoxWays{}
	for i, box := range boxes {
		if box.AdminToken != "" {
			all[box.Name] = ways[i]
		}
	}
	if ctx.Err() == nil { // whoever asked went away: what was cut says nothing about a box
		b.at, b.boxes, b.ways = time.Now(), boxes, all
	}
	return all
}

func sameBoxes(a, b []config.Box) bool {
	return len(a) == len(b) && len(config.Differ(config.Settings{Boxes: a}, config.Settings{Boxes: b})) == 0
}

func askWay(ctx context.Context, box config.Box, way boxWay) string {
	ctx, cancel := context.WithTimeout(ctx, remotePoolAdminTimeout)
	defer cancel()
	link := commandLink(box, way)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL.String()+"/_subrouter/drain-status", nil)
	if err != nil {
		return err.Error()
	}
	request.Header.Set("Authorization", "Bearer "+string(box.AdminToken))
	response, err := link.client.Do(request)
	if err != nil {
		return "it " + whyNoAnswer(err)
	}
	_ = response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		return ""
	case http.StatusUnauthorized, http.StatusForbidden:
		return TokenRefused
	case http.StatusNotFound:
		return NoPublic
	}
	return "it answers " + response.Status
}

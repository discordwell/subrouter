package proxy

// The peers' usage, as this daemon already reads it (PATCHES §32).
//
// This daemon reads each box's usage-status over its link for every routing
// decision and for the pool board. Handing the CLI that body lets it show the
// box as this daemon last saw it, without a read of its own.

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
)

// PeersUsageStatusPath is the CLI's read of every configured peer.
const PeersUsageStatusPath = "/_subrouter/peers/usage-status"

// PeerUsageView is one configured peer's usage-status body as this daemon
// last read it. The CLI decodes this same type.
type PeerUsageView struct {
	Name string `json:"name"`
	// URL is scheme and host only: the path of a peer URL can carry a tenant
	// key, and nothing past the host is needed to say which box this is.
	URL string `json:"url"`
	// Reachable is whether THIS read reached the peer. False with Accounts set
	// is the last good body, stamped with when it was measured (AsOf).
	Reachable bool   `json:"reachable"`
	AsOf      string `json:"as_of"`
	Error     string `json:"error"`
	// FailingSince is when the first read failed after the last good one.
	FailingSince time.Time `json:"failing_since,omitzero"`
	// State and Words are how the box stands (stands).
	State relay.State `json:"state,omitempty"`
	Words string      `json:"words,omitempty"`
	// Accounts is the peer's usage-status array verbatim, so the CLI decodes
	// it with the same type and renders it with the same code as a box it
	// reads directly. Null means no body at all, which is not the same thing
	// as a box reporting no accounts ([]).
	Accounts json.RawMessage `json:"accounts"`
}

// PeersUsageStatus is the route's whole body.
type PeersUsageStatus struct {
	Peers []PeerUsageView `json:"peers"`
	// Needs is what only the person can do. It is absent while the daemon does not know,
	// and then what it said before stands.
	Needs []Need `json:"needs,omitzero"`
}

// peerViewReadWait is how long the route waits on a peer read it had to
// start: the read's own bound, plus slack for its goroutine to begin, so a
// read that finishes in time is never missed.
const peerViewReadWait = remotePoolAdminTimeout + 250*time.Millisecond

// handlePeersUsageStatus serves every configured peer (P7), not just the one
// the board has a panel for. Each is read the way a routing decision reads it
// (usageForDecision): the same cache, one fetch in flight per peer, and a
// peer whose read just failed is not dialled again until remotePoolAdminTTL
// has passed. So however often `sr` runs, a box costs at most one read per
// TTL, and a dead one does not make every `sr` wait out the read timeout.
// The fetch runs on its own context, so `sr status` hanging up after 5 s
// cannot cut it short and have it stored as a failed read of the peer.
//
// With ?detail=1 a peer that answers is asked for its token figures too
// (withTokenomics). How it stands is what that reading says, with or without them.
// With ?snapshot=1 nobody is asked, and the page is what is known already.
func (s Server) handlePeersUsageStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var views []PeerUsageView
	if parseBoolParam(r, "snapshot") {
		views = s.knownBoxes()
	} else {
		peers, deadline := s.peers(), time.Now().Add(peerViewReadWait)
		views = make([]PeerUsageView, len(peers))
		var wg sync.WaitGroup
		for i, p := range peers {
			wg.Go(func() {
				wait := deadline
				if box := s.carried(p); box != nil && !box.Silence().Began.IsZero() {
					wait = time.Time{} // the front looks for it, and nobody need wait
				}
				usage := p.usageForDecision(wait)
				if usage.Reachable && parseBoolParam(r, "detail") {
					// The box answers from its last sweep, without a new one, so with figures no
					// older than the reading above. They are kept nowhere: a later look asks again.
					ctx, cancel := context.WithTimeout(r.Context(), remotePoolAdminTimeout)
					defer cancel()
					if body, err := p.adminFetch(ctx, remotePoolUsagePath+"?snapshot=1&detail=1"); err == nil {
						usage.Body = body
					}
				}
				views[i] = s.boxView(p, usage)
			})
		}
		wg.Wait()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, PeersUsageStatus{Peers: views, Needs: s.needsHere(r, views)})
}

// knownBoxes is every box as it was last read. Nobody is asked.
func (s Server) knownBoxes() []PeerUsageView {
	views := []PeerUsageView{}
	for _, p := range s.peers() {
		views = append(views, s.boxView(p, p.cachedUsage()))
	}
	return views
}

func (s Server) boxView(p *RemotePool, usage AdminSnapshot) PeerUsageView {
	view := peerUsageViewOf(p, usage)
	view.State, view.Words = s.stands(p, view)
	return view
}

// needsHere is what only the person who asks can do. Somebody who asks over a box's socket gets none, since no command that
// he types there reaches these accounts.
func (s Server) needsHere(r *http.Request, boxes []PeerUsageView) []Need {
	if !s.loopbackPeer(r) || s.control && s.Lends {
		return nil
	}
	return s.needs(boxes)
}

// carried is the box of p, where the front carries its turns.
func (s Server) carried(p *RemotePool) *relay.Box {
	if s.Front == nil {
		return nil
	}
	return p.forFront()
}

// stands is how the box of p stands, and the words for it. The front says so. Where it
// does not carry the box, or has not heard of it yet, the read behind view does.
func (s Server) stands(p *RemotePool, view PeerUsageView) (relay.State, string) {
	now, box := time.Now(), s.carried(p)
	if box == nil || !box.Heard() && box.Silence().Began.IsZero() {
		return view.Stands()
	}
	if silence := box.Silence(); !silence.Began.IsZero() {
		return silence.State(now), silence.Words(now)
	}
	if view.Reachable {
		return relay.Answers, ""
	}
	s.Front.Doubt(box) // it may have fallen silent just now
	if asOf, err := time.Parse(time.RFC3339, view.AsOf); err == nil {
		return relay.Answers, "it answers, and its figures are from " + relay.Clock(asOf, now)
	}
	return relay.Answers, "it answers, and has not shown its accounts yet"
}

// Stands is how the box stands by this read of it alone. `sr` asks it too, for the
// page of a daemon from before State. No box is gone by it, since nobody knows whether
// this machine was online.
func (v PeerUsageView) Stands() (relay.State, string) {
	if v.Reachable {
		return relay.Answers, ""
	}
	now := time.Now()
	asOf, _ := time.Parse(time.RFC3339, v.AsOf)
	since := cmp.Or(v.FailingSince, asOf, now)
	silence := relay.Silence{Heard: asOf, Began: since, Since: since, Last: now}
	state := silence.State(now)
	if state == relay.Gone {
		state = relay.Down
	}
	return state, silence.Words(now)
}

func peerUsageViewOf(p *RemotePool, usage AdminSnapshot) PeerUsageView {
	view := PeerUsageView{
		Name: p.name(),
		URL:  (&url.URL{Scheme: p.URL.Scheme, Host: p.URL.Host}).String(),
	}
	view.Reachable = usage.Reachable
	view.Error, view.FailingSince = peerViewError(usage.Err), usage.Failing.UTC()
	if len(usage.Body) == 0 {
		return view
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(usage.Body, &rows); err != nil {
		// Garbage is not passed through as accounts: the CLI would render it as
		// an empty box, and "the box is empty" is the one reading a peer that
		// answered badly must never produce.
		view.Reachable = false
		if view.Error == "" {
			view.Error = "peer usage body did not decode"
		}
		return view
	}
	view.AsOf = usage.At.UTC().Format(time.RFC3339)
	view.Accounts = json.RawMessage(usage.Body)
	if rows == nil {
		// A JSON null from the peer is a measured-empty pool, not "no body".
		view.Accounts = json.RawMessage("[]")
	}
	return view
}

// peerRequestErrorPrefix is the `Get "<url>": ` net/http puts in front of a
// failed request's cause. That URL is the peer's whole one, userinfo, tenant
// path and query included: exactly what the url field leaves out.
var peerRequestErrorPrefix = regexp.MustCompile(`^[A-Za-z]+ "(?:[^"\\]|\\.)*": `)

// peerTenantPath is a tenant key in a path, should one survive in an error.
var peerTenantPath = regexp.MustCompile(`/t/[^/?#\s"']+`)

// peerViewError is a peer read's error with the peer's URL taken out. The
// cause ("dial tcp 203.0.113.7:31416: i/o timeout", "peer returned 502 Bad
// Gateway") is what the CLI prints; the url field already says which peer.
func peerViewError(message string) string {
	message = peerRequestErrorPrefix.ReplaceAllString(message, "")
	return peerTenantPath.ReplaceAllString(message, "/t/[redacted]")
}

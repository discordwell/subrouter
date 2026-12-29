package proxy

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A box is another machine's daemon with accounts of its own. A chat may live on one of
// them: this daemon asks the boxes what they would give it (asking.go), and has its front
// take it to the one that is chosen (handover.go). Nothing is passed on from here.

const (
	// Deliberately NOT an X-Subrouter-* name: session.StripSubrouterHeaders
	// deletes every one of those, which would erase the loop guard on each hop
	// and let A -> B -> A recurse forever.
	remotePoolHopHeader = "X-Pool-Hop"

	// remotePoolResponseHeaderTimeout is how long a daemon of an older build that passes a
	// turn on here waits for the head of its answer. So what such a turn does before its
	// answer has to fit in it (forwardedGateWait).
	remotePoolResponseHeaderTimeout = 30 * time.Second
)

// remotePoolTransientHeader marks a 502 whose cause was transient on the
// answering daemon (a token refresh that reached no verdict). The caller keeps
// the session's hold and serves only that turn elsewhere. A plain 503 still
// means "my pool is spent" and ends the hold.
const remotePoolTransientHeader = "X-Subrouter-Transient"

// remotePoolTransientOverload is the header's value on a passed-on turn's
// provider-side server failure (a 529 or other 5xx), which this daemon already retried
// on the target (targetedOverloadRetryTransport): it says nothing about the account.
const remotePoolTransientOverload = "overload"

// remotePoolWebSocketTouchInterval bounds how often traffic on a socket notes that its chat
// is in use on its box, far below the hour for which a front remembers that.
const remotePoolWebSocketTouchInterval = 30 * time.Second

// PeerHoldIdleTTL is how long a hold on a box lasts with no turn: as long as one on an
// account here, which is the life of a prompt cache. So a chat is as hard to move off a box as
// off this machine.
const PeerHoldIdleTTL = warmSessionIdleTTL

// RemotePool is one box, by its record in config.json.
type RemotePool struct {
	config.Box
	// link is the one way to it: for the front's turns, for questions and for its pages.
	link        *relay.Box
	refusal     relay.Refusal // what it says of this machine's token
	delegations remotePoolDelegations
	page        usagePage
}

func poolOf(box config.Box) (p *RemotePool, err error) {
	p = &RemotePool{Box: box}
	p.link, err = relay.NewBox(relay.At{Name: box.Name, Address: box.Address, Pin: box.Pin, Token: string(box.Token), Near: box.Near,
		OnTailnet: thisHost.onTailnet, Refusal: &p.refusal}, PinnedTLSConfig)
	return p, err
}

func (p *RemotePool) name() string { return p.Name }

func (p *RemotePool) forFront() *relay.Box { return p.link }

// PinnedTLSConfig is the TLS policy for a box whose certificate is pinned: the
// certificate must hash to fingerprint (lowercase hex SHA-256 of the DER
// leaf) and nothing else is checked. An empty or wrong pin refuses every
// server, inside the handshake, before a byte of the request is written, so
// a credential is never sent to an endpoint that failed the pin.
func PinnedTLSConfig(fingerprint string) *tls.Config {
	return &tls.Config{
		MinVersion:            tls.VersionTLS12,
		InsecureSkipVerify:    true,
		VerifyPeerCertificate: pinnedCertificateVerifier(strings.ToLower(strings.TrimSpace(fingerprint))),
	}
}

var errPeerPinMismatch = errors.New("does not match the pin")

// pinnedCertificateVerifier compares the presented leaf against the pin.
//
// Constant-time, and it refuses on every path that is not a positive match: no
// certificate, no pin, wrong pin. A verifier that returns nil on any of those
// alongside InsecureSkipVerify accepts any TLS server on the internet as this
// peer, while looking, in review, exactly like a certificate check.
func pinnedCertificateVerifier(want string) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if want == "" {
			return errors.New("peer certificate pin is empty; refusing to verify")
		}
		if len(rawCerts) == 0 {
			return errors.New("peer presented no certificate")
		}
		got := CertificateFingerprint(rawCerts[0])
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			return fmt.Errorf("peer certificate fingerprint %s %w", got, errPeerPinMismatch)
		}
		return nil
	}
}

const (
	// remotePoolAdminTimeout is how long somebody who looks waits for a box.
	remotePoolAdminTimeout = 3 * time.Second
	// remotePoolBackgroundReadTimeout is how long a read of its usage page may take. Cut at
	// 3 s a slow network never delivered that of a box with 19 accounts (2026-12-22).
	remotePoolBackgroundReadTimeout = 15 * time.Second
	// remotePoolAdminTTL is how long a page counts as current, and a failed read keeps
	// everybody from the next one. So N readers cost a box as much as one.
	remotePoolAdminTTL = 10 * time.Second
	// remotePoolAdminMaxBody is so that a peer cannot make this daemon allocate
	// without bound. An account takes up to 17 kB of its page, unpacked.
	remotePoolAdminMaxBody = 16 << 20
)

// AdminSnapshot is the usage page of a box as this daemon read it last.
type AdminSnapshot struct {
	Body []byte
	// Rows are its accounts, the body decoded.
	Rows []AccountUsageStatus
	// At is when it was read, zero for never.
	At time.Time
	// Reachable: the last read got it. Else Err is why not, and Failing since when none does.
	Reachable bool
	Err       string
	Failing   time.Time
}

// usagePage keeps the page of a box. A read that fails, or that gets something else than a
// page, leaves the one before with its time: that a box is empty and that it did not answer
// are opposite facts.
type usagePage struct {
	mu      sync.Mutex
	last    AdminSnapshot
	tried   time.Time     // when the last read ended
	reading chan struct{} // closed once the read under way has ended, nil for none
}

// usageForDecision is the page, read anew if it is no longer current. It waits for that until
// deadline, and for a zero one not at all.
func (p *RemotePool) usageForDecision(deadline time.Time) AdminSnapshot {
	p.page.mu.Lock()
	reading := p.page.reading
	if reading == nil && time.Since(p.page.tried) >= remotePoolAdminTTL {
		reading = make(chan struct{})
		p.page.reading = reading
		go func() { // whoever asked may leave: the next one wants it too
			defer close(reading)
			ctx, cancel := context.WithTimeout(context.Background(), remotePoolBackgroundReadTimeout)
			defer cancel()
			body, err := p.adminFetch(ctx, remotePoolUsagePath)
			p.page.take(body, err)
		}()
	}
	p.page.mu.Unlock()
	if wait := time.Until(deadline); reading != nil && wait > 0 {
		select {
		case <-reading:
		case <-time.After(wait):
		}
	}
	return p.cachedUsage()
}

// cachedUsage is the last page, and asks nobody.
func (p *RemotePool) cachedUsage() AdminSnapshot {
	p.page.mu.Lock()
	defer p.page.mu.Unlock()
	return p.page.last
}

// take keeps what a read got.
func (k *usagePage) take(body []byte, err error) {
	now := time.Now()
	var rows []AccountUsageStatus
	if err == nil {
		rows, err = pageRows(body)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.tried, k.reading = now, nil
	if err == nil {
		k.last = AdminSnapshot{Body: body, Rows: rows, At: now, Reachable: true}
		return
	}
	k.last.Reachable, k.last.Err = false, err.Error()
	if k.last.Failing.IsZero() {
		k.last.Failing = now
	}
}

// pageRows is the accounts of a usage page. A field that a box of another build writes in
// another way counts as absent, and costs no account.
func pageRows(page []byte) (rows []AccountUsageStatus, err error) {
	if json.Unmarshal(page, &rows) != nil {
		var fields []map[string]json.RawMessage
		if err := json.Unmarshal(page, &fields); err != nil {
			return nil, errors.New("its usage page did not decode")
		}
		rows = make([]AccountUsageStatus, len(fields))
		for i := range fields {
			for name, value := range fields[i] {
				field, _ := json.Marshal(map[string]json.RawMessage{name: value})
				if json.Unmarshal(field, new(AccountUsageStatus)) == nil {
					_ = json.Unmarshal(field, &rows[i])
				}
			}
		}
	}
	return rows, nil
}

// budgetRow is a row of a box's page as budgetAccount takes one. A daemon that does not date
// its rows read them with the page.
func (s AdminSnapshot) budgetRow(row AccountUsageStatus) AccountUsageStatus {
	row.Provider = accountProviderFor(row.Provider)
	if row.UsageFetchedAt.IsZero() {
		row.UsageFetchedAt = s.At
	}
	return row
}

// newSession is what the account's own machine says of a new chat on it, nil without a reading.
func (row AccountUsageStatus) newSession() *selectacct.NewSessionVerdict {
	if row.Normalized == nil {
		return nil
	}
	return row.Normalized.NewSession
}

// adminFetch reads an admin path from the peer, for as long as ctx.
func (p *RemotePool) adminFetch(ctx context.Context, path string) ([]byte, error) {
	page, err := p.forFront().Page(ctx, path, remotePoolAdminMaxBody)
	if err != nil {
		return nil, err
	}
	if page.Status != http.StatusOK {
		// Deliberately does not include the body: a peer's error page is not
		// something to splice into this daemon's own output.
		return nil, fmt.Errorf("peer returned %d %s", page.Status, http.StatusText(page.Status))
	}
	return page.Body, nil
}

// remotePoolUsagePath is the peer's account snapshot. It is admin-gated, so a
// peer that enforces a token needs a token in its record here.
const remotePoolUsagePath = "/_subrouter/usage-status"

// remotePoolDelegations remembers which sessions are currently being served by
// the peer.
//
// This exists for prompt-cache warmth, which is per ACCOUNT, not per pool.
// Without it, every turn re-runs local selection, so the moment a local 5h
// window rolls mid-conversation the session snaps back to a local account and
// cold-caches. Warmth on the peer's side needs nothing extra: forwarding a
// stable X-Subrouter-Session lets the peer's own sticky assignment keep the
// conversation on one of its accounts.
type remotePoolDelegations struct {
	mu      sync.Mutex
	entries map[string]remotePoolDelegation
	// lastClaim numbers pre-claims so a forward can drop only its own.
	lastClaim uint64
}

// remotePoolDelegation records not just THAT a session is delegated but WHERE
// it landed. Without the account, the only answer this daemon could give about
// a delegated session was its local sticky assignment -- the account selection
// picked before the request left -- which is not the account that served it.
type remotePoolDelegation struct {
	Until time.Time
	// Account is the PEER's account, as named by its X-Subrouter-Account
	// response header. Empty when the peer is older than that header, which is
	// honestly "somewhere on the peer" rather than a wrong local name.
	Account string
	Peer    string
	// AnsweredAt is when one of the session's model turns was last answered
	// (Server.noteAnswered): from then its cache lasts an hour (cacheGone).
	AnsweredAt time.Time `json:",omitzero"`
	// claim is non-zero while the entry is only a forward's pre-claim
	// (claimTarget): the peer has not served the session yet. A set or touch -- the
	// peer serving it -- confirms the entry and zeroes this. Unexported, so
	// never persisted.
	claim uint64
}

// holdUntil is a hold's deadline on the WALL clock. now.Add keeps now's
// monotonic reading, and Go compares two times by that reading alone when both
// carry one. On darwin the monotonic clock stops while the machine sleeps, so
// a hold set before a two-hour lid-close was still live on waking and sent the
// session to a peer account whose cache had gone cold. Stripped, every
// comparison with Until reads the wall clock, and the idle bound includes
// sleep, as it always included the time the daemon was down across a restart
// (peer-holds.json stores the wall-clock deadline; a restart ends no hold).
// PATCHES §54.
func holdUntil(now time.Time, ttl time.Duration) time.Time {
	return now.Add(ttl).Round(0)
}

// lookup returns the live delegation for a session, so callers can report
// where it is actually being served.
func (d *remotePoolDelegations) lookup(key string, now time.Time) (remotePoolDelegation, bool) {
	if key == "" {
		return remotePoolDelegation{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.entries[key]
	if !ok {
		return remotePoolDelegation{}, false
	}
	if now.After(entry.Until) {
		delete(d.entries, key)
		return remotePoolDelegation{}, false
	}
	return entry, true
}

// set records that the peer served one of the session's turns on account.
func (d *remotePoolDelegations) set(key string, now time.Time, ttl time.Duration, account, peer string) {
	if key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.setLocked(key, now, ttl, account, peer)
}

func (d *remotePoolDelegations) setLocked(key string, now time.Time, ttl time.Duration, account, peer string) {
	if d.entries == nil {
		d.entries = map[string]remotePoolDelegation{}
	}
	// Prune while we hold the lock; nothing else sweeps this map.
	for existing, entry := range d.entries {
		if now.After(entry.Until) {
			delete(d.entries, existing)
		}
	}
	// Keep the last known account when a refresh cannot name one, rather than
	// downgrading a precise answer to a vague one.
	if prev, ok := d.entries[key]; ok && account == "" {
		account = prev.Account
	}
	entry := remotePoolDelegation{Until: holdUntil(now, ttl), Account: account, Peer: peer}
	if prev, ok := d.entries[key]; ok {
		entry.AnsweredAt = prev.AnsweredAt
	}
	d.entries[key] = entry
}

// answered notes when the box last answered the session on the model of the hold.
func (d *remotePoolDelegations) answered(key string, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry, ok := d.entries[key]; ok {
		entry.AnsweredAt = at
		d.entries[key] = entry
	}
}

// setIfHeld is set for a box that has taken the session on account: it writes only while
// the session's live entry still names that account (or names none). Another turn of the
// session may have moved the hold elsewhere meanwhile, or ended it, and then the next turn
// must not go back (PATCHES §71.4).
func (d *remotePoolDelegations) setIfHeld(key string, now time.Time, ttl time.Duration, account, peer string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry, ok := d.entries[key]; ok && !now.After(entry.Until) && holdNames(entry, account) {
		d.setLocked(key, now, ttl, account, peer)
	}
}

// clearIfHeldOn ends the session's hold only while it names account: a turn refused on
// account ends that hold, never a newer one another turn of the session has set
// elsewhere since.
func (d *remotePoolDelegations) clearIfHeldOn(key, account string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry, ok := d.entries[key]; ok && holdNames(entry, account) {
		delete(d.entries, key)
	}
}

func holdNames(entry remotePoolDelegation, account string) bool {
	return entry.Account == "" || strings.EqualFold(entry.Account, account)
}

// claimTarget holds a session for the peer BEFORE a forward leaves, so that a
// concurrent request of the session follows it there, to the SAME account, instead
// of reading the fresh pick's local pin as warm and splitting the conversation
// across two pools (PATCHES §31). It only ever inserts: over a live hold it changes
// nothing and returns 0. Otherwise the id it returns is for release, when the peer
// did not serve.
func (d *remotePoolDelegations) claimTarget(key string, now time.Time, ttl time.Duration, peer, account string) uint64 {
	if key == "" {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry, ok := d.entries[key]; ok && !now.After(entry.Until) {
		return 0
	}
	if d.entries == nil {
		d.entries = map[string]remotePoolDelegation{}
	}
	d.lastClaim++
	d.entries[key] = remotePoolDelegation{Until: holdUntil(now, ttl), Account: account, Peer: peer, claim: d.lastClaim}
	return d.lastClaim
}

// release drops a pre-claim the peer never served: there is no warmth there to
// protect. It removes the entry only while it is still exactly that pending
// claim. Once a request the peer served has set or touched it, or it was
// cleared and claimed again by another forward, it is not this call's to drop.
func (d *remotePoolDelegations) release(key string, id uint64) {
	if key == "" || id == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry, ok := d.entries[key]; ok && entry.claim == id {
		delete(d.entries, key)
	}
}

func (d *remotePoolDelegations) clear(key string) {
	if key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.entries, key)
}

// remotePoolInboundHop reads the loop-guard depth off an incoming request.
func remotePoolInboundHop(r *http.Request) int {
	if r == nil {
		return 0
	}
	hop, err := strconv.Atoi(strings.TrimSpace(r.Header.Get(remotePoolHopHeader)))
	if err != nil || hop < 0 {
		return 0
	}
	return hop
}

// remotePoolDelegated reports whether this session is already being served by
// a peer and should skip local selection entirely.
func (s Server) remotePoolDelegated(agentType, sessionID string) bool {
	_, _, ok := s.peerHold(session.ScopedSessionKey(agentType, sessionID))
	return ok
}

// headerForPeer is the head of a turn as a peer gets it, or a description of the turn.
func (s Server) headerForPeer(r *http.Request, agentType, sessionID string) http.Header {
	header := http.Header{}
	for key, values := range r.Header {
		if isHopByHopHeader(key) {
			continue
		}
		for _, value := range values {
			header.Add(key, value)
		}
	}
	// The peer picks its own account and injects its own credential, so ours
	// must not travel. Leaving it on would also hand a local token to a machine
	// that has no use for it.
	session.StripSubrouterHeaders(header)
	stripOutboundForwardingHeaders(header)
	header.Del("Authorization")
	header.Del("X-Api-Key")
	// A CLIENT-supplied target must never cross a hop: only this daemon's own
	// ranking names one.
	header.Del(remotePoolTargetAccountHeader)
	// X-Subrouter-Agent is load-bearing, not a nicety. The peer derives the
	// provider from agent type and NOT from the path, defaulting to codex; a
	// forwarded Claude request without it asks the peer's codex pool and comes
	// back "no accounts available" while its Claude pool sits idle.
	header.Set("X-Subrouter-Agent", agentType)
	if sessionID != "" {
		// Gives the peer a stable key for its own sticky assignment, which is
		// what keeps a conversation on one of its accounts across turns.
		header.Set("X-Subrouter-Session", sessionID)
	}
	// The model the client asked for, which a rewrite to Opus takes out of
	// the body; the peer's token recorder reads it (PATCHES §119).
	if model := clientModel(r); model != "" {
		header.Set(clientModelHeader, model)
	}
	header.Set(remotePoolHopHeader, strconv.Itoa(remotePoolInboundHop(r)+1))
	if name := statedClient(r); name != "" {
		header.Set(ClientNameHeader, name)
	}
	return header
}

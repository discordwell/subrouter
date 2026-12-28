package proxy

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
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

	// remotePoolDialTimeout bounds the way to a box, so that a dead one costs a bounded wait.
	remotePoolDialTimeout = 2 * time.Second

	// remotePoolResponseHeaderTimeout bounds the wait for the head of an answer: a warm
	// connection whose other end is gone just stops receiving. A daemon of an older build
	// that passes a turn on here waits as long, so what a turn does before its answer has
	// to fit in it (forwardedGateWait).
	remotePoolResponseHeaderTimeout = 30 * time.Second

	// remotePoolMaxIdleConns is how many idle connections are kept for the next question.
	remotePoolMaxIdleConns = 32

	// remotePoolIdleConnTimeout closes a connection idle this long, just under the 620 s
	// after which the box closes it (workerIdleTimeout in cmd/subrouter).
	remotePoolIdleConnTimeout = 10 * time.Minute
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

// remotePoolDelegationTTLFor is how long a session idles on the peer before it
// re-ranks. For every agent it is the SAME idle bound that holds a session on
// a local account (warmSessionIdleTTL), so a conversation is exactly as hard
// to move off the peer as off a local account: stuck while it is warm, free to
// re-rank once it has gone cold. A longer peer hold kept cold sessions on the
// peer past the point where moving costs nothing, and a shorter one would move
// live ones. Codex held for 2h until the warm rule covered it (PATCHES §21).
func remotePoolDelegationTTLFor(agentType string) time.Duration {
	return warmSessionIdleTTL
}

// PeerHoldIdleTTL is how long a peer hold lasts with no turn.
const PeerHoldIdleTTL = warmSessionIdleTTL

// RemotePool is the configured peer daemon. A nil *RemotePool disables the
// whole feature, which is what keeps it inert for everyone who has not opted in.
type RemotePool struct {
	URL   *url.URL
	Token string
	// SharesClients: config.json says that this box's client machines are this daemon's too.
	SharesClients bool
	// AllowFrom restricts which callers may spend the peer's accounts. Empty
	// means open to every caller.
	//
	// This matters on a SHARED daemon. Falling through to a peer spends
	// somebody's personal subscription, and on a box shared by several users an
	// unrestricted peer quietly turns one person's accounts into everyone's
	// overflow capacity. Scoping it to the owner's own addresses makes the
	// donation deliberate rather than a side effect of being dry.
	AllowFrom []*net.IPNet

	// Fingerprint pins the peer's TLS certificate: lowercase hex SHA-256 over
	// the DER leaf, the value CertificateFingerprint produces and the box logs
	// at startup. Empty means "no pin", which is NOT "trust anything" -- see
	// peerTLSConfig.
	//
	// Peers are self-signed by design (see internal/proxy/identity.go), so a pin
	// is how a peer is identified at all. There is no CA to fall back on, which
	// makes this the entire trust decision for a public peer.
	Fingerprint string

	// Name is how this peer is named in logs, holds and X-Subrouter-Peer: the
	// box's in config.json. Empty, the peer is named by URL.Host.
	Name string

	client      *http.Client
	delegations remotePoolDelegations
	admin       remotePoolAdminCache
	decoded     decodedUsage
	tailnet     *peerTailnet
	front       frontBox
	// refusal is what the peer says of this machine's token.
	refusal relay.Refusal
}

// WithFingerprint pins the peer's certificate. Without a pin the dialer falls back to
// ORDINARY CA VALIDATION, which refuses a self-signed peer outright, so forgetting it costs
// a connection and never an unverified one.
func (p *RemotePool) WithFingerprint(fingerprint string) *RemotePool {
	if p == nil {
		return nil
	}
	p.Fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	p.client.Transport.(*http.Transport).TLSClientConfig = p.peerTLSConfig(nil)
	return p
}

// peerTLSConfig is the TLS policy for talking to this peer.
func (p *RemotePool) peerTLSConfig(nextProtos []string) *tls.Config {
	config := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: nextProtos}
	if p.Fingerprint == "" {
		// No pin configured: keep ordinary CA validation. This is the
		// fail-closed direction -- a self-signed peer (which is what our boxes
		// are) is REFUSED rather than accepted unverified.
		return config
	}
	// With a pin, the pin IS the validation. InsecureSkipVerify disables name
	// and chain checking, which is correct here -- the certificate is
	// self-signed and carries no SANs -- but it is also exactly how this check
	// becomes decorative, so the verifier below must never return nil without
	// having compared something.
	config.InsecureSkipVerify = true
	config.VerifyPeerCertificate = pinnedCertificateVerifier(p.Fingerprint)
	return config
}

// PinnedTLSConfig is the peer link's pinned TLS policy for another client of
// a box's public listener (`sr`'s public admin path, PATCHES §43.2): the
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

// Peer control-plane reads: the peer's raw admin JSON.
const (
	// remotePoolAdminTimeout bounds the WHOLE request, not just the dial.
	//
	// p.client has no total timeout, and its header timeout ends at the headers: a
	// half-open tailnet connection that answers and then stalls its body would block the
	// read for good, inside a handler of the daemon.
	remotePoolAdminTimeout = 3 * time.Second
	// remotePoolBackgroundReadTimeout is the same bound on the usage read a
	// routing decision starts. No decision waits longer than
	// remotePoolDecisionFetchBudget for it, and cut at 3 s a slow network never
	// delivered the 310 kB body of a box with 19 accounts: on 2026-12-22 the
	// laptop ranked without them from its restart on (PATCHES §149).
	remotePoolBackgroundReadTimeout = 15 * time.Second
	// remotePoolAdminTTL keeps an open board from hammering the peer's
	// daemon. Shared across page loads, so N tabs cost the same as one.
	remotePoolAdminTTL = 10 * time.Second
	// remotePoolAdminMaxBody is so that a peer cannot make this daemon allocate
	// without bound.
	remotePoolAdminMaxBody = 1 << 20
)

// remotePoolAdminCache holds the last GOOD response per path.
//
// The retention is the point: on any failure -- dial, status, decode -- the previous payload is
// returned with its original timestamp and Reachable false. Returning empty
// would render a reachable-but-blipping peer as a pool with no accounts, which
// is the one reading that must never be produced: "the box is empty" and "the
// box did not answer" are opposite operational facts.
type remotePoolAdminCache struct {
	mu      sync.Mutex
	entries map[string]remotePoolAdminEntry
	// inflight is the single-flight background fetch per path started by
	// usageForDecision; closed when it has written its result here.
	inflight map[string]chan struct{}
}

type remotePoolAdminEntry struct {
	body []byte
	at   time.Time
	err  string
	// failing is when the first fetch failed after the last good one.
	failing time.Time
	// tried is when the last fetch FINISHED, success or not. The decision
	// path's refresh clock (usageForDecision): a peer whose fetches fail is
	// retried once per remotePoolAdminTTL, not on every decision.
	tried time.Time
}

// AdminSnapshot is a peer admin read: the body, when it was actually measured,
// and whether THIS read reached the peer. A false Reachable with a non-zero At
// is stale-but-real data; a false Reachable with a zero At is no data at all.
type AdminSnapshot struct {
	Body      []byte
	At        time.Time
	Reachable bool
	Err       string
	// Failing is since when no read has reached the peer.
	Failing time.Time
}

// AdminGet reads an admin path from the peer, cached and last-good-retaining.
//
// The bearer token never leaves this package: callers name a path and get bytes.
func (p *RemotePool) AdminGet(ctx context.Context, path string) AdminSnapshot {
	if p == nil || p.URL == nil {
		return AdminSnapshot{Err: "no peer configured"}
	}
	p.admin.mu.Lock()
	if p.admin.entries == nil {
		p.admin.entries = map[string]remotePoolAdminEntry{}
	}
	cached, hasCached := p.admin.entries[path]
	if hasCached && time.Since(cached.at) < remotePoolAdminTTL && cached.err == "" {
		p.admin.mu.Unlock()
		return AdminSnapshot{Body: cached.body, At: cached.at, Reachable: true}
	}
	p.admin.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, remotePoolAdminTimeout)
	defer cancel()
	body, err := p.adminFetch(ctx, path)
	return p.admin.store(path, body, err)
}

// store records one fetch's result under the last-good rule and returns what
// a reader now sees. Shared by AdminGet and the decision path's background
// fetch, so both write the one cache the same way.
func (c *remotePoolAdminCache) store(path string, body []byte, err error) AdminSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]remotePoolAdminEntry{}
	}
	if err != nil {
		// Keep the last good body and its ORIGINAL timestamp, so the board can
		// say how stale it is rather than implying it is current.
		cached := c.entries[path]
		cached.err = err.Error()
		cached.tried = time.Now()
		if cached.failing.IsZero() {
			cached.failing = cached.tried
		}
		c.entries[path] = cached
		return AdminSnapshot{Body: cached.body, At: cached.at, Reachable: false, Err: err.Error(), Failing: cached.failing}
	}
	now := time.Now()
	entry := remotePoolAdminEntry{body: body, at: now, tried: now}
	c.entries[path] = entry
	return AdminSnapshot{Body: entry.body, At: entry.at, Reachable: true}
}

// adminFetch reads an admin path from the peer. The client has no timeout of its
// own, so ctx must bound the whole read, body included.
func (p *RemotePool) adminFetch(ctx context.Context, path string) ([]byte, error) {
	target := *p.URL
	path, query, _ := strings.Cut(path, "?")
	target.Path = strings.TrimSuffix(target.Path, "/") + path
	target.RawQuery = strings.Trim(target.RawQuery+"&"+query, "&")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Deliberately does not include the body: a peer's error page is not
		// something to splice into this daemon's own output.
		return nil, fmt.Errorf("peer returned %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, remotePoolAdminMaxBody))
}

// routingCapacity is what the decision line says of the local account that
// selection chose.
type routingCapacity struct {
	// BelowFloor is selection's own verdict: this pick is draining the pool
	// rather than spending it.
	BelowFloor bool
	// Headroom is the lower of the selected account's long and short windows.
	Headroom float64
	// Known is false when the number above is a seed, an optimistic default,
	// or an entry the daemon has not yet filled from a usage fetch, rather
	// than a live measurement. Presence of a score is NOT enough: a restarted
	// daemon holds entries reading 1.0 until its first fetch lands.
	Known bool
}

// remotePoolUsagePath is the peer's account snapshot. It is admin-gated, so a
// peer that enforces a token needs a token in its record here.
const remotePoolUsagePath = "/_subrouter/usage-status"

// remotePoolAccountUsage mirrors the peer's usage-status rows. Only the fields
// this daemon reads are modelled; the endpoint carries considerably more.
type remotePoolAccountUsage struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	// AuthMode tells an OAuth row from an API-key one. Only OAuth rows carry
	// a verdict at all: an API-key row is never checked, so its
	// auth_checked:false is not a cut sweep and must not read as one.
	AuthMode string `json:"auth_mode"`
	// NewSession is the box's own verdict on a new session placed on this account now
	// (PATCHES §31), nil for an account with no reading.
	Normalized struct {
		NewSession *selectacct.NewSessionVerdict `json:"new_session"`
	} `json:"normalized"`
	// The rest is what the budget model reads of a row (PATCHES §146.1).
	Label              optional[string]                           `json:"label"`
	PlanType           optional[string]                           `json:"plan_type"`
	Windows            optional[[]accounts.UsageWindow]           `json:"windows"`
	Resets             optional[[]accounts.HeldReset]             `json:"resets"`
	ComplimentaryReset optional[*accounts.ComplimentaryResetInfo] `json:"complimentary_reset"`
	UsageFetchedAt     optional[time.Time]                        `json:"usage_fetched_at"`
	SessionBurn        optional[float64]                          `json:"session_burn"`
	SessionHours       optional[float64]                          `json:"session_hours"`
	SessionCap         optional[int]                              `json:"session_cap"`
	ResetNext          optional[bool]                             `json:"reset_next"`
	First              optional[*First]                           `json:"first"`
	Keeps              optional[float64]                          `json:"keeps"`
	Burn               optional[UsageBurn]                        `json:"burn"`
}

// optional is a field that reads as absent when it does not decode, so that it
// cannot cost a row, or the whole body, the fields routing needs.
type optional[T any] struct{ value T }

func (o *optional[T]) UnmarshalJSON(data []byte) error {
	var value T
	if json.Unmarshal(data, &value) == nil {
		o.value = value
	}
	return nil
}

// budgetRow is the row as budgetAccount takes one, with how far each model runs short
// here. A daemon that does not date its rows read them with the body.
func (u remotePoolAccountUsage) budgetRow(bodyAt time.Time, scarce map[string]float64) AccountUsageStatus {
	row := AccountUsageStatus{PlanType: u.PlanType.value, Windows: u.Windows.value, Resets: u.Resets.value,
		ComplimentaryReset: u.ComplimentaryReset.value, UsageFetchedAt: u.UsageFetchedAt.value, SessionBurn: u.SessionBurn.value, SessionHours: u.SessionHours.value,
		SessionCap: u.SessionCap.value, ResetNext: u.ResetNext.value, First: u.First.value, Keeps: u.Keeps.value, Burn: u.Burn.value, scarce: scarce}
	row.ID, row.Label, row.AuthMode = u.ID, u.Label.value, accounts.AuthMode(u.AuthMode)
	row.Provider = accountProviderFor(accounts.Provider(u.Provider))
	if row.UsageFetchedAt.IsZero() {
		row.UsageFetchedAt = bodyAt
	}
	return row
}

// decodedUsage is the rows of the last page that was read: one of 300 kB takes
// milliseconds to decode.
type decodedUsage struct {
	mu   sync.Mutex
	body []byte
	last []remotePoolAccountUsage
	err  error
}

// rows is a body, decoded. The caller must not change the rows.
func (d *decodedUsage) rows(body []byte) ([]remotePoolAccountUsage, error) {
	if len(body) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// The cache hands out one slice for each body it read, and d.body keeps it
	// from being reused.
	if len(body) != len(d.body) || &body[0] != &d.body[0] {
		d.body, d.last = body, nil
		d.err = json.Unmarshal(body, &d.last)
	}
	return d.last, d.err
}

// parseAllowFrom accepts a comma-separated list of CIDRs and bare IPs.
// "*" (or an empty string) means open. An entry that does not parse is dropped
// rather than silently widening the filter.
func parseAllowFrom(raw string) []*net.IPNet {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "*" {
		return nil
	}
	var nets []*net.IPNet
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, block, err := net.ParseCIDR(entry); err == nil {
			nets = append(nets, block)
			continue
		}
		if ip := net.ParseIP(entry); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return nets
}

// allows reports whether a caller at this address may use the peer.
func (p *RemotePool) allows(remoteIP string) bool {
	if p == nil {
		return false
	}
	if len(p.AllowFrom) == 0 {
		return true // open
	}
	ip := net.ParseIP(strings.TrimSpace(remoteIP))
	if ip == nil {
		// An unparseable source cannot be shown to be permitted, and this gate
		// guards someone's subscription. Fail closed.
		return false
	}
	for _, block := range p.AllowFrom {
		if block.Contains(ip) {
			return true
		}
	}
	return false
}

// NewRemotePool builds a peer from a base URL, or returns nil when unset.
// allowFrom is a comma-separated list of CIDRs/IPs; "" or "*" leaves it open.
func NewRemotePool(rawURL, token, allowFrom string) *RemotePool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return &RemotePool{
		URL:       parsed,
		Token:     strings.TrimSpace(token),
		AllowFrom: parseAllowFrom(allowFrom),
		client: &http.Client{
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: remotePoolDialTimeout}).DialContext,
				TLSHandshakeTimeout:   remotePoolDialTimeout,
				ResponseHeaderTimeout: remotePoolResponseHeaderTimeout,
				MaxIdleConns:          remotePoolMaxIdleConns,
				MaxIdleConnsPerHost:   remotePoolMaxIdleConns,
				IdleConnTimeout:       remotePoolIdleConnTimeout,
			},
			// Never follow a redirect into somewhere unintended.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (p *RemotePool) name() string {
	if p == nil {
		return ""
	}
	if p.Name != "" {
		return p.Name
	}
	if p.URL == nil {
		return ""
	}
	return p.URL.Host
}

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
// `srq serving` reported that placeholder as fact.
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

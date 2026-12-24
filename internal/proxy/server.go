package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

type CredentialBroker interface {
	Lease(context.Context, broker.LeaseRequest) (broker.Lease, error)
	Report(context.Context, string, broker.LeaseReport) error
}

type Server struct {
	Upstream            *url.URL
	CodexUpstream       *url.URL
	APIUpstream         *url.URL
	ClaudeUpstream      *url.URL
	KimiUpstream        *url.URL
	ZAIUpstream         *url.URL
	OpenRouterUpstream  *url.URL
	DeepSeekUpstream    *url.URL
	TogetherUpstream    *url.URL
	FireworksUpstream   *url.URL
	OpenCodeZenUpstream *url.URL
	GrokUpstream        *url.URL
	// GrokSubscriptionUpstream is where a Grok subscription (device-code
	// OAuth) terminates; API-key accounts keep GrokUpstream.
	GrokSubscriptionUpstream *url.URL
	QwenUpstream             *url.URL
	QwenTokenUpstream        *url.URL
	QwenAnthropicUpstream    *url.URL
	// ClaudeSocketStatus reports serve's opt-in Claude Code Unix socket
	// (SUBROUTER_CLAUDE_SOCKET, PATCHES section 29) as `claude_socket` in
	// health. nil when the socket is not configured, and health is unchanged.
	// The socket fails soft -- TCP serves on -- so health is the only place a
	// dead one shows, and a client in socket mode hangs silently without it.
	ClaudeSocketStatus func() string
	// ClaudeSocketGuard is the Claude socket's guard (claude_socket_guard.go),
	// reported as claude_socket_guard in the private listener's health. nil
	// when the socket is not configured. The socket puts it in front of the
	// private listener's whole handler when it starts serving.
	ClaudeSocketGuard *ClaudeSocketGuard
	// LegacyStoreAttestation keeps v1/direct loopback clients compatible. A
	// supervisor with a private v2 data socket disables this public proof path.
	LegacyStoreAttestation bool
	Accounts               []accounts.Account
	AccountRef             *AccountRef
	Sessions               *session.Store
	Scheduler              selectacct.Scheduler
	SchedulerRef           *selectacct.SchedulerRef
	// SessionBurnFile is where what sessions were measured to spend is kept for
	// the next start, "" for nowhere.
	SessionBurnFile string
	// admission is the controller-wide physical-attempt gate. It is a pointer
	// so value copies of Server made by Handler and middleware share one queue,
	// and normalized() takes it from AccountRef.sharedAdmission so the two
	// listeners' handlers (each built from its own copy) share it too.
	admission     *admissionControl
	UsageScoreTTL time.Duration
	// ReadyCheck gates supervisor readiness on asynchronous startup state that
	// must be coherent before this worker may receive traffic.
	ReadyCheck    func() error
	ScoreAccounts func(context.Context, []accounts.Account) ([]selectacct.Score, int)
	// startBackgroundScoreRefresh, when set, starts the refresh a request
	// hands off (refreshUsageScoresForRequest) in place of `go run()`. Test
	// seam, so a test can run it to completion or hold it; nil in production.
	startBackgroundScoreRefresh func(run func())
	// RefreshAccountFn, when set, replaces the default OAuth refresh path. Test
	// seam for simulating dead/expired refresh tokens; nil in production.
	RefreshAccountFn func(context.Context, accounts.Account) (accounts.Account, error)
	// CredentialBroker selects a team account and returns an access-only,
	// short-lived lease. When configured, local refresh-token stores and the
	// local scheduler are bypassed entirely.
	CredentialBroker    CredentialBroker
	Transport           http.RoundTripper
	Logger              *slog.Logger
	ActiveSessions      *ActiveSessions
	RequireSessionLease bool
	// ForwardSessionHeaders preserves the selected session identity across an
	// explicitly configured Subrouter-to-Subrouter delegation hop.
	ForwardSessionHeaders bool
	// RemotePool is a peer Subrouter to fall through to when this daemon's own
	// pool cannot serve. Nil disables it entirely. See remote_pool.go.
	RemotePool *RemotePool
	// RemotePeers is every configured peer, in configuration order (PATCHES
	// §31, D0); when set it supersedes RemotePool. Read both only through
	// s.peers() (remote_pool_peers.go).
	RemotePeers []*RemotePool
	// PeerSet is the peers file, re-read while serving (PATCHES §125); while
	// the file exists its set supersedes both fields above.
	PeerSet *PeerSet
	// Front takes the turns of this daemon's clients to the boxes of their chats
	// and does the waiting (front.go). FrontPin is this daemon's own certificate,
	// by which a box can send a turn here, "" when none can.
	Front             *relay.Front
	FrontPin          string
	sessionLeases     *sessionLeaseStore
	cutoverChallenges *cutoverChallengeRegistry
	// quotaResetGate serializes automatic rate-limit-reset redemptions across
	// every handler in this daemon. Server is copied per request, so the gate
	// has to be a pointer; normalized() fills it.
	quotaResetGate *quotaResetGate
	// StreamDrops counts dropped response streams by which side ended them,
	// so the expected client-hangup case is countable without a log line each.
	StreamDrops *StreamDropStats
	// Traffic counts client request outcomes for /_subrouter/traffic, which
	// the macOS bake gate compares across worker generations.
	Traffic *TrafficStats
	// ReleaseStatePath, when set, names the deploy scripts' release state
	// file; /_subrouter/health then reports it as "release".
	ReleaseStatePath string
	Lifecycle        *Lifecycle
	// Hold holds a proxied request through a transient upstream failure and
	// retries it, instead of answering the failure at once (hold.go, PATCHES
	// §58). Nil is off: the handler answers every failure immediately, as it
	// did before. serve sets it (NewHoldPolicy).
	Hold *HoldPolicy
	// bodies bounds the request bodies kept in memory (turn_body.go). Nil is
	// the process's one budget; tests set their own.
	bodies *bodyBudget
	// OutageSpill serves a turn whose local upstream could not be reached
	// (a lookup, dial or TLS handshake that failed) from a peer, for that
	// turn only, at most at its rate (outage_spill.go, PATCHES §59). Nil is
	// off: the failure is answered or held as before. serve sets it
	// (NewOutageSpillPolicy).
	OutageSpill *OutageSpillPolicy
	// PeerDownGrace is how long a peer must answer nothing, on any
	// connection, while this machine is online, before its breaker finds it
	// down (remotePoolBreaker.failure, PATCHES §67). Finding it down ends no
	// hold: each chat held there is placed as a refugee on its next turn. Zero
	// turns off only the silence rule: the peer is then found down at the first
	// opening that gateway attribution and §54 blame on it. serve sets it
	// (DefaultPeerDownGrace).
	PeerDownGrace time.Duration
	// ClientRetryAfterMax caps the Retry-After of this daemon's own 503s to
	// an end client: the spent pool's and the stranded give-up's
	// (clientRetryAfter, PATCHES §78). The body keeps the real wait. Zero is
	// off: the header is the whole wait, as before. serve sets it
	// (DefaultClientRetryAfterMax).
	ClientRetryAfterMax time.Duration
	// refugeeSlotsOverride replaces refugeeSlotsFor's cap.
	refugeeSlotsOverride func(peer, account, poolModel string) int
	AdminToken           string
	// AllowUnauthenticatedAdmin is no longer consulted by authorizeAdmin.
	// Owner decision 8 (2026-09 upstream merge, round 2) took upstream's
	// tokenless fallback: with no AdminToken and no AccountImportToken
	// configured, any caller of the PRIVATE handler is admin, opt-in or not.
	// The field stays only so existing callers compile: serve still accepts
	// --allow-unauthenticated-admin (unit files that pass it must start) and
	// copies it here, but serve no longer has an admin-token bind refusal and
	// nothing reads this field. The public listener grants admin to nobody
	// (publicSurface).
	AllowUnauthenticatedAdmin bool
	// ShadowHealthKey is an ephemeral, per-process attestation key used only by
	// the optional shadow rehearsal. Nil keeps the normal health response.
	ShadowHealthKey []byte
	// AccountImportToken authorizes only the protected account-import endpoint.
	// It is intentionally distinct from AdminToken, which can read operational
	// state and transcripts.
	AccountImportToken string
	// PublicURL is the public origin this server is reached at (serve's
	// --public-url), if any. Its host is accepted as a Host header on a
	// loopback admin request alongside the loopback names, for a reverse proxy
	// on the same machine that serves that name. See loopbackAdminHostAllowed.
	PublicURL string
	// MachinePolicy caps how many distinct machines may share one account and
	// keeps one machine on an account at a time. Nil or off means no policy,
	// which is the fail-open direction.
	MachinePolicy *MachinePolicy
	// AutoRedeemRateLimitReset lets Codex quota failover spend a complimentary
	// rate-limit-reset credit when EVERY account in the pool is cooked, rather
	// than passing the upstream quota error back and interrupting the turn.
	// Off by default: the credits are finite and do not regenerate, so the
	// daemon only spends one where a human opted in. See
	// codex_quota_reset_failover.go for the bounds that apply once it is on.
	AutoRedeemRateLimitReset bool
	// AccountReserves holds back a fraction of an account's WEEKLY budget from
	// the pool, keyed by bare account ID. Meant for the one account a person
	// can log into directly: when the pool drains everything, that sliver is
	// what is left to diagnose the pool with. Empty means everything is fully
	// poolable, which is the previous behaviour. The holdout is lifted in the
	// last day before the account's weekly roll (PATCHES §60).
	AccountReserves map[string]float64
	// TailnetAuth authenticates callers with the tailnet itself instead of a
	// token, for self-hosted servers whose port is already restricted to a
	// tailnet by ACL. Identity comes from this machine's tailscaled, so it is
	// an assertion about a WireGuard-authenticated peer rather than a claim
	// carried in the request. Nil disables the mode, which is the default and
	// the only supported configuration for shared cloud deployments.
	TailnetAuth TailnetAuthorizer
	// LocalProxyToken protects provider proxy routes in cloud mode. Health and
	// readiness stay unauthenticated so supervisors can probe the daemon.
	LocalProxyToken string
	// AccessTokens is the store of NAMED access tokens (PATCHES §43): one
	// secret per caller, each membership or admin, with an expiry and a
	// revoked flag, re-read when the file changes. Nil, or no file, means
	// none. Additive only: see access_tokens.go. A pointer, because Server is
	// copied per request and into PublicHandler and they share one cache.
	AccessTokens *accesstoken.Checker
	// SharedClients copies client machines' tokens between boxes (PATCHES
	// §153). Nil shares none.
	SharedClients *SharedClients
	// PublicAdmin mounts the admin routes on the PUBLIC listener too, behind
	// named admin-role access tokens and nothing else (PATCHES §43.1): never
	// the static admin token, never the import token, never loopback, a
	// store handshake or a tailnet identity. serve sets it from
	// --public-admin / SUBROUTER_PUBLIC_ADMIN=1, off by default. Off, the
	// public listener is exactly what it was: no admin route mounted, admin
	// to nobody. It changes nothing on the private listener. See
	// public_admin.go.
	PublicAdmin bool
	// Lends is whether other machines can send turns here. Else only this
	// machine's agents spend its accounts.
	Lends bool
	// AllowLoopbackProxyWithoutToken exempts LOOPBACK callers from
	// LocalProxyToken, mirroring how authorizeAdmin treats loopback on the
	// admin surface. Off by default; remote callers are never exempt.
	//
	// It exists for clients that physically cannot present the token. The
	// ChatGPT/Codex desktop app is the case in hand: it honours exactly one
	// override, CODEX_API_BASE_URL, and has no way to set a header or a bearer,
	// so every /backend-api request it makes is a 401 no matter how the pool is
	// configured. The alternative was clearing LocalProxyToken outright, which
	// startup validation rightly refuses (a local-storage config with no secret
	// is a skipped key ceremony, not a choice) -- and which crash-looped this
	// daemon when tried. This is the narrower door: same outcome for a loopback
	// client, no change at all for anything off-box.
	AllowLoopbackProxyWithoutToken bool

	// PublicRateLimit controls the limiter on the PUBLIC listener only. Empty
	// means observe: log what would have been refused, refuse nothing. See
	// internal/proxy/ratelimit.go for why the default is not enforce.
	PublicRateLimit RateLimitMode
	MaxBodyBytes    int64
	Transcripts     *transcript.Recorder
	// CacheFlight collapses identical concurrent requests to read-heavy
	// polling endpoints into one upstream fetch. Nothing is stored between
	// requests; see request_coalesce.go for why there is no response cache.
	CacheFlight *singleFlight
	// TokenUsage counts tokens per hour, account, model, and client. Nil
	// disables accounting.
	TokenUsage *TokenUsageRecorder
	// ErrorEvents records failed upstream attempts with the account pool
	// state at that moment. Nil disables recording.
	ErrorEvents *ErrorEventLog
	// Bedrock, when set, enables the /bedrock/* SigV4 signing gateway.
	Bedrock *BedrockConfig
	// ClaudeFableAPIKey, when set, serves Claude Fable requests via this Anthropic
	// API key (x-api-key) instead of the subscription pool or Bedrock. It applies
	// ONLY to Fable; Opus/Sonnet/etc. continue to use the OAuth pool and never
	// touch this key.
	ClaudeFableAPIKey string

	// IdentityAccountID names the account that answers control-plane requests
	// (see controlPlanePath). Empty means "pick deterministically", which is
	// still stable -- this only chooses WHICH account is the stable one.
	IdentityAccountID string
	// IdentityPinRequired: Claude control-plane calls are answered by
	// IdentityAccountID or refused, never by a fallback account. serve sets it
	// when the Claude socket is configured (control_plane.go).
	IdentityPinRequired bool
	// IdentityOnly (SUBROUTER_IDENTITY_ONLY) keeps the IdentityAccountID
	// account out of inference, failover, the auto-switch and paid probes
	// (control_plane.go). Off by default.
	IdentityOnly bool
	// ClaudeFableCacheTTLUpgradeOff disables the Bedrock-path rewrite of bare
	// ephemeral cache_control blocks to the 1-hour TTL (see
	// upgradeEphemeralCacheTTL). Default off = upgrade enabled.
	ClaudeFableCacheTTLUpgradeOff bool
	// AzureCodex, when set, serves Codex Responses requests from Azure OpenAI
	// after the subscription pool has spent its retry budget and still failed,
	// and pins the session to Azure afterwards so later turns keep hitting the
	// same prompt cache. It never preempts the pool.
	AzureCodex *AzureCodexConfig
	// azureCodexSessions holds those pins.
	azureCodexSessions *azureCodexSticky
	CodexEgress        *CodexEgressConfig
	// CodexCapacityEventsPath is the JSONL file of Codex capacity events
	// (codex_capacity_events.go). Empty keeps them in memory only.
	CodexCapacityEventsPath string
	// AutoResetStateDir is the state directory where each account's last
	// claim is kept for the next worker generation (§93.2). Empty
	// keeps it in memory only.
	AutoResetStateDir string
	// CodexFaultInjection honors X-Subrouter-Test-Fault from loopback
	// (codex_regions.go). Off in production except for a live test.
	CodexFaultInjection   bool
	codexEgressSessions   *azureCodexSticky
	codexEgressTransports []http.RoundTripper
	codexRegions          *codexRegionHealth
	// codexEgressWebSocketDialers are outboundWebSocketDialer through each
	// egress, by proxy index.
	codexEgressWebSocketDialers []*websocket.Dialer
	codexCapacityEvents         *codexCapacityEventLog
	// Upstream's capacity history and per-session bans (#599, #622), its
	// shedding tracker and persist mode (#382, #486), its autonomous retry
	// (#505) and its Claude 8-minute overload ladder (#389) are not part of
	// this fork: PATCHES §27 keeps upstream 862a5a5's capacity marks "as
	// written", the 2m mark TTL and the 32k size cap, with capacity eviction
	// as the warm rule's one new exit (§20), and §58's hold is built on the
	// short Claude overload retries.
	CodexOverloadFailover *CodexOverloadFailoverConfig
	// overloadHeld counts requests currently waiting out an overload on
	// their own account, per provider.
	overloadHeld     *overloadHeldGauge
	recoveryCounters *recoveryCounterStore
	// codexCapacityCounters counts what the Codex capacity retry did
	// (same-account retries, switches, exhaustion, marks) for traffic.
	codexCapacityCounters      *codexCapacityCounterStore
	codexOverloadRerouteCounts *codexOverloadReroutes
	// codexWebSocketTurnRetryDelay overrides the websocket region retry's
	// backoff (upstream #666); a test seam, nil in production.
	codexWebSocketTurnRetryDelay func(attempt int) time.Duration
	// azureCodexRejects remembers request fields an Azure deployment refused.
	azureCodexRejects *azureCodexFieldMemory
	// claudeCosts holds Claude API-credit grants, metered spend, pacing, and
	// revoked OAuth credentials (claude_credit_state.go). Nil disables
	// credit pacing; keys then route in their ordinary tier.
	claudeCosts *claudeCostStore
	// claudeHealthFallback tracks Claude credential deaths for a server
	// without an AccountRef; with one, the ref's tracker is used.
	claudeHealthFallback *claudeCredentialHealth
	// FableBedrockPrimary, when true, routes Claude Fable requests to AWS Bedrock
	// FIRST, before the subscription pool, instead of using Bedrock only as a
	// fallback. It only takes effect when the Bedrock gateway is configured; a
	// non-2xx Bedrock response (or an unreachable Bedrock) falls through to the
	// normal pool path, which keeps its own Bedrock/API-key fallback. Applies
	// ONLY to Fable; other Claude models are unaffected.
	FableBedrockPrimary bool
	// tenantAccountImportAuthorized is set only on a server reached after the
	// MultiTenant router has validated its tenant key. Global remote imports
	// require a configured admin token instead.
	tenantAccountImportAuthorized bool
	// tenantControlAuthorized is likewise set only on a tenant-scoped server:
	// the MultiTenant router routes only tenantControlPaths here, and reaching
	// any of them already proved possession of the tenant key, so the scoped
	// admin reads need no further token. This is authentication DELEGATED
	// upstream — distinct from authorizeAdmin's tokenless fallback, which is a
	// deployment with no authentication at all.
	tenantControlAuthorized bool
	// publicSurface is set only on the copy PublicHandler builds for the
	// internet-facing listener, and authorizeAdmin refuses every request on it.
	//
	// PublicHandler blanks AdminToken so the admin secret is never a valid
	// credential on the public wire. Under upstream's tokenless fallback (owner
	// decision 8), a blank AdminToken reads as "no admin token configured" and
	// grants admin to any caller when no AccountImportToken is set either -- so
	// the blanking that protects the secret would, on its own, open the admin
	// gate to the internet. The admin routes are also not mounted there unless
	// serve runs with --public-admin (PATCHES §43.1), and then only for named
	// admin-role tokens (publicAdminGranted); this makes "no admin on the
	// public listener" a property of the gate as well, so a route later
	// promoted to public cannot inherit an open door.
	publicSurface bool
	// rootHealth answers a root health probe (rootHealthProbeRequest) in
	// proxyHandler; nil means handleHealth. PublicHandler sets it on its
	// credential-stripped copy to the configured server's health handler
	// (serverRoute.describesDaemon), so a probe there reports what
	// /_subrouter/health does on that listener, not auth "open".
	rootHealth http.Handler
}

// normalized fills the lazily-constructed collaborators. Both handlers need it,
// and it must run exactly once per handler build rather than per route.
func (s Server) normalized() Server {
	FreezeOpenAICompatibleProviders()
	if s.AccountRef != nil {
		s.AccountRef.configureAPIKeyUpstreams(s)
	}
	s.CredentialBroker = normalizedCredentialBroker(s.CredentialBroker)
	if s.ActiveSessions == nil {
		s.ActiveSessions = s.AccountRef.sharedActiveSessions()
	}
	if s.admission == nil {
		s.admission = s.AccountRef.sharedAdmission()
	}
	if s.Lifecycle == nil {
		s.Lifecycle = NewLifecycle()
	}
	if s.sessionLeases == nil {
		s.sessionLeases = newSessionLeaseStore()
	}
	if s.cutoverChallenges == nil {
		s.cutoverChallenges = newCutoverChallengeRegistry()
	}
	if s.CacheFlight == nil {
		s.CacheFlight = newSingleFlight()
	}
	if s.quotaResetGate == nil {
		s.quotaResetGate = &quotaResetGate{}
	}
	if s.azureCodexSessions == nil {
		path := ""
		if s.AzureCodex != nil {
			path = s.AzureCodex.PinStorePath
		}
		s.azureCodexSessions = newPersistentAzureCodexSticky(path)
	}
	if s.azureCodexRejects == nil {
		s.azureCodexRejects = newAzureCodexFieldMemory()
	}
	if s.codexEgressSessions == nil {
		path := ""
		if s.CodexEgress != nil {
			path = s.CodexEgress.PinStorePath
		}
		s.codexEgressSessions = newPersistentAzureCodexSticky(path)
	}
	if s.codexEgressTransports == nil {
		s.codexEgressTransports = codexEgressTransports(s.CodexEgress)
	}
	if s.codexRegions == nil && s.CodexEgress.configured() {
		s.codexRegions = newCodexRegionHealth(s.CodexEgress)
	}
	if s.codexEgressWebSocketDialers == nil {
		s.codexEgressWebSocketDialers = codexEgressWebSocketDialers(s.CodexEgress)
	}
	if s.codexCapacityEvents == nil {
		s.codexCapacityEvents = newCodexCapacityEventLog(s.CodexCapacityEventsPath)
	}
	if s.codexOverloadRerouteCounts == nil {
		s.codexOverloadRerouteCounts = newCodexOverloadReroutes()
	}
	if s.overloadHeld == nil {
		s.overloadHeld = newOverloadHeldGauge()
	}
	if s.recoveryCounters == nil {
		s.recoveryCounters = &recoveryCounterStore{}
	}
	if s.codexCapacityCounters == nil {
		s.codexCapacityCounters = &codexCapacityCounterStore{}
	}
	if s.claudeCosts == nil && s.AccountRef != nil {
		s.claudeCosts = s.AccountRef.claudeCostStore()
		if s.claudeCosts == nil {
			s.claudeCosts = newClaudeCostStore(filepath.Join(s.AccountRef.store.Dir, accounts.ClaudeCostStateFile))
		}
	} else if s.claudeCosts != nil && s.AccountRef != nil {
		s.AccountRef.claudeCosts.CompareAndSwap(nil, s.claudeCosts)
	}
	if s.AccountRef == nil && s.claudeHealthFallback == nil {
		// The ledger lives next to the cost state that holds the dead overlay.
		dir := ""
		if s.claudeCosts != nil && s.claudeCosts.path != "" {
			dir = filepath.Dir(s.claudeCosts.path)
		}
		s.claudeHealthFallback = newClaudeCredentialHealth(dir, s.Logger)
	}
	s.claudeHealth().setLogger(s.Logger)
	if s.AccountRef != nil && s.SchedulerRef != nil {
		hear := s.hearLogin
		s.AccountRef.loginHeard.Store(&hear)
	}
	return s
}

func normalizedCredentialBroker(value CredentialBroker) CredentialBroker {
	if client, ok := value.(*broker.Client); ok && client == nil {
		return nil
	}
	return value
}

package proxy

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/stackauth"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// MultiTenant routes requests carrying a tenant key to a per-tenant Server
// whose account store, scheduler, sticky sessions, and transcripts live under
// <state-dir>/tenants/<id>/. A key arrives either as a /t/<key>/... URL path
// prefix (agent CLIs can only override base URLs) or as an Authorization
// Bearer / x-api-key value (Claude Code sends ANTHROPIC_AUTH_TOKEN there).
// Requests without a tenant key fall through to the legacy single-tenant
// handler unchanged.
type MultiTenant struct {
	// Base is the operator's own server. A tenant's has of it what forTenant names.
	Base     Server
	Registry *tenant.Registry
	// ForgetTranscripts deletes the copies of a deleted tenant's transcripts, which lie in tenants/<id> wherever Base's own go.
	ForgetTranscripts func(ctx context.Context, folder string) error
	// Enabled is --multi-tenant: a server of tenants before it has the first.
	Enabled bool
	// StackVerifier enables normal-user tenant exchange at
	// /_subrouter/auth/stack. StackTenantKeySecret deterministically derives
	// the tenant path key after the verifier binds the request to a Stack team.
	StackVerifier interface {
		Verify(context.Context, string) (stackauth.Claims, error)
	}
	StackTeams interface {
		ListTeams(context.Context, string) ([]stackauth.Team, error)
	}
	StackProjectID         string
	StackTenantKeySecret   []byte
	StackTenantDeleteToken []byte
	// LegacyKeysUntil is how long a team's key without named rights still counts
	// (--stack-legacy-key-grace), zero for not at all.
	LegacyKeysUntil time.Time
	PublicURL       string

	mu    sync.Mutex
	sites map[string]*tenantSite

	resumeDelete sync.Once
	deletionMu   sync.Mutex
	deletions    map[string]bool // what untilDeleted is after: a tenant, or "" for the list of those that are left
}

// Handler wraps the legacy single-tenant handler with tenant routing and the
// admin tenant CRUD endpoints.
func (m *MultiTenant) Handler(fallback http.Handler) http.Handler {
	m.resumeDelete.Do(func() {
		if m.Registry == nil {
			return
		}
		goOn := func() (bool, error) {
			left, err := m.Registry.PendingDeletionIDs()
			for _, id := range left {
				m.deleteInTime(id)
			}
			return err == nil, err
		}
		if done, _ := goOn(); !done {
			m.inTime("", goOn)
		}
	})
	commands := m.commands(m.Base, fallback)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.servesTenants() {
			r = amongTenants(r)
		}
		if r.URL.Path == "/_subrouter/auth/stack/tenant" {
			m.handleStackTenantDelete(w, r)
			return
		}
		if r.URL.Path == "/_subrouter/auth/stack" {
			m.handleStackAuth(w, r)
			return
		}
		if key, rest, ok := splitTenantPath(r.URL.Path); ok {
			m.serveTenant(w, r, key, rest)
			return
		}
		// srt_ credentials belong exclusively to tenant routing. Always fail
		// closed, including after the last tenant has been deleted, so a
		// retired key can never fall through to the legacy global pool.
		if key := tenantKeyFromHeaders(r); key != "" {
			m.serveTenant(w, r, key, r.URL.Path)
			return
		}
		commands.ServeHTTP(w, r)
	})
}

// ControlHandler is Base's, for control.sock, with the commands about tenants.
func (m *MultiTenant) ControlHandler() http.Handler {
	base := m.Base
	base.control = true
	return m.commands(base, base.ControlHandler())
}

// commands serves what the administrator of the whole server asks, by the gate of base, and passes every other request on.
func (m *MultiTenant) commands(base Server, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_subrouter/tenants" || strings.HasPrefix(r.URL.Path, "/_subrouter/tenants/") {
			m.handleTenantAdmin(base, w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/_subrouter/reload-accounts" &&
			base.adminRequestRejection(r) == "" && base.mayReloadAccounts(r) {
			// Files that somebody put into a tenant's folder count without a restart too. By the gate of the
			// route itself, so that a caller whom it refuses causes no work.
			m.reloadTenantAccounts(r.Context())
		}
		next.ServeHTTP(w, r)
	})
}

// servesTenants reports a machine that other people use: it has a tenant, or a setting says that it will. A relay stands in front
// of such a one, so that a caller's place counts for nothing there (mayBeRelayed).
func (m *MultiTenant) servesTenants() bool {
	return m.Enabled || m.PublicURL != "" || m.StackVerifier != nil || m.Registry != nil && m.Registry.HasTenants()
}

func splitTenantPath(path string) (key, rest string, ok bool) {
	const prefix = "/t/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}
	remainder := path[len(prefix):]
	key = remainder
	rest = "/"
	if idx := strings.IndexByte(remainder, '/'); idx >= 0 {
		key = remainder[:idx]
		rest = remainder[idx:]
	}
	return key, rest, true
}

func tenantKeyFromHeaders(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Api-Key")); tenant.ValidKeyFormat(v) {
		return v
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if before, after, ok := strings.Cut(auth, " "); ok && strings.EqualFold(before, "Bearer") {
		if v := strings.TrimSpace(after); tenant.ValidKeyFormat(v) {
			return v
		}
	}
	return ""
}

// teamOf is where a request says whose key it came with, as a hash (newTrafficRecord).
type teamOf struct{}

// serveTenant answers whoever shows a tenant's key, and counts that among the daemon's turns, also when it refuses the key.
func (m *MultiTenant) serveTenant(w http.ResponseWriter, r *http.Request, key, path string) {
	scoped := r.Clone(context.WithValue(r.Context(), teamOf{}, tenant.HashKey(key)))
	scoped.URL = cloneURL(r.URL)
	scoped.URL.Path = path
	scoped.URL.RawPath = ""
	// From here on key alone holds it; scrub the request so no downstream path
	// (Codex forwarding keeps X-Api-Key, logging, transcripts) can see it.
	stripTenantCredentialHeaders(scoped.Header)
	m.Base.Traffic.trafficCounted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resolved, credential, ok, err := m.Registry.ResolveCredential(key)
		if err != nil {
			m.refuse(w, r, "tenant registry error", http.StatusInternalServerError)
			return
		}
		if !ok {
			m.refuse(w, r, "unknown tenant key", http.StatusUnauthorized)
			return
		}
		m.serveResolvedTenant(w, r, resolved, credential, key)
	})).ServeHTTP(w, scoped)
}

// refuse says no to a tenant. That is this build's own doing (trial.go), unless a person has changed the tenants since it began.
func (m *MultiTenant) refuse(w http.ResponseWriter, r *http.Request, why string, status int) {
	if began := m.Base.Lifecycle; began != nil && m.Registry.ChangedSince(began.startedAt) {
		progressOf(r.Context()).isLetDown()
	}
	http.Error(w, why, status)
}

func (m *MultiTenant) serveResolvedTenant(
	w http.ResponseWriter,
	r *http.Request,
	t tenant.Tenant,
	credential tenant.Key,
	key string,
) {
	useLock, err := m.Registry.AcquireUse(r.Context(), t.ID)
	if err != nil {
		m.refuse(w, r, "tenant unavailable", http.StatusServiceUnavailable)
		return
	}
	defer useLock.Close()
	fresh, freshCredential, ok, err := m.Registry.ResolveFreshCredential(key)
	if err != nil {
		m.refuse(w, r, "tenant registry error", http.StatusInternalServerError)
		return
	}
	if !ok || subtle.ConstantTimeCompare([]byte(fresh.ID), []byte(t.ID)) != 1 || m.stackKeyWithoutRights(fresh.ID, key) {
		m.refuse(w, r, "unknown tenant key", http.StatusUnauthorized)
		return
	}
	route, known := tenantRouteOf(r.URL.Path, r)
	if !known {
		http.NotFound(w, r)
		return
	}
	if freshCredential.Hash != credential.Hash || !route.opensTo(freshCredential) {
		m.refuse(w, r, "tenant key lacks required capability", http.StatusForbidden)
		return
	}
	site, err := m.siteOf(r.Context(), t)
	if err != nil {
		if m.Base.Logger != nil {
			m.Base.Logger.Error("tenant handler init failed", "tenant", t.ID, "error", err)
		}
		m.refuse(w, r, "tenant unavailable", http.StatusInternalServerError)
		return
	}
	if route.serve != nil {
		route.serve(site, w, r)
		return
	}
	site.pages[route.path].ServeHTTP(w, r)
}

// stackKeyWithoutRights is whether key is one that a team got before such a key named its rights. Those may still stand in
// tenants.json, and open nothing, or everything of the team until LegacyKeysUntil. A team that signs in again gets another.
func (m *MultiTenant) stackKeyWithoutRights(tenantID, key string) bool {
	if strings.TrimSpace(m.StackProjectID) == "" || len(m.StackTenantKeySecret) < 32 || time.Now().Before(m.LegacyKeysUntil) {
		return false
	}
	old, err := tenant.DeriveKey(m.StackTenantKeySecret, m.StackProjectID, tenantID)
	return err == nil && subtle.ConstantTimeCompare([]byte(old), []byte(key)) == 1
}

// tenantRoute is one thing that a tenant's key can ask for.
type tenantRoute struct {
	method string // "" is each
	path   string // one that ends in a slash holds what is below it
	names  string // a query parameter that has to name something
	right  tenant.Capability
	serve  func(*tenantSite, http.ResponseWriter, *http.Request) // nil is the page that every server has at path
}

// eitherRight is a page for whoever holds a key of the tenant.
const eitherRight tenant.Capability = ""

// tenantRoutes is all that a tenant's key opens besides turns, and with which right. The first row that fits decides, and what
// fits none is not there.
var tenantRoutes = []tenantRoute{
	{path: "/_subrouter/health", right: eitherRight},
	{path: "/_subrouter/whoami", right: eitherRight, serve: (*tenantSite).whoami},
	{method: http.MethodGet, path: "/_subrouter/accounts", right: eitherRight},
	{method: http.MethodPost, path: "/_subrouter/accounts", right: tenant.CapabilityManageAccounts, serve: func(t *tenantSite, w http.ResponseWriter, r *http.Request) {
		handleTenantAccountUpload(t.server, w, r)
	}},
	{method: http.MethodDelete, path: "/_subrouter/accounts/", right: tenant.CapabilityManageAccounts, serve: func(t *tenantSite, w http.ResponseWriter, r *http.Request) {
		handleTenantAccountDelete(t.server, w, r)
	}},
	{method: http.MethodPost, path: "/_subrouter/accounts/migration/stage", right: tenant.CapabilityManageAccounts, serve: tenantMigration("stage")},
	{method: http.MethodPost, path: "/_subrouter/accounts/migration/activate", right: tenant.CapabilityManageAccounts, serve: tenantMigration("activate")},
	{method: http.MethodPost, path: "/_subrouter/accounts/migration/rollback", right: tenant.CapabilityManageAccounts, serve: tenantMigration("rollback")},
	{path: "/_subrouter/account-import", right: tenant.CapabilityManageAccounts},
	{path: "/_subrouter/qwen-console", right: tenant.CapabilityManageAccounts},
	{path: "/_subrouter/reload-accounts", right: tenant.CapabilityManageAccounts},
	// To read them is part of using the pool. A POST to account-status renews the login of every account of the tenant
	// (upstream #374, PATCHES §29).
	{method: http.MethodGet, path: "/_subrouter/account-status", right: eitherRight},
	{path: "/_subrouter/account-status", right: tenant.CapabilityManageAccounts},
	{method: http.MethodGet, path: "/_subrouter/usage-status", right: eitherRight},
	{path: "/_subrouter/usage-status", right: tenant.CapabilityManageAccounts},
	// A status line may ask which account serves its own chat. The list of all chats holds email addresses.
	{method: http.MethodGet, path: "/_subrouter/sessions", names: "session_id", right: eitherRight},
	{path: "/_subrouter/sessions", right: tenant.CapabilityManageAccounts},
	{method: http.MethodPost, path: "/_subrouter/leases", right: tenant.CapabilityUse, serve: func(t *tenantSite, w http.ResponseWriter, r *http.Request) {
		t.loans.handleIssue(t.server, t.tenant, w, r)
	}},
	{method: http.MethodPost, path: "/_subrouter/leases/", right: tenant.CapabilityUse, serve: func(t *tenantSite, w http.ResponseWriter, r *http.Request) {
		t.loans.handleReport(t.server, w, r)
	}},
	// A pass for a sandbox spends what the key itself may spend.
	{path: "/internal/v1/session-leases", right: tenant.CapabilityUse},
	{path: "/internal/v1/session-leases/", right: tenant.CapabilityUse},
}

// tenantTurn is every path that is a provider's.
var tenantTurn = tenantRoute{path: "/", right: tenant.CapabilityUse}

func tenantRouteOf(path string, r *http.Request) (tenantRoute, bool) {
	for _, route := range tenantRoutes {
		if (route.method == "" || route.method == r.Method) &&
			(path == route.path || strings.HasSuffix(route.path, "/") && strings.HasPrefix(path, route.path)) &&
			(route.names == "" || strings.TrimSpace(r.URL.Query().Get(route.names)) != "") {
			return route, true
		}
	}
	return tenantTurn, !strings.HasPrefix(path, "/_subrouter/") && !strings.HasPrefix(path, "/internal/")
}

func (t tenantRoute) opensTo(key tenant.Key) bool {
	if t.right == eitherRight {
		return key.Allows(tenant.CapabilityUse) || key.Allows(tenant.CapabilityManageAccounts)
	}
	return key.Allows(t.right)
}

// stripTenantCredentialHeaders removes key-shaped tenant credentials from the
// auth headers. setAccountAuthHeaders later overwrites Authorization for
// proxied requests, but X-Api-Key passes through untouched on Codex-routed
// paths, so a tenant key parked there would leak upstream.
func stripTenantCredentialHeaders(headers http.Header) {
	if tenant.ValidKeyFormat(strings.TrimSpace(headers.Get("X-Api-Key"))) {
		headers.Del("X-Api-Key")
	}
	auth := strings.TrimSpace(headers.Get("Authorization"))
	if before, after, ok := strings.Cut(auth, " "); ok && strings.EqualFold(before, "Bearer") && tenant.ValidKeyFormat(strings.TrimSpace(after)) {
		headers.Del("Authorization")
	}
}

// tenantSite is what one tenant is served by.
type tenantSite struct {
	tenant tenant.Tenant
	server *Server
	pages  map[string]http.Handler // of server, by path
	loans  loanBook
}

func (t *tenantSite) whoami(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"tenant_id": t.tenant.ID, "name": t.tenant.Name})
}

func (m *MultiTenant) siteOf(ctx context.Context, t tenant.Tenant) (*tenantSite, error) {
	m.mu.Lock()
	site := m.sites[t.ID]
	m.mu.Unlock()
	if site != nil {
		return site, nil
	}
	server, err := m.newTenantServer(ctx, t)
	if err != nil {
		return nil, err
	}
	*server = server.normalized()
	site = &tenantSite{tenant: t, server: server, pages: map[string]http.Handler{}}
	for _, route := range server.routeTable() {
		site.pages[route.pattern] = route.handler
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing := m.sites[t.ID]; existing != nil {
		return existing, nil
	}
	if m.sites == nil {
		m.sites = map[string]*tenantSite{}
	}
	m.sites[t.ID] = site
	return site, nil
}

// forTenant is a server with what a tenant may have of this one, kept in dir. That is the ways to the providers, the limits of the
// process, and the operator's own view of it. What the operator pays for, signs in with, names or keeps is not among it, and
// what this daemon learns to do next a tenant gets only once it is written here.
func (s Server) forTenant(dir string) Server {
	t := Server{
		Upstream: s.Upstream, CodexUpstream: s.CodexUpstream, APIUpstream: s.APIUpstream, ClaudeUpstream: s.ClaudeUpstream,
		ProviderUpstreams: s.ProviderUpstreams,
		Transport:         s.Transport, ForwardSessionHeaders: s.ForwardSessionHeaders, CodexOverloadFailover: s.CodexOverloadFailover,

		MaxBodyBytes: s.MaxBodyBytes, bodies: s.bodies, UsageScoreTTL: s.UsageScoreTTL, ClientRetryAfterMax: s.ClientRetryAfterMax,
		RequireSessionLease: s.RequireSessionLease, Lifecycle: s.Lifecycle, MachinePolicy: s.MachinePolicy.forTenant(dir),

		Logger: s.Logger, StreamDrops: s.StreamDrops, Traffic: s.Traffic, ErrorEvents: s.ErrorEvents,

		ScoreAccounts: s.ScoreAccounts, startBackgroundScoreRefresh: s.startBackgroundScoreRefresh, RefreshAccountFn: s.RefreshAccountFn,

		AutoResetStateDir: dir,
		// The key in the path was the proof.
		tenantAccountImportAuthorized: true, tenantControlAuthorized: true,
	}
	if s.CodexEgress != nil {
		egress := *s.CodexEgress
		egress.PinStorePath = filepath.Join(dir, "codex-egress-pins.json")
		t.CodexEgress = &egress
	}
	return t
}

// newTenantServer opens a tenant's own folder and puts a server over it, so that accounts, chats, usage and transcripts are the
// tenant's without a tenant's name in the rest of the proxy.
func (m *MultiTenant) newTenantServer(ctx context.Context, t tenant.Tenant) (*Server, error) {
	dir := m.Registry.Dir(t.ID)
	if err := os.MkdirAll(filepath.Join(dir, "codex", "accounts"), 0o700); err != nil {
		return nil, err
	}
	// Tenant handlers are serving paths, not interactive account managers. A
	// token refresh may update the tenant's stored credential, but it must not
	// replace the daemon user's ~/.codex/auth.json even when the emails match.
	codexStore := accounts.CodexStore{
		Dir:                   filepath.Join(dir, "codex", "accounts"),
		DisableActiveAuthSync: true,
		RequireIsolatedOAuth:  true,
	}
	claudeStore := agentclaude.Store{Dir: filepath.Join(dir, "codex")}
	sessions, err := session.NewStore(filepath.Join(dir, "sessions.json"))
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: m.Base.Transport}
	kimiDir := filepath.Join(dir, "kimi")
	kimiStore := agentkimi.Store{
		// Tenant pools contain only explicitly imported managed profiles. Point
		// the singleton CLI slot at an unused tenant-local path so it can never
		// inherit the host user's global Kimi login.
		Path:       filepath.Join(kimiDir, "cli-disabled.json"),
		ManagedDir: kimiDir,
	}
	ref, err := OpenAccountRefWithSources(ctx, codexStore, claudeStore, client, []OAuthAccountSource{kimiStore})
	if err != nil {
		return nil, err
	}
	ref.holdTeam = func() func() {
		use, err := m.Registry.AcquireUse(context.Background(), t.ID)
		if err != nil {
			return func() {}
		}
		return func() { _ = use.Close() }
	}
	initial, accountGeneration := ref.Snapshot()

	server := m.Base.forTenant(dir)
	server.AccountRef = ref
	server.Sessions = sessions
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(tenantFallbackScores(initial)))
	server.SchedulerRef.AdvanceAccountGenerationWithAccounts(accountGeneration, SchedulerAccounts(initial))
	server.ActiveSessions = NewActiveSessions()
	server.Transcripts = m.Base.Transcripts.Below(transcriptsOf(t.ID))
	if m.Base.Front != nil { // it does the waiting. This one knows no other box, and its places are this tenant's
		server.Front = server.NewFront(context.Background())
		server.Front.Wait, server.Front.Room.Turns = m.Base.Front.Wait, m.Base.Front.Room.Turns
	}
	return &server, nil
}

func transcriptsOf(tenantID string) string { return "tenants/" + tenantID }

func tenantFallbackScores(available []accounts.Account) []selectacct.Score {
	available = SchedulerAccounts(available)
	scores := make([]selectacct.Score, 0, len(available))
	for _, account := range available {
		headroom := 1.0
		if account.AuthMode == accounts.AuthModeAPIKey {
			headroom = 0.01
		}
		scores = append(scores, selectacct.Score{AccountID: account.ID, Provider: account.Provider, Headroom: headroom, ShortHeadroom: headroom})
	}
	return scores
}

// stackRequest is what the service of a Stack project asks about a team.
type stackRequest struct {
	TeamID       string   `json:"teamId"`
	TeamName     string   `json:"teamName"`
	Capabilities []string `json:"capabilities"`
	projectID    string
}

// stackTeam reads a request about a team: from the service that holds the control token, for a person who is in that team. It
// answers any other itself.
func (m *MultiTenant) stackTeam(w http.ResponseWriter, r *http.Request, controlHeader string) (input stackRequest, ok bool) {
	if m.StackVerifier == nil || len(m.StackTenantKeySecret) < 32 || len(m.StackTenantDeleteToken) < 32 {
		http.NotFound(w, r)
		return input, false
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(r.Header.Get(controlHeader))), m.StackTenantDeleteToken) != 1 {
		http.Error(w, "trusted service credential required", http.StatusUnauthorized)
		return input, false
	}
	token := bearerToken(r.Header.Get("Authorization"))
	if token == "" {
		http.Error(w, "Stack access token required", http.StatusUnauthorized)
		return input, false
	}
	claims, err := m.StackVerifier.Verify(r.Context(), token)
	if err != nil {
		if m.Base.Logger != nil {
			m.Base.Logger.Warn("a Stack access token was refused", "path", r.URL.Path, "error", err)
		}
		http.Error(w, "invalid Stack access token", http.StatusUnauthorized)
		return input, false
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, tenantAdminMaxBodyBytes)).Decode(&input); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return input, false
	}
	input.projectID = claims.ProjectID
	input.TeamID = cmp.Or(strings.TrimSpace(input.TeamID), claims.SelectedTeamID)
	input.TeamName = strings.TrimSpace(input.TeamName)
	if !tenant.ValidExternalID(input.TeamID) {
		http.Error(w, "team ID is invalid", http.StatusBadRequest)
		return input, false
	}
	if input.TeamID == claims.SelectedTeamID || input.TeamID == claims.Subject {
		return input, true
	}
	if m.StackTeams == nil {
		http.Error(w, "Stack team membership cannot be verified", http.StatusServiceUnavailable)
		return input, false
	}
	teams, err := m.StackTeams.ListTeams(r.Context(), token)
	if err != nil {
		if m.Base.Logger != nil {
			m.Base.Logger.Warn("the teams of a person could not be read at Stack", "path", r.URL.Path, "error", err)
		}
		http.Error(w, "Stack team membership unavailable", http.StatusServiceUnavailable)
		return input, false
	}
	at := slices.IndexFunc(teams, func(team stackauth.Team) bool { return team.ID == input.TeamID })
	if at < 0 {
		http.Error(w, "Stack access token does not belong to that team", http.StatusForbidden)
		return input, false
	}
	input.TeamName = cmp.Or(input.TeamName, strings.TrimSpace(teams[at].DisplayName))
	return input, true
}

func (m *MultiTenant) handleStackAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	input, ok := m.stackTeam(w, r, "X-Subrouter-Stack-Control-Token")
	if !ok {
		return
	}
	name := cmp.Or(input.TeamName, input.TeamID)
	if !validStackTeamName(name) {
		http.Error(w, "team name is invalid", http.StatusBadRequest)
		return
	}
	capabilities, err := stackTenantCapabilities(input.Capabilities)
	if err != nil {
		http.Error(w, "tenant capabilities are invalid", http.StatusBadRequest)
		return
	}
	base := strings.TrimRight(strings.TrimSpace(m.PublicURL), "/")
	if base == "" {
		http.Error(w, "hosted proxy URL is not configured", http.StatusInternalServerError)
		return
	}
	key, err := tenant.DeriveKey(m.StackTenantKeySecret, stackTenantKeyNamespace(input.projectID, capabilities), input.TeamID)
	if err != nil {
		http.Error(w, "tenant key unavailable", http.StatusInternalServerError)
		return
	}
	created, err := m.Registry.EnsureExternal(input.TeamID, name, key, capabilities)
	if errors.Is(err, tenant.ErrTenantRetired) {
		http.Error(w, "tenant is retired", http.StatusGone)
		return
	}
	if err != nil {
		http.Error(w, "tenant unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{
		"tenantId": created.ID, "tenantName": created.Name,
		"tenantKey": key, "proxyUrl": base + "/t/" + key,
		"capabilities": capabilities,
	})
}

func stackTenantCapabilities(raw []string) ([]tenant.Capability, error) {
	// The first trusted cmux.com exchange broker predates capability-scoped
	// tenant keys. Preserve that authenticated service boundary during the
	// rollout; untrusted direct callers are rejected before this fallback.
	if len(raw) == 0 {
		return []tenant.Capability{
			tenant.CapabilityManageAccounts,
			tenant.CapabilityUse,
		}, nil
	}
	seen := map[tenant.Capability]bool{}
	capabilities := make([]tenant.Capability, 0, len(raw))
	for _, value := range raw {
		capability := tenant.Capability(strings.TrimSpace(value))
		if capability != tenant.CapabilityUse &&
			capability != tenant.CapabilityManageAccounts {
			return nil, errors.New("unknown capability")
		}
		if !seen[capability] {
			seen[capability] = true
			capabilities = append(capabilities, capability)
		}
	}
	if len(capabilities) == 0 {
		return nil, errors.New("capabilities are required")
	}
	slices.Sort(capabilities)
	return capabilities, nil
}

func stackTenantKeyNamespace(
	projectID string,
	capabilities []tenant.Capability,
) string {
	values := make([]string, len(capabilities))
	for i, capability := range capabilities {
		values[i] = string(capability)
	}
	return strings.TrimSpace(projectID) + "\x00scoped-v1:" + strings.Join(values, ",")
}

func (m *MultiTenant) handleStackTenantDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	input, ok := m.stackTeam(w, r, "X-Subrouter-Tenant-Delete-Token")
	if !ok {
		return
	}
	existed, gone, err := m.deleteTenant(input.TeamID)
	if !gone {
		m.deleteInTime(input.TeamID)
	}
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case err != nil && !errors.Is(err, errCopiesLeft):
		http.Error(w, "tenant deletion failed", http.StatusInternalServerError)
	case !gone:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, map[string]any{"ok": false, "deletionPending": true})
	default:
		writeJSON(w, map[string]any{"ok": true, "deleted": existed})
	}
}

// errCopiesLeft is a deletion that has only the clouds left to do.
var errCopiesLeft = errors.New("only the copies of its transcripts are left, for a cloud that does not answer or a credential that may not list and delete there")

// deleteTenant takes a tenant's keys at once, and deletes what it had unless a turn of it still runs: the logins first, and last
// what lies in a cloud, which may take long or say no. What holds up one tenant holds up no other.
func (m *MultiTenant) deleteTenant(id string) (existed, gone bool, err error) {
	existed, err = m.Registry.RetireExternal(id)
	if err != nil {
		return existed, false, err
	}
	use, free, err := m.Registry.TryAcquireExclusiveUse(id)
	if err != nil || !free {
		return existed, false, err
	}
	defer use.Close()
	m.mu.Lock()
	site := m.sites[id]
	delete(m.sites, id)
	m.mu.Unlock()
	if site != nil {
		_ = site.server.close() // or what it still holds lands after the folder is gone
	}
	if err := os.RemoveAll(m.Registry.Dir(id)); err != nil {
		return existed, false, err
	}
	if m.Base.Transcripts.Enabled() {
		if dir := m.Base.Transcripts.Dir(); dir != "" {
			if err := os.RemoveAll(filepath.Join(dir, transcriptsOf(id))); err != nil {
				return existed, false, err
			}
		}
		if m.ForgetTranscripts != nil {
			if err := m.ForgetTranscripts(context.Background(), transcriptsOf(id)); err != nil {
				return existed, false, fmt.Errorf("%w: %w", errCopiesLeft, err)
			}
		}
	}
	had, err := m.Registry.DeleteRetired(id)
	return existed || had, err == nil, err
}

// deleteInTime sees to it that a tenant goes.
func (m *MultiTenant) deleteInTime(id string) {
	m.inTime(id, func() (bool, error) {
		_, gone, err := m.deleteTenant(id)
		return gone, err
	}, "tenant", id)
}

// inTime runs untilDeleted beside the caller, once at a time for each of what it is after.
func (m *MultiTenant) inTime(what string, try func() (done bool, err error), about ...any) {
	m.deletionMu.Lock()
	defer m.deletionMu.Unlock()
	if m.deletions[what] {
		return
	}
	if m.deletions == nil {
		m.deletions = map[string]bool{}
	}
	m.deletions[what] = true
	go func() {
		m.untilDeleted(try, about...)
		m.deletionMu.Lock()
		defer m.deletionMu.Unlock()
		delete(m.deletions, what)
	}()
}

// untilDeleted tries again until try is done or this worker leaves: within seconds while there is only something to wait for, and
// ever more seldom while it fails.
func (m *MultiTenant) untilDeleted(try func() (done bool, err error), about ...any) {
	wait := 100 * time.Millisecond
	for {
		done, err := try()
		if done || m.Base.Lifecycle != nil && m.Base.Lifecycle.Draining() {
			return
		}
		longest := 5 * time.Second
		if err != nil {
			longest = 5 * time.Minute
			if m.Base.Logger != nil {
				m.Base.Logger.Error("a tenant is not deleted yet", append(about, "error", err)...)
			}
		}
		time.Sleep(wait)
		wait = min(2*wait, longest)
	}
}

// Close writes down what the tenants that have asked for something still hold.
// Shutdown calls it after the HTTP server has drained.
func (m *MultiTenant) Close() error {
	var errs []error
	for _, site := range m.opened() {
		errs = append(errs, site.server.close())
	}
	return errors.Join(errs...)
}

func (s Server) close() error {
	return errors.Join(s.Sessions.SaveAtOnce(), s.Transcripts.Close())
}

// opened are the tenants that have asked for something since the start.
func (m *MultiTenant) opened() []*tenantSite {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Values(m.sites))
}

func validStackTeamName(name string) bool {
	return len(name) <= 320 && !containsTerminalControl(name)
}

type tenantAccountUpload struct {
	Provider              string                              `json:"provider"`
	AccountID             string                              `json:"accountId,omitempty"`
	Label                 string                              `json:"label"`
	APIKey                string                              `json:"apiKey"`
	TargetAccountID       string                              `json:"targetAccountID,omitempty"`
	OAuthCredentialOrigin accounts.CodexOAuthCredentialOrigin `json:"oauthCredentialOrigin,omitempty"`
	Tokens                *struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		IDToken      string `json:"idToken"`
		AccountID    string `json:"accountID"`
	} `json:"tokens"`
	ClaudeAIOAuth *agentclaude.CredentialInfo `json:"claudeAiOauth"`
}

// readsUpload reads the one JSON object of a request, and answers one that is something else.
func (s *Server) readsUpload(w http.ResponseWriter, r *http.Request, input any) bool {
	limit := s.MaxBodyBytes
	if limit <= 0 {
		limit = 1 << 20
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, limit))
	decoder.DisallowUnknownFields()
	if decoder.Decode(input) != nil || !errors.Is(decoder.Decode(&struct{}{}), io.EOF) {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return false
	}
	return true
}

// tenantMigration moves up to 16 API keys into a tenant's pool together: "stage" stores them where nobody uses them, "activate" has
// all of them count at once, and "rollback" takes them out again. A second service is the only caller that upstream has for it. A login
// comes by /_subrouter/accounts alone, since only one place may renew it.
func tenantMigration(step string) func(*tenantSite, http.ResponseWriter, *http.Request) {
	return func(t *tenantSite, w http.ResponseWriter, r *http.Request) {
		server := t.server
		if server.AccountRef == nil {
			http.Error(w, "tenant account store unavailable", http.StatusServiceUnavailable)
			return
		}
		var input struct {
			MigrationID string                `json:"migrationId"`
			Accounts    []tenantAccountUpload `json:"accounts"`
			AccountIDs  []string              `json:"accountIds"`
		}
		if !server.readsUpload(w, r, &input) {
			return
		}
		batch, store := strings.TrimSpace(input.MigrationID), server.AccountRef.store
		var records []accounts.StoredCodexAccount
		answer := map[string]any{"ok": true}
		run := func() error { return store.RollbackBatch(batch) }
		switch step {
		case "stage":
			var ids []string
			for _, upload := range input.Accounts {
				record, err := keyToMigrate(upload)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				records, ids = append(records, record), append(ids, record.Email)
			}
			if len(records) == 0 || len(records) > 16 {
				http.Error(w, "migration account count is invalid", http.StatusBadRequest)
				return
			}
			run, answer["accountIds"] = func() error { return store.StageBatch(batch, records) }, ids
		case "activate":
			run, answer["activated"] = func() error { return store.ActivateBatch(batch, input.AccountIDs) }, input.AccountIDs
		default:
			answer["rolledBack"] = true
		}
		_, err := server.installAccountMutation(r.Context(), func() (string, func() error, error) {
			if _, count, err := server.accountImportInventory(r.Context()); step == "activate" && (err != nil || count+len(input.AccountIDs) > maxAccountImportAccounts) {
				return "", nil, cmp.Or[error](err, &accountImportCapacityError{})
			}
			return batch, run, nil
		})
		if err != nil {
			if server.Logger != nil {
				server.Logger.Warn("a migration of accounts failed", "tenant", t.tenant.ID, "step", step, "error", err)
			}
			status := http.StatusConflict
			if step == "rollback" {
				status = http.StatusInternalServerError
			}
			http.Error(w, step+" migration accounts", status)
			return
		}
		writeJSON(w, answer)
	}
}

func keyToMigrate(input tenantAccountUpload) (record accounts.StoredCodexAccount, err error) {
	record = accounts.StoredCodexAccount{Email: strings.TrimSpace(input.AccountID), Label: strings.TrimSpace(input.Label), Provider: accounts.ProviderCodex,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: strings.TrimSpace(input.APIKey)}}
	switch provider := strings.ToLower(strings.TrimSpace(input.Provider)); {
	case !validTenantAccountText(record.Label):
		return record, errors.New("account label is invalid")
	case !validTenantAccountText(record.Email):
		return record, errors.New("account id is invalid")
	case provider == "codex":
		return record, errors.New("Codex OAuth migration requires individual server-attested account upload")
	case provider != "openai-apikey" && provider != "anthropic-apikey":
		return record, errors.New("unsupported migration provider")
	case record.Auth.OpenAIAPIKey == "":
		return record, errors.New("API key is required")
	case provider == "anthropic-apikey":
		record.Provider = accounts.ProviderClaude
	}
	return record, nil
}

func handleTenantAccountUpload(server *Server, w http.ResponseWriter, r *http.Request) {
	if server.AccountRef == nil {
		http.Error(w, "tenant account store unavailable", http.StatusServiceUnavailable)
		return
	}
	var input tenantAccountUpload
	if !server.readsUpload(w, r, &input) {
		return
	}
	input.Provider = strings.ToLower(strings.TrimSpace(input.Provider))
	input.AccountID = strings.TrimSpace(input.AccountID)
	input.Label = strings.TrimSpace(input.Label)
	input.TargetAccountID = strings.TrimSpace(input.TargetAccountID)
	if !validTenantAccountText(input.Label) {
		http.Error(w, "account label is invalid", http.StatusBadRequest)
		return
	}
	if input.AccountID != "" &&
		!validTenantAccountText(input.AccountID) {
		http.Error(w, "account id is invalid", http.StatusBadRequest)
		return
	}
	var id string
	var kind string
	var prepare func() (string, func() error, error)
	validateRepairTarget := func(candidate string) bool {
		return input.TargetAccountID == "" || subtle.ConstantTimeCompare(
			[]byte(input.TargetAccountID), []byte(candidate),
		) == 1
	}
	switch input.Provider {
	case "codex":
		if input.Tokens == nil || input.Tokens.AccessToken == "" || input.Tokens.RefreshToken == "" || input.Tokens.IDToken == "" {
			http.Error(w, "complete Codex OAuth tokens are required", http.StatusBadRequest)
			return
		}
		id, kind = input.AccountID, "codex"
		if id == "" {
			id = input.Label
		}
		if !validateRepairTarget(id) {
			http.Error(w, "repair target does not match uploaded account", http.StatusConflict)
			return
		}
		account := accounts.StoredCodexAccount{
			Email: id, Label: input.Label, Provider: accounts.ProviderCodex,
			Auth: accounts.CodexAuthFile{
				AuthMode: "chatgpt",
				Tokens: &accounts.CodexTokens{
					AccessToken: input.Tokens.AccessToken, RefreshToken: input.Tokens.RefreshToken,
					IDToken: input.Tokens.IDToken, AccountID: input.Tokens.AccountID,
				},
			},
		}
		prepare = func() (string, func() error, error) {
			submittedIdentity, err := accounts.ExtractEmailFromJWT(account.Auth.Tokens.IDToken)
			if err != nil || strings.TrimSpace(submittedIdentity) == "" {
				return "", nil, tenantUploadError(http.StatusBadRequest, "Codex OAuth credential identity is invalid")
			}
			_, identityErr := accounts.CodexOAuthIdentifier(account.Auth)
			if identityErr != nil {
				return "", nil, tenantUploadError(http.StatusBadRequest, "Codex OAuth credential identity is invalid")
			}
			if input.TargetAccountID == "" &&
				(input.AccountID == "" || accounts.CodexIdentifierMatchesAuth(input.AccountID, account.Auth)) {
				resolved, exists, resolveErr := server.AccountRef.store.ResolveCodexOAuthAccount(account.Auth)
				if resolveErr != nil {
					return "", nil, resolveErr
				}
				if exists {
					return "", nil, tenantUploadError(http.StatusConflict, "Codex account already exists; use repair")
				}
				account.Email = resolved.Email
			}
			find := server.AccountRef.store.FindStoredKey
			if input.TargetAccountID != "" {
				find = server.AccountRef.store.FindStoredByName
			}
			existing, found, err := find(account.Email)
			if err != nil {
				return "", nil, err
			}
			if input.TargetAccountID != "" {
				if !found || existing.Auth.Tokens == nil {
					return "", nil, tenantUploadError(http.StatusConflict, "Codex repair target is unavailable")
				}
				account.Email = existing.Email
				if !accounts.CanReplaceCodexOAuthIdentity(existing.Auth, account.Auth) {
					return "", nil, tenantUploadError(http.StatusConflict, "Codex repair workspace does not match existing account")
				}

			} else if found {
				return "", nil, tenantUploadError(http.StatusConflict, "Codex account already exists; use repair")
			}
			canonicalID, err := server.ensureAccountImportCapacity(r.Context(), account.Email, false)
			if err != nil {
				return "", nil, err
			}
			account.Email = canonicalID
			return canonicalID, func() error {
				err := attestAndSaveTenantCodexOAuth(
					r.Context(), server.AccountRef.client, server.AccountRef.store, account,
					func(attested *accounts.StoredCodexAccount) error {
						if attested.Auth.Tokens == nil {
							return tenantUploadError(http.StatusBadRequest, "Codex OAuth credential identity is invalid")
						}
						if !accounts.SameCodexOAuthIdentity(account.Auth, attested.Auth) {
							return tenantUploadError(http.StatusConflict, "Codex workspace changed during transfer")
						}
						refreshedIdentity, identityErr := accounts.ExtractEmailFromJWT(attested.Auth.Tokens.IDToken)
						if identityErr != nil || strings.TrimSpace(refreshedIdentity) == "" {
							return tenantUploadError(http.StatusBadRequest, "Codex OAuth credential identity is invalid")
						}
						attested.Email = canonicalID
						return nil
					},
				)
				if err != nil {
					var uploadErr *tenantAccountUploadError
					if errors.As(err, &uploadErr) {
						return err
					}
					var validationErr *accountImportValidationError
					if errors.As(err, &validationErr) {
						return tenantUploadError(http.StatusBadRequest, "Codex OAuth credential transfer failed")
					}
					return err
				}
				return nil
			}, nil
		}
	case "openai-apikey", "anthropic-apikey":
		if strings.TrimSpace(input.APIKey) == "" {
			http.Error(w, "API key is required", http.StatusBadRequest)
			return
		}
		provider := accounts.ProviderCodex
		if input.Provider == "anthropic-apikey" {
			provider = accounts.ProviderClaude
		}
		id, kind = input.AccountID, input.Provider
		if id == "" {
			id = "apikey:" + input.Provider + ":" + input.Label
		}
		if !validateRepairTarget(id) {
			http.Error(w, "repair target does not match uploaded account", http.StatusConflict)
			return
		}
		account := accounts.StoredCodexAccount{
			Email: id, Label: input.Label, Provider: provider,
			Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: strings.TrimSpace(input.APIKey)},
		}
		prepare = func() (string, func() error, error) {
			canonicalID, err := server.ensureAccountImportCapacity(r.Context(), account.Email, false)
			if err != nil {
				return "", nil, err
			}
			account.Email = canonicalID
			return canonicalID, func() error { return server.AccountRef.store.SaveStored(account) }, nil
		}
	case "claude":
		if input.ClaudeAIOAuth == nil || input.ClaudeAIOAuth.Validate() != nil {
			http.Error(w, "complete Claude OAuth tokens (or a long-lived setup token with an expiry) are required", http.StatusBadRequest)
			return
		}
		id, kind = input.Label, "claude"
		if !validateRepairTarget(id) {
			http.Error(w, "repair target does not match uploaded account", http.StatusConflict)
			return
		}
		prepare = func() (string, func() error, error) {
			canonicalID, err := server.ensureAccountImportCapacity(r.Context(), id, true)
			if err != nil {
				return "", nil, err
			}
			return canonicalID, func() error {
				_, err := server.AccountRef.claudeStore.UpsertCredentialProfile(canonicalID, *input.ClaudeAIOAuth)
				return err
			}, nil
		}
	default:
		http.Error(w, "unsupported provider", http.StatusBadRequest)
		return
	}
	installedID, err := server.installAccountMutation(r.Context(), prepare)
	if err != nil {
		var uploadErr *tenantAccountUploadError
		if errors.As(err, &uploadErr) {
			http.Error(w, uploadErr.message, uploadErr.status)
			return
		}
		var capacityErr *accountImportCapacityError
		if errors.As(err, &capacityErr) {
			http.Error(w, capacityErr.Error(), http.StatusInsufficientStorage)
			return
		}
		var inventoryErr *accountImportInventoryUnavailableError
		if errors.As(err, &inventoryErr) {
			if server.Logger != nil {
				server.Logger.Error("tenant account inventory unavailable", "source", inventoryErr.source, "error", inventoryErr.err)
			}
			http.Error(w, inventoryErr.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "save account", http.StatusInternalServerError)
		return
	}
	id = installedID
	writeJSON(w, map[string]any{"account": map[string]any{
		"id": id, "kind": kind, "label": input.Label,
	}})
}

type tenantAccountUploadError struct {
	status  int
	message string
}

func (e *tenantAccountUploadError) Error() string { return e.message }

func tenantUploadError(status int, message string) error {
	return &tenantAccountUploadError{status: status, message: message}
}

func validTenantAccountText(value string) bool {
	return value != "" && len(value) <= 320 && !containsTerminalControl(value)
}

func handleTenantAccountDelete(server *Server, w http.ResponseWriter, r *http.Request) {
	if server.AccountRef == nil {
		http.Error(w, "tenant account store unavailable", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/_subrouter/accounts/"))
	if id == "" {
		http.NotFound(w, r)
		return
	}
	removed, err := server.AccountRef.removeAccount(r.Context(), id, "")
	switch {
	case errors.Is(err, accounts.ErrAmbiguousStoredName):
		http.Error(w, "more than one account has that name; name one by its id", http.StatusConflict)
		return
	case err != nil:
		http.Error(w, "remove account", http.StatusInternalServerError)
		return
	case len(removed.from) == 0:
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}
	if _, _, err := server.reloadAccounts(r.Context()); err != nil {
		http.Error(w, "account removed but reload failed", http.StatusInternalServerError)
		return
	}
	server.AccountRef.InvalidateUsageStatusCache()
	writeJSON(w, map[string]bool{"ok": true})
}

func (m *MultiTenant) reloadTenantAccounts(ctx context.Context) {
	for _, site := range m.opened() {
		if err := m.reloadTenant(ctx, site); err != nil && m.Base.Logger != nil {
			m.Base.Logger.Warn("tenant account reload failed", "error", err)
		}
	}
}

// reloadTenant holds the tenant as a request of its own does. One that is being deleted, or was while others were reloaded, is let go.
func (m *MultiTenant) reloadTenant(ctx context.Context, site *tenantSite) error {
	goes := func() bool {
		all, err := m.Registry.List()
		return err == nil && !slices.ContainsFunc(all, func(t tenant.Tenant) bool { return t.ID == site.tenant.ID && !t.Retired })
	}
	if goes() {
		return nil
	}
	use, err := m.Registry.AcquireUse(ctx, site.tenant.ID)
	if err != nil {
		return err
	}
	defer use.Close()
	if goes() {
		return nil
	}
	if _, _, err := site.server.reloadAccounts(ctx); err != nil {
		return err
	}
	site.server.AccountRef.InvalidateUsageStatusCache()
	return nil
}

type tenantKeyView struct {
	Prefix    string    `json:"prefix"`
	CreatedAt time.Time `json:"createdAt"`
}

type tenantView struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	CreatedAt time.Time       `json:"createdAt"`
	Keys      []tenantKeyView `json:"keys"`
}

func viewOf(t tenant.Tenant) tenantView {
	keys := make([]tenantKeyView, 0, len(t.Keys))
	for _, key := range t.Keys {
		keys = append(keys, tenantKeyView{Prefix: key.Prefix, CreatedAt: key.CreatedAt})
	}
	return tenantView{ID: t.ID, Name: t.Name, CreatedAt: t.CreatedAt, Keys: keys}
}

// handleTenantAdmin serves the global-admin tenant CRUD:
//
//	GET    /_subrouter/tenants                     list tenants (key prefixes only)
//	POST   /_subrouter/tenants        {"name":..}  create tenant, returns key once
//	POST   /_subrouter/tenants/<id>/keys           mint an extra key, returns it once
//	DELETE /_subrouter/tenants/<id>/keys/<prefix>  revoke keys matching prefix
func (m *MultiTenant) handleTenantAdmin(base Server, w http.ResponseWriter, r *http.Request) {
	if !base.authorizeAdmin(r) {
		http.Error(w, "admin token required", http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/_subrouter/tenants")
	rest = strings.Trim(rest, "/")
	switch {
	case rest == "":
		switch r.Method {
		case http.MethodGet:
			tenants, err := m.Registry.List()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			views := make([]tenantView, 0, len(tenants))
			for _, t := range tenants {
				views = append(views, viewOf(t))
			}
			writeJSON(w, views)
		case http.MethodPost:
			var payload struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, tenantAdminMaxBodyBytes)).Decode(&payload); err != nil {
				http.Error(w, "invalid JSON body", http.StatusBadRequest)
				return
			}
			created, key, err := m.Registry.Create(payload.Name)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, map[string]any{"tenant": viewOf(created), "key": key})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	default:
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 && parts[1] == "keys" {
			tenantID := parts[0]
			switch {
			case len(parts) == 2 && r.Method == http.MethodPost:
				updated, key, err := m.Registry.CreateKey(tenantID)
				if err != nil {
					http.Error(w, err.Error(), http.StatusNotFound)
					return
				}
				writeJSON(w, map[string]any{"tenant": viewOf(updated), "key": key})
				return
			case len(parts) == 3 && r.Method == http.MethodDelete:
				revoked, err := m.Registry.RevokeKey(tenantID, parts[2])
				if err != nil {
					http.Error(w, err.Error(), http.StatusNotFound)
					return
				}
				writeJSON(w, map[string]any{"ok": true, "revoked": revoked})
				return
			}
		}
		http.NotFound(w, r)
	}
}

const tenantAdminMaxBodyBytes = 1 << 16

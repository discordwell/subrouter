package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/relay"
)

// Account import states reported by /_subrouter/health.
const (
	StoreHandshakePath    = "/_subrouter/store-handshake"
	AccountImportEnabled  = "enabled"
	AccountImportDisabled = "disabled"

	// ShadowHealthChallengeHeader is an opt-in challenge used by the disposable
	// shadow rehearsal helper to prove that it reached the candidate it started.
	// Ordinary health clients do not send it and see no shadow-only fields.
	ShadowHealthChallengeHeader = "X-Subrouter-Shadow-Challenge"
	ShadowHealthProofField      = "shadow_candidate_proof"
	shadowHealthDomain          = "subrouter-shadow-health-v1\x00"
)

type localDataConnectionContextKey struct{}

type localDataConnectionState struct {
	authorized atomic.Bool
}

// LocalDataConnContext gives one HTTP connection a mutable authorization
// state. A successful store handshake marks only that connection; no bearer
// credential is copied into the launching CLI process.
func LocalDataConnContext(ctx context.Context, _ net.Conn) context.Context {
	return context.WithValue(ctx, localDataConnectionContextKey{}, &localDataConnectionState{})
}

func authorizeLocalDataConnection(request *http.Request) {
	if state, ok := request.Context().Value(localDataConnectionContextKey{}).(*localDataConnectionState); ok && state != nil {
		state.authorized.Store(true)
	}
}

func localDataConnectionAuthorized(request *http.Request) bool {
	state, ok := request.Context().Value(localDataConnectionContextKey{}).(*localDataConnectionState)
	return ok && state != nil && state.authorized.Load()
}

// withoutLocalDataConnection strips the store-handshake connection grant from
// every request it serves.
//
// A successful store handshake marks one HTTP CONNECTION as admin
// (authorizeLocalDataConnection), and authorizeAdmin / requireAccountImportAuth
// honour that mark. The grant is a same-machine proof for the private
// listener. Whether it can exist on a public connection depends on which
// ConnContext the listener's http.Server installs, which is decided in another
// package; masking it here makes "never on the public listener" a property of
// the handler instead of a convention of its caller.
func withoutLocalDataConnection(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), localDataConnectionContextKey{}, (*localDataConnectionState)(nil))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// handleHealth is upstream's health body, served on both listeners (owner
// decision 6). The local CLI reads account_import from it. On the public
// listener it runs against the configured server, not the stripped copy (see
// serverRoute.describesDaemon).
func (s Server) handleHealth(w http.ResponseWriter, request *http.Request) {
	payload := map[string]any{
		"ok":             true,
		"account_import": s.AccountImportState(),
		"auth":           s.AuthMode(),
		"version":        buildversion.Version(),
		"build":          buildversion.Get(),
		// The status line reads this for when a session goes unlinked.
		"warm_idle_seconds": int(warmSessionIdleTTL.Seconds()),
	}
	// Compatibility for v1 bindings and direct local daemons. v2 clients use
	// the mutually authenticated private-socket handshake and never accept this
	// legacy proof as a private-channel response.
	if s.LegacyStoreAttestation && s.AccountRef != nil {
		if challenge := request.Header.Get(accounts.StoreAuthorityChallengeHeader); challenge != "" {
			if proof, err := accounts.StoreAuthorityProof(s.AccountRef.store.Dir, challenge); err == nil {
				if authorityID, idErr := accounts.StoreAuthorityID(s.AccountRef.store.Dir); idErr == nil {
					payload["account_store_id"] = authorityID
					payload["account_store_proof"] = proof
				}
			}
		}
	}
	if proof, ok := s.shadowHealthProof(request.Header.Get(ShadowHealthChallengeHeader)); ok {
		payload[ShadowHealthProofField] = proof
	}
	payload["codex_provider_selection"] = true
	// Automatic resets (PATCHES §93.3, §94.3): the mode, the owner's condition
	// and whether §94.2's rule decides.
	payload["auto_reset"] = autoResetHealth()
	if s.ClaudeSocketStatus != nil {
		payload["claude_socket"] = s.ClaudeSocketStatus()
	}
	if s.Settings != nil {
		if word := s.Settings().word(); word != "" {
			payload["settings"] = word
		}
	}
	payload["request_bodies"] = s.bodyBudget().status()
	if s.ClaudeSocketGuard != nil && !s.publicSurface {
		// The adoption canary: non-zero means a socket session holds a stored
		// claude.ai login, not the placeholder (claude_socket_guard.go).
		payload["claude_socket_guard"] = s.ClaudeSocketGuard.Status()
	}
	if s.controlPlaneIdentityConfigured() {
		// Who answers Claude Code's policy and profile calls (control_plane.go):
		// the only place a missing or dead identity shows before a session
		// quietly loses its tools. The public listener gets the state only:
		// an account name can be an email address.
		identity := s.ControlPlaneIdentityStatus(request.Context())
		if s.publicSurface {
			identity.ID, identity.Pin = "", ""
		}
		payload["control_plane_identity"] = identity
	}
	// Whether the Codex Azure fallback is armed is otherwise invisible until a
	// pool outage, which is exactly when nobody wants to discover it was
	// misconfigured. Endpoint names only; keys never leave the process.
	if names := s.AzureCodex.endpointNames(); len(names) > 0 {
		payload["azure_codex"] = names
	}
	if names := s.CodexEgress.names(); len(names) > 0 {
		payload["codex_egress"] = names
	}
	if s.CodexOverloadFailover.enabled() {
		payload["codex_overload_failover"] = true
	}
	if held := s.overloadHeld.snapshot(); held != nil {
		// Requests currently waiting out an overload on their own account.
		payload["overload_retry_held"] = held
	}
	if counters := s.recoveryCounters.snapshot(time.Now()); len(counters) > 0 {
		payload["recovery_counters"] = counters
	}
	if release, ok := readReleaseState(s.ReleaseStatePath); ok {
		// Post-upgrade bake state written by the macOS deploy scripts.
		payload["release"] = release
	}
	writeJSON(w, payload)
}

func (s Server) handleStoreHandshake(w http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost || s.AccountRef == nil {
		http.NotFound(w, request)
		return
	}
	nonce := request.Header.Get(accounts.StoreHandshakeNonceHeader)
	verified, err := accounts.VerifyStoreHandshakeRequest(
		s.AccountRef.store.Dir, nonce, request.Header.Get(accounts.StoreHandshakeRequestHeader),
	)
	if err != nil || !verified {
		http.NotFound(w, request)
		return
	}
	storeID, err := accounts.StoreAuthorityID(s.AccountRef.store.Dir)
	if err != nil {
		http.NotFound(w, request)
		return
	}
	proof, err := accounts.ExistingStoreHandshakeResponseProof(s.AccountRef.store.Dir, nonce)
	if err != nil {
		http.NotFound(w, request)
		return
	}
	authorizeLocalDataConnection(request)
	writeJSON(w, map[string]string{"account_store_id": storeID, "account_store_proof": proof})
}

func (s Server) shadowHealthProof(challengeHex string) (string, bool) {
	if len(s.ShadowHealthKey) != sha256.Size || len(challengeHex) != hex.EncodedLen(sha256.Size) {
		return "", false
	}
	challenge, err := hex.DecodeString(challengeHex)
	if err != nil || len(challenge) != sha256.Size {
		return "", false
	}
	mac := hmac.New(sha256.New, s.ShadowHealthKey)
	_, _ = mac.Write([]byte(shadowHealthDomain))
	_, _ = mac.Write(challenge)
	return hex.EncodeToString(mac.Sum(nil)), true
}

// AccountImportState reports whether this server can accept `sr add` uploads.
// Account import denies every request when no credential is configured, and
// nothing else on the server reflects that, so a host whose binary updated past
// the credential requirement while its configuration stayed behind looks
// healthy right up until someone tries to add an account.
func (s Server) AccountImportState() string {
	if s.tenantAccountImportAuthorized ||
		s.TailnetAuth != nil ||
		strings.TrimSpace(s.AccountImportToken) != "" ||
		strings.TrimSpace(s.AdminToken) != "" || s.AccessTokens.HasAdmin() {
		return AccountImportEnabled
	}
	return AccountImportDisabled
}

// handleStreamStats reports dropped response streams grouped by which side
// ended them. A non-zero "proxy" count is the signal that subrouter dropped a
// stream while the client was still connected.
func (s Server) handleStreamStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.StreamDrops.Snapshot())
}

func (s Server) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(relay.PackedHeader, relay.PackedZstd)
	if s.Lifecycle != nil {
		w.Header().Set(relay.WorkerHeader, s.Lifecycle.turns.Worker())
		if question := r.Header.Get(relay.HasHeader); question != "" {
			if _, authorized := s.proxyCaller(r); authorized {
				w.Header().Set(relay.HasHeader, s.Lifecycle.turns.Has(question))
			}
		}
	}
	if s.Lifecycle != nil && s.Lifecycle.Draining() {
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, map[string]any{"ok": false, "draining": true})
		return
	}
	if s.ReadyCheck != nil {
		if err := s.ReadyCheck(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			writeJSON(w, map[string]any{"ok": false, "draining": false, "startup_ready": false})
			return
		}
	}
	writeJSON(w, map[string]any{"ok": true, "draining": false})
}

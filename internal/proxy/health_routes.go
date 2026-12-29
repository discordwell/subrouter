package proxy

import (
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/buildversion"
	"github.com/discordwell/subrouter/internal/relay"
)

// handleHealth is upstream's health body, served on both listeners (owner
// decision 6). On the public listener it runs against the configured server,
// not the stripped copy (see serverRoute.describesDaemon).
func (s Server) handleHealth(w http.ResponseWriter, request *http.Request) {
	payload := map[string]any{
		"ok":      true,
		"auth":    s.AuthMode(request),
		"version": buildversion.Version(),
		"build":   buildversion.Get(),
		// Whether `sr add` finds this door open, given the right token.
		"account_import": s.accountImport(request),
		// The status line reads this for when a session goes unlinked.
		"warm_idle_seconds": int(warmSessionIdleTTL().Seconds()),
	}
	if challenge := request.Header.Get(accounts.StoreAuthorityChallengeHeader); challenge != "" && s.AccountRef != nil && s.here(request) {
		if id, proof, err := accounts.StoreAuthorityProof(s.AccountRef.store.Dir, challenge); err == nil {
			payload["account_store_id"], payload["account_store_proof"] = id, proof
		}
	}
	payload["codex_provider_selection"] = true
	if s.tenantControlAuthorized {
		writeJSON(w, payload) // what follows is about the operator's machine
		return
	}
	// Automatic resets (PATCHES §93.3, §94.3): the mode, the owner's condition
	// and whether §94.2's rule decides.
	payload["auto_reset"] = autoResetHealth()
	if s.control {
		payload["pid"] = os.Getpid() // a deploy waits here for the worker that it started
	}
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
		if !s.azurePays() {
			payload["azure_codex_off"] = true
		}
		if len(s.AzureCodex.Models) > 0 {
			payload["azure_codex_models"] = s.AzureCodex.Models
		}
	}
	if names := s.CodexEgress.names(); len(names) > 0 {
		payload["codex_egress"] = names
	}
	if s.CodexOverloadFailover.enabled() {
		payload["codex_overload_failover"] = true
	}
	if s.overloadHeld != nil {
		// Requests currently waiting out an overload on their own account.
		payload["overload_retry_held"] = map[string]int64{"claude": s.claudeHeld.Load(), "codex": s.overloadHeld.Load()}
	}
	payload["recovery_counters"] = map[string]RecoveryCounters{"codex": s.recoveryCounters.snapshot(time.Now())}
	writeJSON(w, payload)
}

// accountImport is what requireAccountImportAuth can say yes to at the door where r came. A host whose settings name no token takes
// no login over the network, and nothing else would say so.
func (s Server) accountImport(r *http.Request) string {
	named := s.AccessTokens.HasOne(func(t accesstoken.Token) bool {
		return t.Role == accesstoken.RoleAdmin && !(s.publicSurface && t.IsShared()) || t.Role == accesstoken.RoleImport && !s.publicSurface
	})
	takes := named || s.control || s.tenantAccountImportAuthorized || s.TailnetAuth != nil || strings.TrimSpace(s.AdminToken+s.AccountImportToken) != ""
	if s.publicSurface {
		takes = named && (s.PublicAdmin || overTailnet(r))
	}
	if takes {
		return "enabled"
	}
	return "disabled"
}

// handleStreamStats reports dropped response streams grouped by which side
// ended them. A non-zero "proxy" count is the signal that subrouter dropped a
// stream while the client was still connected.
func (s Server) handleStreamStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.StreamDrops.Snapshot())
}

func (s Server) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(relay.PackedHeader, relay.PackedPieces)
	if s.Lifecycle != nil {
		w.Header().Set(relay.WorkerHeader, s.Lifecycle.turns.Worker())
		if question := r.Header.Get(relay.HasHeader); question != "" {
			if _, authorized := s.turnCaller(r); authorized {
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

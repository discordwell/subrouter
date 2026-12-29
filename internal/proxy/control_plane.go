package proxy

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
)

// controlPlanePath reports whether a path asks Anthropic a question about the
// CALLER rather than for inference: who am I, what may I use, what is my org.
// Everything under /api/ is account-scoped identity and entitlement -- the CLI's
// startup bootstrap (/api/claude_cli/bootstrap), /api/oauth/profile, skills,
// notification preferences. Codex's own backend lives under /backend-api/, so
// this prefix is Claude's control plane and nothing else.
//
// These must not be scheduled like inference. A pooled daemon answers each call
// from whichever account the scheduler picks, so consecutive calls describe
// DIFFERENT organizations, and the client caches whichever one replied as its
// own identity. Observed live: a Claude Code bootstrap answered by another
// account cached that account's organization settings, which hid a model from
// the picker for a user whose own accounts allowed it.
func controlPlanePath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

// claudeControlPlaneRequest reports a Claude control-plane call: the calls the
// hardened identity below answers, and whose answers are not inference
// evidence.
func claudeControlPlaneRequest(provider accounts.Provider, r *http.Request) bool {
	return r != nil && provider == accounts.ProviderClaude && controlPlanePath(r.URL.Path)
}

// identityAccount picks the single account that answers control-plane questions
// for a provider other than Claude (claudeControlPlaneIdentity is Claude's).
//
// Stability is the property that matters here, more than which account wins: a
// client caches the first answer and keeps it, so any fixed account is correct
// and any rotation is not. IdentityAccountID names one explicitly; without it
// the lowest account ID wins, which is arbitrary but survives restarts,
// scheduler state, exhaustion marks and account-list order.
//
// OAuth only: an API-key account has no subscription identity to report, so
// letting one answer would describe an organization the user does not have.
func (s Server) identityAccount(available []accounts.Account) (accounts.Account, bool) {
	candidates := oauthAccounts(available)
	if len(candidates) == 0 {
		return accounts.Account{}, false
	}
	if want := strings.TrimSpace(s.IdentityAccountID); want != "" {
		if account, ok := findAccount(candidates, want); ok {
			return account, true
		}
		// A named account that is gone must NOT silently fall through to the
		// rotating scheduler -- that is the bug this function exists to prevent.
		// The deterministic pick below is still stable, so the identity stays
		// consistent; it is just no longer the one that was asked for.
	}
	sorted := make([]accounts.Account, len(candidates))
	copy(sorted, candidates)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	return sorted[0], true
}

// The Claude control plane's identity is explicit, never dead, and loud.
//
// Claude Code in socket mode (SUBROUTER_CLAUDE_SOCKET) sends one control-plane
// call into the daemon, GET /api/claude_code/policy_limits, with no credential
// of its own, and every process needs a live 200 for it: without one it
// withholds WebFetch, DesignSync and channels and denies every policy key whose
// cache-miss rule is "deny". The account answering decides whose organization's
// policy the session gets. On 2026-11-19 a Mac's daemon had no pin, so the
// lowest account ID answered -- a setup token Anthropic had revoked -- and every
// socket session lost those tools, with nothing in health or the log saying
// why.
//
//   - With a socket configured (IdentityPinRequired), the pin answers or nothing
//     does: no pin, a pin naming no Claude OAuth account here, and a pin whose
//     current credential is recorded dead are each a 503 on /api/*, never
//     another account. Without a socket the deterministic fallback stays, minus
//     dead credentials, and health and the startup warning say the pin lost.
//   - A credential recorded dead is never picked: one that Anthropic refused to
//     renew (terminalCredFailure), or the revoked overlay
//     (claude_credential_health.go), set by Anthropic's 401 "has been revoked" or
//     403 "OAuth authentication is currently not allowed for this organization".
//     Both are keyed to that credential, so a re-login clears them.
//   - A refresh verdict against the identity never fails over to another account
//     (refreshSelectedAccount): the call is a 503.
//   - A control-plane answer is not inference evidence: its 401, 403 or 429 sets
//     no scheduler mark (captureResponseBodyForRequest).
//   - Health reports control_plane_identity, and serve warns at startup.
const (
	// identityPinned: identity names a Claude OAuth account
	// here whose current credential is not recorded dead. It answers.
	identityPinned = "pinned"
	// identityDefault: no pin and no socket. The lowest live account ID answers.
	identityDefault = "default"
	// identityUnpinned: a socket is configured and nothing is pinned.
	identityUnpinned = "unpinned"
	// identityMissing: the pin names no Claude OAuth account here.
	identityMissing = "missing"
	// identityDead: the pinned account's current credential is recorded dead.
	identityDead = "dead"
	// identityNone: no pin, no socket, and no live Claude OAuth account.
	identityNone = "none"
	// identityRefreshFailed is a refusal, not a health state: the identity's
	// token refresh reached a verdict that it cannot serve.
	identityRefreshFailed = "refresh_failed"
)

// controlPlaneIdentityReason is X-Subrouter-Reason, and the traffic error
// class, of a control-plane call no identity may answer.
const controlPlaneIdentityReason = "control_plane_identity"

// claudeIdentity is who answers the Claude control plane, and why.
type claudeIdentity struct {
	// Account answers. Zero when nothing may.
	Account accounts.Account
	// Pinned is the account the pin names, whether or not its credential is
	// live. Zero when the pin is unset or names no account here.
	Pinned accounts.Account
	// State is one of the identity* health words.
	State string
}

// claudeControlPlaneIdentity resolves the Claude control plane's identity over
// the Claude accounts available now, reading credentials as they are in
// memory (the request path re-reads a dead pin's store: see
// accountForSessionProviderWithOptions).
func (s Server) claudeControlPlaneIdentity(available []accounts.Account) claudeIdentity {
	candidates := oauthAccounts(available)
	dead := s.claudeCredentialDead()
	if pin := strings.TrimSpace(s.IdentityAccountID); pin != "" {
		identity := claudeIdentity{State: identityMissing}
		if account, ok := findAccount(candidates, pin); ok {
			if !dead(account) {
				return claudeIdentity{Account: account, Pinned: account, State: identityPinned}
			}
			identity = claudeIdentity{Pinned: account, State: identityDead}
		}
		if !s.IdentityPinRequired {
			identity.Account, _ = lowestLiveAccount(candidates, dead)
		}
		return identity
	}
	if s.IdentityPinRequired {
		return claudeIdentity{State: identityUnpinned}
	}
	if account, ok := lowestLiveAccount(candidates, dead); ok {
		return claudeIdentity{Account: account, State: identityDefault}
	}
	return claudeIdentity{State: identityNone}
}

// claudeCredentialDead reports whether an account's current login is over:
// Anthropic refused its access token, or refused to renew it.
func (s Server) claudeCredentialDead() func(accounts.Account) bool {
	var file claudeCostStateFile
	if costs := s.claudeCostStore(); costs != nil {
		file = costs.snapshot()
	}
	return func(account accounts.Account) bool {
		if _, refused := s.AccountRef.terminalCredFailure(account); refused {
			return true
		}
		_, revoked := claudeRevokedSince(file, account.ID, account.CredentialIdentity())
		return revoked
	}
}

// lowestLiveAccount is the deterministic pick: the lowest account ID whose
// credential is not recorded dead.
func lowestLiveAccount(candidates []accounts.Account, dead func(accounts.Account) bool) (accounts.Account, bool) {
	var best accounts.Account
	found := false
	for _, account := range candidates {
		if dead(account) {
			continue
		}
		if !found || account.ID < best.ID {
			best, found = account, true
		}
	}
	return best, found
}

// controlPlaneIdentityError refuses a Claude control-plane call that no
// account may answer. The handler answers it 503
// (writeControlPlaneIdentityUnavailable); no other account is tried.
type controlPlaneIdentityError struct {
	State string
	// Account is the identity account the refusal is about, "" when there is
	// none.
	Account string
	cause   error
}

func (e *controlPlaneIdentityError) Error() string {
	message := "claude control-plane identity unavailable: " + e.State
	if e.cause != nil {
		message += ": " + e.cause.Error()
	}
	return message
}

func (e *controlPlaneIdentityError) Unwrap() error { return e.cause }

// controlPlaneIdentityFix is the operator's next step for a state and what
// caused it.
func controlPlaneIdentityFix(state string, cause error) string {
	if !signInHelps(cause) {
		return "put right what the error names on this machine; the login needs no new sign-in"
	}
	switch state {
	case identityUnpinned:
		return "sr config set identity <a working Claude account in your own organization>"
	case identityMissing:
		return "identity in config.json names no Claude OAuth account here; fix the name or add the account"
	case identityDead, identityRefreshFailed:
		return "sign the identity account in again ('sr claude addr <name>' for a browser login, 'sr claude add <name>' for a setup token), or pin another"
	case identityNone:
		return "add a Claude OAuth account"
	}
	return ""
}

// writeControlPlaneIdentityUnavailable answers a refused control-plane call.
// No body names an account: the log line does.
func (s Server) writeControlPlaneIdentityUnavailable(w http.ResponseWriter, r *http.Request, agentType, sessionID string, refusal *controlPlaneIdentityError) {
	markTrafficErrorClass(r.Context(), controlPlaneIdentityReason)
	if s.Logger != nil {
		fields := []any{
			"agent", agentType,
			"session", sessionID,
			"path", r.URL.Path,
			"state", refusal.State,
			"pin", strings.TrimSpace(s.IdentityAccountID),
			"account", refusal.Account,
			"fix", controlPlaneIdentityFix(refusal.State, refusal.cause),
		}
		if refusal.cause != nil {
			fields = append(fields, "error", refusal.cause.Error())
		}
		s.Logger.Warn("claude control-plane call refused: no identity account may answer it", fields...)
	}
	w.Header().Set(subrouterReasonHeader, controlPlaneIdentityReason)
	http.Error(w, "subrouter: no Claude control-plane identity may answer this call ("+refusal.State+
		"); see control_plane_identity in /_subrouter/health", http.StatusServiceUnavailable)
}

// ControlPlaneIdentity is health's control_plane_identity.
type ControlPlaneIdentity struct {
	// ID is the account that answers Claude control-plane calls, "" when none
	// may.
	ID    string `json:"id"`
	State string `json:"state"`
	// Pin is identity in config.json when it is set and does not answer.
	Pin string `json:"pin,omitempty"`
}

// controlPlaneIdentityConfigured: health reports the identity only where it was
// configured, so an unconfigured daemon's health body is unchanged.
func (s Server) controlPlaneIdentityConfigured() bool {
	return s.IdentityPinRequired || strings.TrimSpace(s.IdentityAccountID) != ""
}

// ControlPlaneIdentityStatus reports who answers the Claude control plane now.
func (s Server) ControlPlaneIdentityStatus(ctx context.Context) ControlPlaneIdentity {
	identity := s.claudeControlPlaneIdentity(filterAccountsForProvider(s.accountListContext(ctx), accounts.ProviderClaude))
	status := ControlPlaneIdentity{ID: identity.Account.ID, State: identity.State}
	if identity.State == identityMissing || identity.State == identityDead {
		status.Pin = strings.TrimSpace(s.IdentityAccountID)
	}
	return status
}

// WarnControlPlaneIdentity logs, once at startup, a Claude control-plane
// identity that is not what the configuration asks for.
func (s Server) WarnControlPlaneIdentity(ctx context.Context) {
	if s.Logger == nil {
		return
	}
	status := s.ControlPlaneIdentityStatus(ctx)
	switch status.State {
	case identityPinned:
		s.Logger.Info("claude control-plane identity", "account", status.ID)
	case identityDefault:
	default:
		answering := status.ID
		if answering == "" {
			answering = "nobody: /api/* answers 503"
		}
		s.Logger.Warn("claude control-plane identity is not the configured one",
			"state", status.State, "pin", strings.TrimSpace(s.IdentityAccountID), "answering", answering,
			"socket", s.IdentityPinRequired, "fix", controlPlaneIdentityFix(status.State, nil))
	}
}

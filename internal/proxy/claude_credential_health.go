package proxy

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zlib"
	"github.com/klauspost/compress/zstd"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/models"
)

// Claude credential death tracking.
//
// Anthropic ends a Claude OAuth credential in two ways the router can see:
// a 401 "OAuth access token has been revoked." and a 403 permission_error
// "OAuth authentication is currently not allowed for this organization."
// Either one is final for that credential. The router records the death in
// the revoked overlay of claude-cost-state.json, which keeps the account out
// of routing until a re-login changes the credential, and logs one event per
// alive-to-dead transition.

const (
	// claudeLivenessProbeInterval bounds liveness probes of accounts the
	// usage sweep otherwise skips (exhausted until a known reset).
	claudeLivenessProbeInterval = 15 * time.Minute
	// claudeAliveRecheckEvery bounds how often a stream of successful
	// responses rereads the dead overlay to notice a recovery.
	claudeAliveRecheckEvery = time.Minute
	claudeErrorBodyMax      = 64 << 10
)

// Death sources.
const (
	claudeDeathSourceProxy = "proxy"
	claudeDeathSourceProbe = "probe"
)

// claudeCredentialHealth is when each account was last looked at: for a recovery,
// and by a liveness probe.
type claudeCredentialHealth struct {
	mu           sync.Mutex
	logger       *slog.Logger
	aliveChecked map[string]time.Time
	probeAt      map[string]time.Time
}

func newClaudeCredentialHealth(logger *slog.Logger) *claudeCredentialHealth {
	return &claudeCredentialHealth{logger: logger, aliveChecked: map[string]time.Time{}, probeAt: map[string]time.Time{}}
}

func (h *claudeCredentialHealth) setLogger(logger *slog.Logger) {
	if h == nil || logger == nil {
		return
	}
	h.mu.Lock()
	h.logger = logger
	h.mu.Unlock()
}

func (h *claudeCredentialHealth) log() *slog.Logger {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.logger != nil {
		return h.logger
	}
	return slog.Default()
}

// claudeHealth returns the ref's shared tracker, created on first use.
func (r *AccountRef) claudeHealth() *claudeCredentialHealth {
	if r == nil {
		return nil
	}
	if h := r.claudeHealthTracker.Load(); h != nil {
		return h
	}
	r.claudeHealthTracker.CompareAndSwap(nil, newClaudeCredentialHealth(nil))
	return r.claudeHealthTracker.Load()
}

// claudeHealth returns the tracker for this server: the ref's when it has
// one, else the one Handler created.
func (s Server) claudeHealth() *claudeCredentialHealth {
	if s.AccountRef != nil {
		return s.AccountRef.claudeHealth()
	}
	return s.claudeHealthFallback
}

// noteOK takes in a successful upstream answer and reports whether the
// caller should check the dead overlay for a recovery now.
func (h *claudeCredentialHealth) noteOK(accountID string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Sub(h.aliveChecked[accountID]) < claudeAliveRecheckEvery {
		return false
	}
	h.aliveChecked[accountID] = now
	return true
}

func writeFileAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, data, 0o600)
}

// claimLivenessProbe allows one liveness probe per account per
// claudeLivenessProbeInterval.
func (h *claudeCredentialHealth) claimLivenessProbe(accountID string, now time.Time) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if last, ok := h.probeAt[accountID]; ok && now.Sub(last) < claudeLivenessProbeInterval {
		return false
	}
	h.probeAt[accountID] = now
	return true
}

// markClaudeCredentialDead records a dead Claude OAuth credential in the
// revoked overlay, which keeps it out of routing until its credential
// changes. The first answer for a credential logs the death, with turn, what
// is known of the turn that met it; repeats are silent.
func markClaudeCredentialDead(costs *claudeCostStore, health *claudeCredentialHealth, account accounts.Account, identity string, evidence claudeRevokedState, turn ...any) {
	if costs == nil || account.ID == "" || identity == "" {
		return
	}
	stored, transition := costs.markDead(account.ID, identity, evidence)
	if !transition || health == nil {
		return
	}
	health.log().Warn("claude account credential dead", append([]any{
		"account", account.ID, "kind", stored.kind(), "status", stored.Status,
		"error_type", stored.ErrorType, "error_message", stored.ErrorMessage, "request_id", stored.RequestID,
		"source", stored.Source, "first_seen", stored.FirstSeen.UTC().Format(time.RFC3339),
	}, turn...)...)
}

// noteClaudeCredentialAlive records a successful Messages answer for the
// account's current credential. When the account was recorded dead with an
// older credential (a re-login replaced it), the record is cleared and the
// recovery logged once. A record for the current credential is never
// cleared here: a live answer for it can only be one that was in flight
// when the death was recorded, since dead credentials are not routed or
// probed.
func noteClaudeCredentialAlive(costs *claudeCostStore, health *claudeCredentialHealth, account accounts.Account, credentialIdentity func() string, source string) {
	if health == nil || account.ID == "" {
		return
	}
	now := time.Now()
	if !health.noteOK(account.ID, now) || costs == nil {
		return
	}
	state, dead := costs.snapshot().Revoked[account.ID]
	if !dead {
		return
	}
	identity := credentialIdentity()
	if identity == "" || state.CredentialFingerprint == claudeCredentialFingerprint(identity) {
		return
	}
	prior, cleared := costs.clearDead(account.ID)
	if !cleared {
		return
	}
	health.log().Info("claude account credential recovered",
		"account", account.ID, "kind", prior.kind(), "source", source, "dead_since", prior.FirstSeen.UTC().Format(time.RFC3339))
}

// claudeOAuthDeathCandidate reports whether account is a Claude OAuth
// account, the only kind whose death this tracks.
func (s Server) claudeOAuthDeathCandidate(account accounts.Account) bool {
	return account.ID != "" && accountProviderOrCodex(account) == accounts.ProviderClaude &&
		s.claudeAuthMode(account) != accounts.AuthModeAPIKey
}

// noteClaudeCredentialResponse classifies a Claude 401/403 answer by its
// error envelope (decodedBody: already decoded with decodedUpstreamBody) and
// records a credential death. It returns the death kind, or "" when the
// answer is not one.
func (s Server) noteClaudeCredentialResponse(account accounts.Account, status int, header http.Header, decodedBody []byte, session, path string) string {
	if (status != http.StatusUnauthorized && status != http.StatusForbidden) || !s.claudeOAuthDeathCandidate(account) {
		return ""
	}
	envelope := agentclaude.ParseErrorEnvelope(decodedBody)
	if envelope.RequestID == "" {
		envelope.RequestID = agentclaude.BoundedToken(header.Get("request-id"))
	}
	kind := agentclaude.ClassifyCredentialDeath(status, envelope.Type, envelope.Message)
	if kind == "" {
		return ""
	}
	identity := account.CredentialIdentity()
	if identity == "" {
		identity = s.claudeCredentialIdentity(account.ID)
	}
	costs := s.claudeCosts
	if costs == nil {
		costs = s.AccountRef.claudeCostStore()
	}
	markClaudeCredentialDead(costs, s.claudeHealth(), account, identity, claudeRevokedState{
		Kind: kind, Status: status, ErrorType: envelope.Type, ErrorMessage: envelope.Message,
		RequestID: envelope.RequestID, Source: claudeDeathSourceProxy,
	}, "session", session, "path", path)
	return kind
}

// noteClaudeProxySuccess records a successful Claude Messages answer. It
// runs on every 2xx, so it skips the auth-mode lookup: an API key never has
// a dead record.
func (s Server) noteClaudeProxySuccess(account accounts.Account) {
	if account.ID == "" || account.AuthMode == accounts.AuthModeAPIKey {
		return
	}
	costs := s.claudeCosts
	if costs == nil {
		costs = s.AccountRef.claudeCostStore()
	}
	noteClaudeCredentialAlive(costs, s.claudeHealth(), account, func() string {
		if identity := account.CredentialIdentity(); identity != "" {
			return identity
		}
		return s.claudeCredentialIdentity(account.ID)
	}, claudeDeathSourceProxy)
}

// askClaudeLimits asks a model of each family, with one token, for the limit
// that only its own answers name, and records what the answer proves: a
// credential death, or a live credential. An answer without limits is an error
// or nothing, never a used-up meter: a bare 429 is a burst, or a question that
// does not look like Claude Code.
//
// A setup token cannot read the usage endpoint. When it can't have the model
// either, the answer says nothing about the rest of the plan, and the account
// got no turns at all. A model that every plan has then names its limits, and the
// family's own counts as spent.
func (r *AccountRef) askClaudeLimits(ctx context.Context, client *http.Client, account accounts.Account, families []models.Family) (windows []accounts.UsageWindow, err error) {
	if r.PinOnlyAccount(account.ID) {
		// A Messages call spends the quota of an account that only its pinned
		// sessions spend (§98). No windows and no error: the usage read stands
		// alone, as when the question has nothing to add.
		return nil, nil
	}
	ask := func(family string) (agentclaude.Answer, error) {
		asked := time.Now()
		answer, err := agentclaude.Ask(ctx, client, account.Token, family)
		if err == nil {
			r.noteClaudeProbeResult(account, answer, asked)
		}
		return answer, err
	}
	for _, family := range families {
		answer, err := ask(family.Name)
		if err != nil {
			return nil, err
		}
		if answer.Refused && !hasAccountWindows(answer.Windows) && r.claudeUsageScopeDeniedFor(ctx, account) {
			if !hasAccountWindows(windows) {
				if answer, err = ask(models.ForLimits); err != nil {
					return nil, err
				}
			}
			if hasAccountWindows(windows) || hasAccountWindows(answer.Windows) {
				answer.Windows = append(answer.Windows, accounts.UsageWindow{Name: family.Window, Feature: family.Name, UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60})
			}
		}
		if len(answer.Windows) == 0 && answer.Failure != nil {
			return nil, answer.Failure
		}
		windows = mergeUsageWindows(windows, answer.Windows)
	}
	return windows, nil
}

func (r *AccountRef) noteClaudeProbeResult(account accounts.Account, result agentclaude.Answer, asked time.Time) {
	if r == nil || account.ID == "" || account.AuthMode == accounts.AuthModeAPIKey {
		return
	}
	costs, health := r.claudeCostStore(), r.claudeHealth()
	if result.Alive() {
		noteClaudeCredentialAlive(costs, health, account, account.CredentialIdentity, claudeDeathSourceProbe)
		r.hearLogin(account, nil, asked)
		return
	}
	failure := result.Failure
	if failure == nil {
		return
	}
	r.hearLogin(account, failure, asked)
	kind := agentclaude.ClassifyCredentialDeath(failure.StatusCode, failure.ErrorType, failure.Message)
	if kind == "" {
		return
	}
	markClaudeCredentialDead(costs, health, account, account.CredentialIdentity(), claudeRevokedState{
		Kind: kind, Status: failure.StatusCode, ErrorType: failure.ErrorType, ErrorMessage: failure.Message,
		RequestID: failure.RequestID, Source: claudeDeathSourceProbe,
	})
}

// probeClaudeLiveness checks a Claude account that the usage sweep skips
// (exhausted until a known reset) so its credential death is noticed
// without traffic. Its answer is liveness evidence only, never a score.
func (r *AccountRef) probeClaudeLiveness(ctx context.Context, client *http.Client, account accounts.Account) {
	if r.PinOnlyAccount(account.ID) {
		// Never a paid probe on a pin-only account (§98).
		return
	}
	asked := time.Now()
	result, err := agentclaude.Ask(ctx, client, account.Token, models.ForLogin)
	if err != nil {
		return
	}
	r.noteClaudeProbeResult(account, result, asked)
}

// decodedUpstreamBody undoes the response Content-Encoding of an error body
// prefix so classifiers and logs see the JSON envelope. The Go transport
// already decodes gzip it asked for itself; this covers an upstream that
// answered an encoding the client offered. It returns body unchanged when
// the encoding is unknown or the bytes do not decode.
func decodedUpstreamBody(body []byte, header http.Header) []byte {
	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Encoding")))
	if len(body) == 0 || encoding == "" || encoding == "identity" {
		return body
	}
	var reader io.Reader
	switch encoding {
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return body
		}
		defer gz.Close()
		reader = gz
	case "deflate":
		// HTTP deflate is zlib-wrapped; some servers send raw deflate.
		if zr, err := zlib.NewReader(bytes.NewReader(body)); err == nil {
			defer zr.Close()
			reader = zr
		} else {
			fr := flate.NewReader(bytes.NewReader(body))
			defer fr.Close()
			reader = fr
		}
	case "br":
		reader = brotli.NewReader(bytes.NewReader(body))
	case "zstd":
		decoder, err := zstd.NewReader(bytes.NewReader(body), zstd.WithDecoderMaxMemory(claudeErrorBodyMax*4))
		if err != nil {
			return body
		}
		defer decoder.Close()
		reader = decoder
	default:
		return body
	}
	decoded, err := io.ReadAll(io.LimitReader(reader, claudeErrorBodyMax))
	if len(decoded) == 0 || (err != nil && !json.Valid(decoded)) {
		// A failed decode (for example raw-deflate garbage from a body that
		// was never compressed) keeps the original bytes.
		return body
	}
	return decoded
}

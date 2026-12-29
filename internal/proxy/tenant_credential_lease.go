package proxy

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/session"
)

const (
	loanTTL = 5 * time.Minute
	// A borrower says what the provider answered it, and nothing proves that. So it keeps an account out of the pool for minutes, and
	// never until the reset that it names.
	borrowerRefusalTTL = 5 * time.Minute
	borrowerRefusalMax = 15 * time.Minute
	maxLoans           = 4096
	maxLoanBody        = 64 << 10
)

// loanBook has the loans that a borrower may still report on.
type loanBook struct {
	mu    sync.Mutex
	loans map[string]loan
}

// loan is a login that another daemon has for a while, to send the turns of a chat with.
type loan struct {
	account   accounts.Account
	poolModel string
	expiresAt time.Time
}

type loanRequest struct {
	Provider         string `json:"provider"`
	RequiredAuthMode string `json:"requiredAuthMode,omitempty"`
	AgentType        string `json:"agentType,omitempty"`
	SessionID        string `json:"sessionId"`
	UserEmail        string `json:"userEmail,omitempty"`
	PreferAccountID  string `json:"preferAccountId,omitempty"`
	ForceAccountID   string `json:"forceAccountId,omitempty"`
	Model            string `json:"model,omitempty"`
	// SessionToken is what a borrower got with its chat's loan before.
	SessionToken string `json:"sessionToken,omitempty"`
}

type loanReport struct {
	Outcome    broker.LeaseOutcome       `json:"outcome"`
	StatusCode int                       `json:"statusCode,omitempty"`
	Scope      broker.LeaseCooldownScope `json:"scope,omitempty"`
	RetryAt    int64                     `json:"retryAt,omitempty"`
}

func (input *loanRequest) normalize() {
	input.Provider = strings.ToLower(strings.TrimSpace(input.Provider))
	if provider, ok := APIKeyProviderForName(input.Provider); ok {
		input.Provider = string(provider)
	}
	input.RequiredAuthMode = strings.ToLower(strings.TrimSpace(input.RequiredAuthMode))
	input.AgentType = cmp.Or(session.NormalizeAgentType(input.AgentType), string(schedulerAccountProvider(accounts.Provider(input.Provider))))
	input.SessionID = strings.TrimSpace(input.SessionID)
	input.UserEmail = session.NormalizeUserEmail(input.UserEmail)
	input.PreferAccountID = session.NormalizeAccountID(input.PreferAccountID)
	input.ForceAccountID = session.NormalizeAccountID(input.ForceAccountID)
	input.Model = session.NormalizeModel(input.Model)
	input.SessionToken = strings.TrimSpace(input.SessionToken)
}

func (b *loanBook) handleIssue(server *Server, t tenant.Tenant, w http.ResponseWriter, r *http.Request) {
	var input loanRequest
	if err := decodeLoanJSON(w, r, &input); err != nil {
		http.Error(w, "invalid credential lease request", http.StatusBadRequest)
		return
	}
	pinned := strings.TrimSpace(input.ForceAccountID) != ""
	input.normalize()
	provider := accounts.Provider(input.Provider)
	if provider != accounts.ProviderCodex && provider != accounts.ProviderClaude &&
		provider != accounts.ProviderQwenToken && provider != accounts.ProviderQwenAnthropic {
		http.Error(w, "unsupported credential lease provider", http.StatusBadRequest)
		return
	}
	switch accounts.AuthMode(input.RequiredAuthMode) {
	case "", accounts.AuthModeOAuth, accounts.AuthModeAPIKey:
	default:
		http.Error(w, "unsupported credential lease auth mode", http.StatusBadRequest)
		return
	}
	if input.SessionID == "" || len(input.SessionID) > 512 ||
		len(input.AgentType) > 64 || len(input.UserEmail) > 320 ||
		len(input.PreferAccountID) > 512 || len(input.ForceAccountID) > 512 || len(input.Model) > 256 ||
		len(input.SessionToken) > 128 || pinned && input.ForceAccountID == "" {
		http.Error(w, "invalid credential lease request", http.StatusBadRequest)
		return
	}

	placement := server.openPlacement(input.AgentType, input.SessionID)
	account, err := server.accountToLend(r, provider, input, placement)
	if err != nil {
		placement.end()
		if r.Context().Err() != nil {
			return
		}
		if server.Logger != nil {
			server.Logger.Warn("no login to lend", "provider", provider, "session", input.SessionID, "model", input.Model, "error", err)
		}
		if again := server.lendsAgainAt(r.Context(), provider, input, err); !again.IsZero() {
			w.Header().Set("Retry-After", strconv.FormatInt(ceilSeconds(time.Until(again)), 10))
		}
		http.Error(w, "credential lease unavailable", http.StatusServiceUnavailable)
		return
	}
	issuedAt := time.Now().UTC()
	lent := loan{account: account, poolModel: loanPoolModel(provider, input.Model), expiresAt: issuedAt.Add(loanTTL)}
	leaseID := b.add(lent, issuedAt)
	// Its turns run at the borrower. The chat counts on the account here for as long as it may send them.
	placement.lentOut(account, loanTTL)

	_, generation := server.accountListSnapshotContext(r.Context())
	// Built key by key rather than from a struct so the borrower's hard reject
	// list (refreshToken, idToken, credentials, tokens, apiKey — see
	// broker.leaseWire.UnmarshalJSON) cannot be reached by a future field
	// rename on accounts.Account.
	wire := map[string]any{
		"leaseId": leaseID, "accountId": account.ID,
		"provider": provider, "authMode": account.AuthMode,
		"token": account.Token,
		"label": account.Label, "email": account.Email,
		"credentialGeneration": max(1, generation),
		// A borrower that has one asks for the loans of a chat's models side by side, and else one after the other.
		"sessionToken": cmp.Or(input.SessionToken, "session_"+rand.Text()),
		"issuedAt":     issuedAt.Format(time.RFC3339Nano),
		"expiresAt":    lent.expiresAt.Format(time.RFC3339Nano),
	}
	if account.AccountID != "" {
		// Codex refuses a request whose ChatGPT-Account-ID does not match the
		// token, so the borrower cannot spend this credential without it.
		wire["providerAccountId"] = account.AccountID
	}
	if credentialExpiresAt, ok := leasedCredentialExpiry(r.Context(), server, provider, account); ok {
		wire["credentialExpiresAt"] = credentialExpiresAt.Format(time.RFC3339Nano)
	}
	writeJSON(w, map[string]any{"teamId": t.ID, "lease": wire})
}

// accountToLend is the account that a turn of the borrower's chat would get here, with a login that works now. It is chosen as for
// a turn, and again while the renewal of a login, or what is heard during it, takes the chosen account out.
func (s Server) accountToLend(r *http.Request, provider accounts.Provider, input loanRequest, placement *turnPlacement) (accounts.Account, error) {
	turn := r.Clone(r.Context())
	turn.Header, turn.Body, turn.URL.RawQuery = http.Header{}, http.NoBody, ""
	for header, value := range map[string]string{
		"X-Subrouter-Model": input.Model, "X-Subrouter-Account-ID": input.ForceAccountID, "X-Subrouter-User-Email": input.UserEmail,
	} {
		if value != "" {
			turn.Header.Set(header, value)
		}
	}
	options := accountSelectionOptions{
		allowFableAPIKeyPool: true,
		oauthOnly:            input.RequiredAuthMode == string(accounts.AuthModeOAuth),
		keysOnly:             input.RequiredAuthMode == string(accounts.AuthModeAPIKey),
		preferredAccountID:   input.PreferAccountID,
		placement:            placement,
	}
	poolModel, tried := loanPoolModel(provider, input.Model), map[string]struct{}{}
	for {
		account, _, _, err := s.accountForSessionProviderWithOptions(provider, input.AgentType, input.SessionID, turn, options)
		if _, twice := tried[account.ID]; err == nil && twice {
			err = errors.New("every account is out for now")
		}
		if err != nil {
			if input.ForceAccountID != "" || options.keysOnly {
				return accounts.Account{}, err
			}
			// One whose refusal is over may still read as spent, for as long as its usage can not be read.
			again, ok := s.claimRecoveryProbeCandidate(r.Context(), provider, poolModel, tried)
			if !ok {
				return accounts.Account{}, err
			}
			_, err = s.Sessions.Put(input.AgentType, input.SessionID, again.ID, input.UserEmail)
			return again, err
		}
		tried[account.ID] = struct{}{}
		renewed, err := s.refreshAccount(r.Context(), account)
		switch {
		case err != nil && (refreshFailureIsTransient(r.Context(), err) || !refreshFailureCannotServe(err)):
			return accounts.Account{}, errors.Join(errRefreshTransient, err)
		case err != nil:
		case strings.TrimSpace(renewed.Token) == "":
			s.markAccountExhaustedCredentialForAccount(renewed)
		default:
			if _, out := s.outUntil(renewed, poolModel, time.Now()); !out {
				return renewed, nil
			}
		}
	}
}

// lendsAgainAt is when it is worth asking again after err: at once if a renewal only did not get through, else when the first of
// the accounts comes back. It is zero where no time brings one back.
func (s Server) lendsAgainAt(ctx context.Context, provider accounts.Provider, input loanRequest, err error) (first time.Time) {
	now := time.Now()
	if errors.Is(err, errRefreshTransient) {
		return now.Add(2 * time.Second)
	}
	for _, account := range filterAccountsForProvider(s.accountListContext(ctx), provider) {
		if input.ForceAccountID != "" && !accountMatches(account, input.ForceAccountID) ||
			input.RequiredAuthMode != "" && string(account.AuthMode) != input.RequiredAuthMode {
			continue
		}
		if until, _ := s.outUntil(account, loanPoolModel(provider, input.Model), now); until.After(now) && (first.IsZero() || until.Before(first)) {
			first = until
		}
	}
	return first
}

// outUntil is whether an account is out for poolModel, and until when if a time brings it back.
func (s Server) outUntil(account accounts.Account, poolModel string, now time.Time) (time.Time, bool) {
	provider := schedulerAccountProvider(account.Provider)
	if account.AuthMode == accounts.AuthModeAPIKey { // it has no meters, and no meter is no empty one
		return s.SchedulerRef.ExplicitBlockedUntilFor(provider, account.ID, poolModel, now)
	}
	return s.SchedulerRef.BlockedUntilFor(provider, account.ID, poolModel, now)
}

func loanPoolModel(provider accounts.Provider, model string) string {
	if provider == accounts.ProviderClaude {
		return models.Pool(model)
	}
	return model
}

func (b *loanBook) add(lent loan, now time.Time) string {
	id := "lease_" + rand.Text()
	b.mu.Lock()
	defer b.mu.Unlock()
	for old, other := range b.loans {
		if !now.Before(other.expiresAt) || len(b.loans) >= maxLoans { // only its report is lost
			delete(b.loans, old)
		}
	}
	if b.loans == nil {
		b.loans = map[string]loan{}
	}
	b.loans[id] = lent
	return id
}

func (b *loanBook) handleReport(server *Server, w http.ResponseWriter, r *http.Request) {
	id, events := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/_subrouter/leases/"), "/events")
	if !events || id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	var report loanReport
	if err := decodeLoanJSON(w, r, &report); err != nil {
		http.Error(w, "invalid credential lease report", http.StatusBadRequest)
		return
	}
	now := time.Now()
	b.mu.Lock()
	lent, known := b.loans[id]
	b.mu.Unlock()
	if !known || !now.Before(lent.expiresAt) {
		http.NotFound(w, r)
		return
	}
	poolModel, until, ok := lent.refusal(report, now)
	if !ok {
		http.Error(w, "invalid credential lease report", http.StatusBadRequest)
		return
	}
	if !until.IsZero() {
		b.mu.Lock()
		delete(b.loans, id)
		b.mu.Unlock()
		server.keepOut(lent.account, poolModel, until, report.Outcome == broker.LeaseUnauthorized)
		if server.Logger != nil {
			server.Logger.Warn("a borrower was refused with an account", "account", lent.account.ID, "outcome", report.Outcome,
				"status", report.StatusCode, "pool", poolModel, "until", until.Format(time.RFC3339))
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// refusal is what a report says about the account: which models it refuses, "" for all, and until when it is left out. The zero
// time is for one that refuses nothing.
func (l loan) refusal(report loanReport, now time.Time) (poolModel string, until time.Time, ok bool) {
	claude := schedulerAccountProvider(l.account.Provider) == accounts.ProviderClaude
	until = now.Add(borrowerRefusalTTL)
	switch report.Outcome {
	case broker.LeaseSuccess, broker.LeaseProviderError:
		return "", time.Time{}, true
	case broker.LeaseUnauthorized:
		return "", until, true
	case broker.LeaseForbidden:
		if claude && l.account.AuthMode == accounts.AuthModeOAuth { // the organization has turned OAuth off
			return "", until, true
		}
		return l.poolModel, until, true
	case broker.LeaseRateLimited:
		if named := time.UnixMilli(report.RetryAt); named.After(now) {
			until = named
		}
		if latest := now.Add(borrowerRefusalMax); until.After(latest) {
			until = latest
		}
		if claude && report.Scope != broker.LeaseCooldownAccount {
			return l.poolModel, until, true
		}
		return "", until, true
	}
	return "", time.Time{}, false
}

// keepOut takes an account out on the word of a borrower. What this server was told itself stands if it lasts longer.
func (s Server) keepOut(account accounts.Account, poolModel string, until time.Time, login bool) {
	provider := schedulerAccountProvider(account.Provider)
	if held, _ := s.SchedulerRef.ExplicitBlockedUntilFor(provider, account.ID, poolModel, time.Now()); held.After(until) {
		return
	}
	if login { // until a new one is there
		s.refuseLogin(account, loginRefusal{Kind: loginDenied, Status: http.StatusUnauthorized, Source: "a borrower"})
		return
	}
	s.SchedulerRef.MarkExhaustedUntil(provider, account.ID, poolModel, until)
}

func decodeLoanJSON(w http.ResponseWriter, r *http.Request, out any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLoanBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("more than one JSON value")
	}
	return nil
}

// leasedCredentialExpiry reports when the leased token itself stops working,
// which the lease TTL does not track: a 5-minute lease can hand out an access
// token with 30 seconds left on it, and without this the borrower only learns
// that from a 401 mid-request. Reported only when actually known — omitting the
// field costs the borrower a retry, while a guessed one retires a live token.
// Keyed on the requested provider, not account.Provider, because a legacy
// account carries an empty provider yet is leased and spent as Codex.
func leasedCredentialExpiry(
	ctx context.Context,
	server *Server,
	provider accounts.Provider,
	account accounts.Account,
) (time.Time, bool) {
	switch provider {
	case accounts.ProviderClaude:
		return claudeCredentialExpiry(ctx, server, account)
	case accounts.ProviderCodex:
		// Nothing on disk records a Codex expiry; the access token is a JWT and
		// publishes its own.
		millis, ok := accounts.JWTExpiryMillis(account.Token)
		if !ok || millis <= 0 {
			return time.Time{}, false
		}
		return time.UnixMilli(millis).UTC(), true
	default:
		return time.Time{}, false
	}
}

// claudeCredentialExpiry reads the expiry Claude stores beside the credential.
// profileAccount records that profile's config directory as the account Source,
// and that path is the whole handle the store needs to read it back.
func claudeCredentialExpiry(
	ctx context.Context,
	server *Server,
	account accounts.Account,
) (time.Time, bool) {
	if account.Source == "" {
		return time.Time{}, false
	}
	store := agentclaude.Store{}
	if server.AccountRef != nil {
		store = server.AccountRef.claudeStore
	}
	credential, err := store.ReadCredential(ctx, account.Source)
	if err != nil || credential == nil || credential.ExpiresAt <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(credential.ExpiresAt).UTC(), true
}

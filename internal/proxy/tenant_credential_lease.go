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
	// A borrower says what it was answered, and nothing proves that it was the provider who answered: a network that refuses says 403
	// too. So a refusal keeps an account from the borrower's own chat, for loanRefusalTTL. Only a limit that names its end keeps the
	// account from the whole team, until then and for teamRefusalMax at most.
	loanRefusalTTL = 5 * time.Minute
	teamRefusalMax = 15 * time.Minute
	maxLoans       = 4096
	maxLoanBody    = 64 << 10
)

// loanBook has the loans that a borrower may still report on, and those with which its chat was refused.
type loanBook struct {
	mu    sync.Mutex
	loans map[string]loan
}

// loan is a login that another daemon has for a while, to send the turns of a chat with.
type loan struct {
	chat      loanChat
	account   accounts.Account
	poolModel string
	expiresAt time.Time    // or when the refusal ends
	refused   *loanRefusal // nil until it is reported
}

// loanChat is a chat of one borrower. The token tells apart two borrowers whose chats have one name.
type loanChat struct{ agent, session, token string }

// loanRefusal is what a chat was refused.
type loanRefusal struct {
	poolModel string // "" is every model
	login     bool   // and not the account with another login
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

	chat, poolModel := loanChat{input.AgentType, input.SessionID, input.SessionToken}, loanPoolModel(provider, input.Model)
	refused := b.refusedTo(chat, poolModel, filterAccountsForProvider(server.accountListContext(r.Context()), provider), time.Now())
	placement := server.openPlacement(input.AgentType, input.SessionID)
	account, err := server.accountToLend(r, provider, input, refused, placement)
	if err != nil {
		placement.end()
		if r.Context().Err() != nil {
			return
		}
		if server.Logger != nil {
			server.Logger.Warn("no login to lend", "provider", provider, "session", input.SessionID, "model", input.Model, "error", err)
		}
		if again := server.lendsAgainAt(r.Context(), provider, input, refused, err); !again.IsZero() {
			w.Header().Set("Retry-After", strconv.FormatInt(ceilSeconds(time.Until(again)), 10))
		}
		http.Error(w, "credential lease unavailable", http.StatusServiceUnavailable)
		return
	}
	issuedAt := time.Now().UTC()
	// A borrower that has a token asks for the loans of a chat's models side by side, and else one after the other.
	chat.token = cmp.Or(chat.token, "session_"+rand.Text())
	lent := loan{chat: chat, account: account, poolModel: poolModel, expiresAt: issuedAt.Add(loanTTL)}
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
		"sessionToken":         chat.token,
		"issuedAt":             issuedAt.Format(time.RFC3339Nano),
		"expiresAt":            lent.expiresAt.Format(time.RFC3339Nano),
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

// accountToLend is the account that a turn of the borrower's chat would get here if the refused ones were not there, with a login
// that works now. It is chosen as for a turn, and again while the renewal of a login, or what is heard during it, takes the chosen
// account out.
func (s Server) accountToLend(r *http.Request, provider accounts.Provider, input loanRequest, refused map[string]time.Time, placement *turnPlacement) (accounts.Account, error) {
	turn := r.Clone(r.Context())
	turn.Header, turn.Body, turn.URL.RawQuery = http.Header{}, http.NoBody, ""
	for header, value := range map[string]string{
		"X-Subrouter-Model": input.Model, "X-Subrouter-Account-ID": input.ForceAccountID, "X-Subrouter-User-Email": input.UserEmail,
	} {
		if value != "" {
			turn.Header.Set(header, value)
		}
	}
	poolModel, tried := loanPoolModel(provider, input.Model), map[string]struct{}{}
	for id := range refused {
		tried[id] = struct{}{}
	}
	options := accountSelectionOptions{
		allowFableAPIKeyPool: true,
		oauthOnly:            input.RequiredAuthMode == string(accounts.AuthModeOAuth),
		keysOnly:             input.RequiredAuthMode == string(accounts.AuthModeAPIKey),
		without:              tried,
		preferredAccountID:   input.PreferAccountID,
		placement:            placement,
		loan:                 true,
	}
	machine := borrowerAddress(r)
	turn.RemoteAddr = machine
	for {
		account, _, _, err := s.accountForSessionProviderWithOptions(provider, input.AgentType, input.SessionID, turn, options)
		if err != nil {
			if input.ForceAccountID != "" || options.keysOnly {
				return accounts.Account{}, err
			}
			// One whose refusal is over may still read as spent, for as long as its usage can not be read.
			again, ok := s.claimRecoveryProbeCandidate(r.Context(), provider, poolModel, tried)
			if !ok {
				return accounts.Account{}, err
			}
			if err := s.share(again, machine, true); err != nil {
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
			if _, out := s.outUntil(renewed, poolModel, time.Now()); !out && s.share(renewed, machine, true) == nil {
				return renewed, nil
			}
		}
	}
}

// borrowerAddress is where a borrower calls from, which is where the provider sees it. Where a web server on this machine brings
// the request, it is the last address that the web server names: a borrower can write only those before.
func borrowerAddress(r *http.Request) string {
	if named := r.Header.Values("X-Forwarded-For"); len(named) > 0 && isLoopbackRemote(r.RemoteAddr) {
		last := named[len(named)-1]
		return cmp.Or(strings.TrimSpace(last[strings.LastIndex(last, ",")+1:]), clientRemoteIP(r))
	}
	return clientRemoteIP(r)
}

// lendsAgainAt is when it is worth asking again after err: at once if a renewal only did not get through, else when the first of
// the accounts comes back. It is zero where no time brings one back.
func (s Server) lendsAgainAt(ctx context.Context, provider accounts.Provider, input loanRequest, refused map[string]time.Time, err error) (first time.Time) {
	now := time.Now()
	if errors.Is(err, errRefreshTransient) {
		return now.Add(2 * time.Second)
	}
	for _, account := range filterAccountsForProvider(s.accountListContext(ctx), provider) {
		if input.ForceAccountID != "" && !accountMatches(account, input.ForceAccountID) ||
			input.RequiredAuthMode != "" && string(account.AuthMode) != input.RequiredAuthMode {
			continue
		}
		until, _ := s.outUntil(account, loanPoolModel(provider, input.Model), now)
		if own := refused[account.ID]; own.After(until) {
			until = own
		}
		if until.After(now) && (first.IsZero() || until.Before(first)) {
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
		if !now.Before(other.expiresAt) || len(b.loans) >= maxLoans { // only its report is lost, or its refusal
			delete(b.loans, old)
		}
	}
	if b.loans == nil {
		b.loans = map[string]loan{}
	}
	b.loans[id] = lent
	return id
}

// refusedTo is which of these accounts a chat was refused with for poolModel, and until when it gets them no more.
func (b *loanBook) refusedTo(chat loanChat, poolModel string, all []accounts.Account, now time.Time) map[string]time.Time {
	refused := map[string]time.Time{}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, lent := range b.loans {
		if lent.refused == nil || lent.chat != chat || !now.Before(lent.expiresAt) || lent.refused.poolModel != "" && lent.refused.poolModel != poolModel {
			continue
		}
		for _, account := range all {
			if account.ID == lent.account.ID && schedulerAccountProvider(account.Provider) == schedulerAccountProvider(lent.account.Provider) &&
				(!lent.refused.login || account.Token == lent.account.Token) && lent.expiresAt.After(refused[account.ID]) {
				refused[account.ID] = lent.expiresAt
			}
		}
	}
	return refused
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
	defer b.mu.Unlock()
	lent, known := b.loans[id]
	if !known || lent.refused != nil || !now.Before(lent.expiresAt) {
		http.NotFound(w, r)
		return
	}
	refusal, ok := lent.refusalIn(report)
	if !ok {
		http.Error(w, "invalid credential lease report", http.StatusBadRequest)
		return
	}
	if refusal != nil {
		until := now.Add(loanRefusalTTL)
		named := time.UnixMilli(report.RetryAt)
		team := report.Outcome == broker.LeaseRateLimited && named.After(now)
		if team {
			if until = named; until.After(now.Add(teamRefusalMax)) {
				until = now.Add(teamRefusalMax)
			}
			server.keepOut(lent.account, refusal.poolModel, until)
		}
		lent.refused, lent.expiresAt = refusal, until
		b.loans[id] = lent
		if server.Logger != nil {
			server.Logger.Warn("a borrower was refused with an account", "account", lent.account.ID, "outcome", report.Outcome,
				"status", report.StatusCode, "pool", refusal.poolModel, "until", until.Format(time.RFC3339), "for_the_whole_team", team)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// refusalIn is what a report says that the loan was refused, nil for nothing.
func (l loan) refusalIn(report loanReport) (refusal *loanRefusal, ok bool) {
	claude := schedulerAccountProvider(l.account.Provider) == accounts.ProviderClaude
	switch report.Outcome {
	case broker.LeaseSuccess, broker.LeaseProviderError:
		return nil, true
	case broker.LeaseUnauthorized:
		return &loanRefusal{login: true}, true
	case broker.LeaseForbidden:
		if claude && l.account.AuthMode == accounts.AuthModeOAuth { // the organization has turned OAuth off
			return &loanRefusal{}, true
		}
		return &loanRefusal{poolModel: l.poolModel}, true
	case broker.LeaseRateLimited:
		if claude && report.Scope != broker.LeaseCooldownAccount {
			return &loanRefusal{poolModel: l.poolModel}, true
		}
		return &loanRefusal{}, true
	}
	return nil, false
}

// keepOut takes an account out on the word of a borrower. What this server was told itself stands if it lasts longer.
func (s Server) keepOut(account accounts.Account, poolModel string, until time.Time) {
	provider := schedulerAccountProvider(account.Provider)
	if held, _ := s.SchedulerRef.ExplicitBlockedUntilFor(provider, account.ID, poolModel, time.Now()); held.After(until) {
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

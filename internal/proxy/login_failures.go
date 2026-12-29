package proxy

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/oauthdevice"
	"github.com/discordwell/subrouter/selectacct"
)

// loginRefusal is why a login does not work, as it was last heard. Nobody else keeps that: the choice of an account, the
// sweeps, the renewal, the page, the needs and health all ask loginBook. It is about one login and not about its account,
// so a new sign-in ends it, whoever made it and in whichever process.
type loginRefusal struct {
	Login     string    `json:"credential_fingerprint"`
	FirstSeen time.Time `json:"first_seen"`
	// What the provider said. Entries of old builds have none of it, and were all of the kind "revoked".
	Kind         loginKind `json:"kind,omitempty"`
	Status       int       `json:"status,omitempty"`
	ErrorType    string    `json:"error_type,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	RequestID    string    `json:"request_id,omitempty"`
	Source       string    `json:"source,omitempty"`

	session, path string // the turn that heard it

	at    time.Time // when it was last heard
	cause error     // in the words of whoever said it
}

// loginKind is a way in which a login does not work.
type loginKind string

const (
	loginRevoked    loginKind = agentclaude.CredentialDeathRevoked            // the access token was refused, in words that are final
	loginForbidden  loginKind = agentclaude.CredentialDeathOrgOAuthDisallowed // the organization lets nobody in with a login
	loginNotRenewed loginKind = "renewal_refused"                             // the refresh token was refused, in words that are final
	loginDenied     loginKind = "refused"                                     // the access token was refused
	loginUseless    loginKind = "useless"                                     // what is stored cannot be renewed as it is
	loginOnHold     loginKind = "on_hold"                                     // the provider restricts the account
	loginUnreadable loginKind = "unreadable"                                  // this machine cannot read the login, or not save a new one
)

// loginProof is what shows that a login works after all. Each is also shown by those before it.
type loginProof int

const (
	byNothing loginProof = iota // only a new sign-in helps
	byTurn                      // a turn that the provider served
	byAnswer                    // or any other request that it took. A usage page reads well for a login whose turns are refused
	byLook                      // or a look at the login that found nothing to renew
)

// never is no time at which an account is tried again with the login it has. What lasts that long is on disk.
const never time.Duration = -1

var loginKinds = map[loginKind]struct {
	again time.Duration // after which the account is tried again
	spent bool          // the refresh token is not sent before that
	ends  loginProof
}{
	loginRevoked:    {never, false, byTurn},
	loginForbidden:  {never, false, byTurn},
	loginNotRenewed: {never, true, byNothing},
	loginDenied:     {credentialExhaustionTTL, false, byAnswer},
	loginUseless:    {credentialExhaustionTTL, true, byLook},
	loginOnHold:     {selectacct.DefaultExhaustedTTL, false, byLook},
	loginUnreadable: {selectacct.DefaultExhaustedTTL, false, byLook},
}

// until is when the account is tried again, zero for never.
func (l loginRefusal) until() time.Time {
	if again := loginKinds[l.Kind].again; again != never {
		return l.at.Add(again)
	}
	return time.Time{}
}

// rests reports that the login is not to be tried now.
func (l loginRefusal) rests(now time.Time) bool { return l.until().IsZero() || l.until().After(now) }

// loginRefusalOf is the verdict on a login in what a renewal, a probe or a usage read was told, and none where nobody judged
// it. Each provider's own words for a login that ended are read where its answers are.
func loginRefusalOf(said error) (refusal loginRefusal, verdict bool) {
	var probe *agentclaude.ProbeError
	var usage *accounts.UsageStatusError
	var earlier *accounts.CodexStoredRefreshFailureError
	refusal.cause = said
	switch {
	case said == nil, refreshFailureIsTransient(nil, said):
		return refusal, false
	case errors.As(said, &probe):
		kind := loginKind(agentclaude.ClassifyCredentialDeath(probe.StatusCode, probe.ErrorType, probe.Message))
		if kind == "" && probe.StatusCode == http.StatusUnauthorized {
			kind = loginDenied
		}
		return loginRefusal{Kind: kind, Status: probe.StatusCode, ErrorType: probe.ErrorType, ErrorMessage: probe.Message, RequestID: probe.RequestID, Source: "probe", cause: said}, kind != ""
	case errors.As(said, &usage) && usage.StatusCode == http.StatusUnauthorized:
		refusal.Kind = loginDenied
	case agentclaude.RefreshTokenRefused(said), errors.As(said, &earlier):
		refusal.Kind, refusal.Source, refusal.ErrorMessage = loginNotRenewed, "renewal", "invalid_grant"
		if strings.Contains(strings.ToLower(said.Error()), "refresh_token_reused") {
			refusal.ErrorMessage = "refresh_token_reused"
		}
	case isTerminalCredentialError(said):
		refusal.Kind = loginUseless
	case accountOnHold(said):
		refusal.Kind = loginOnHold
	default:
		refusal.Kind = loginUnreadable
		return refusal, refreshFailureCannotServe(said)
	}
	return refusal, true
}

// loginBook holds the refusals: those that last until a new sign-in in the list that Claude's credit state has always had on
// disk, where a build from before finds them, and the others in memory.
type loginBook struct {
	kept   *claudeCostStore
	older  func(accounts.Account) (string, bool) // the marks that a build from before 2026-12-29 left
	mu     sync.Mutex
	heard  map[string]loginRefusal
	served map[string]time.Time // when each Claude account last had a turn
}

// claudeLoginEvent is a line of claude-credential-deaths.jsonl: a Claude login that nothing but a new sign-in brings back, or an
// account that has turns again after that. LastOKAt is its last turn before, as far as this process knows.
type claudeLoginEvent struct {
	At           time.Time `json:"at"`
	Event        string    `json:"event"` // "dead" or "recovered"
	Account      string    `json:"account"`
	Kind         loginKind `json:"kind"`
	Status       int       `json:"status,omitempty"`
	ErrorType    string    `json:"error_type,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	RequestID    string    `json:"request_id,omitempty"`
	Source       string    `json:"source,omitempty"`
	FirstSeen    time.Time `json:"first_seen"`
	LastOKAt     time.Time `json:"last_ok_at,omitzero"`
	Session      string    `json:"session,omitempty"`
	Path         string    `json:"path,omitempty"`
}

const (
	claudeLoginHistory     = "claude-credential-deaths.jsonl"
	claudeLoginHistoryMost = 1 << 20
)

// ClaudeCredentialDeathsPath is that file as a page, the newest line first, with the logins that are over now: of ?account, and ?limit
// lines at most.
const ClaudeCredentialDeathsPath = "/_subrouter/claude-credential-deaths"

func (s Server) handleClaudeCredentialDeaths(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	only, most := strings.TrimSpace(r.URL.Query().Get("account")), 1000
	if raw := r.URL.Query().Get("limit"); raw != "" {
		asked, err := strconv.Atoi(raw)
		if err != nil || asked < 1 || asked > most {
			http.Error(w, "limit must be 1..1000", http.StatusBadRequest)
			return
		}
		most = asked
	}
	page := struct {
		Dead   []claudeLoginEvent `json:"dead"`
		Events []claudeLoginEvent `json:"events"`
	}{[]claudeLoginEvent{}, []claudeLoginEvent{}}
	book := s.logins()
	for _, account := range filterAccountsForProvider(s.accountListContext(r.Context()), accounts.ProviderClaude) {
		refusal, over := book.of(account)
		if !over || loginKinds[refusal.Kind].again != never || only != "" && only != account.ID {
			continue
		}
		page.Dead = append(page.Dead, claudeLoginEvent{refusal.FirstSeen, "dead", account.ID, refusal.Kind, refusal.Status, refusal.ErrorType, refusal.ErrorMessage,
			refusal.RequestID, refusal.Source, refusal.FirstSeen, book.lastTurn(account.ID), "", ""})
	}
	if book != nil && book.kept != nil && book.kept.path != "" {
		page.Events = readHistory[claudeLoginEvent](filepath.Join(filepath.Dir(book.kept.path), claudeLoginHistory))
		page.Events = slices.DeleteFunc(page.Events, func(e claudeLoginEvent) bool { return only != "" && only != e.Account })
		slices.Reverse(page.Events)
		page.Events = append([]claudeLoginEvent{}, page.Events[:min(most, len(page.Events))]...)
	}
	writeJSON(w, page)
}

// lastTurn is when the account was served last, as far as this process knows.
func (b *loginBook) lastTurn(account string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.served[account]
}

// remember writes down that a Claude login has ended for good, or that its account has turns again: at once, as the record itself is
// written, or the line could bring back the folder of a team that is deleted meanwhile.
func (b *loginBook) remember(event string, account accounts.Account, about loginRefusal) {
	if b.kept == nil || b.kept.path == "" || accountProviderOrCodex(account) != accounts.ProviderClaude || loginKinds[about.Kind].again != never {
		return
	}
	addToHistory(filepath.Join(filepath.Dir(b.kept.path), claudeLoginHistory), claudeLoginHistoryMost, claudeLoginEvent{time.Now().UTC(), event, account.ID,
		about.Kind, about.Status, about.ErrorType, about.ErrorMessage, about.RequestID, about.Source, about.FirstSeen, b.lastTurn(account.ID), about.session, about.path})
}

// hadTurn takes in a turn that a login which nobody refused had. What is still kept of the account's login before that is over, unless
// that is the one it has, and the turn was sent with an older one. loaded is the accounts with the logins that they have.
func (b *loginBook) hadTurn(account accounts.Account, loaded func() []accounts.Account) {
	if b == nil || account.ID == "" || accountProviderOrCodex(account) != accounts.ProviderClaude {
		return
	}
	b.mu.Lock()
	if b.served == nil {
		b.served = map[string]time.Time{}
	}
	b.served[account.ID] = time.Now().UTC()
	b.mu.Unlock()
	before, ended := b.kept.refusals()[account.ID]
	if !ended || slices.ContainsFunc(loaded(), func(has accounts.Account) bool {
		return loginAccount(has) == account.ID && loginFingerprint(has.CredentialIdentity()) == before.Login
	}) {
		return
	}
	go func() { // the turn does not wait for the disk
		gone := false
		if b.kept.mutate(func(file *claudeCostStateFile, _ time.Time) {
			if gone = file.Revoked[account.ID].Login == before.Login; gone {
				delete(file.Revoked, account.ID)
			}
		}) == nil && gone {
			b.remember("recovered", account, loginRefusal{Kind: cmp.Or(before.Kind, loginRevoked), FirstSeen: before.FirstSeen, Source: "proxy"})
		}
	}()
}

func loginAccount(account accounts.Account) string {
	provider := schedulerAccountProvider(accountProviderOrCodex(account))
	if provider == accounts.ProviderClaude {
		return account.ID
	}
	return string(provider) + "/" + account.ID
}

// find is the refusal of the login that account has, among those on disk and those in memory.
func (b *loginBook) find(kept map[string]loginRefusal, account accounts.Account) (loginRefusal, bool) {
	name, login := loginAccount(account), loginFingerprint(account.CredentialIdentity())
	if refusal, ok := kept[name]; ok && refusal.Login == login {
		if _, known := loginKinds[refusal.Kind]; !known {
			refusal.Kind = loginRevoked
		}
		if refusal.at = refusal.FirstSeen; refusal.Kind == loginNotRenewed {
			refusal.cause = errors.New(refusal.ErrorMessage)
		}
		return refusal, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	refusal, ok := b.heard[name+"\x00"+login]
	return refusal, ok
}

// passing is the provider's own refusal of the login that account has, while it is one that is tried again after a while. Those
// that last are on disk, and what this machine could not read or renew the next worker tries at once.
func (b *loginBook) passing(account accounts.Account) (loginRefusal, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	refusal, ok := b.heard[loginAccount(account)+"\x00"+loginFingerprint(account.CredentialIdentity())]
	return refusal, ok && refusal.cause != nil && (refusal.Kind == loginDenied || refusal.Kind == loginOnHold)
}

// goOnFrom takes over such a refusal from the last worker.
func (b *loginBook) goOnFrom(account accounts.Account, refusal loginRefusal) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.heard == nil {
		b.heard = map[string]loginRefusal{}
	}
	b.heard[loginAccount(account)+"\x00"+loginFingerprint(account.CredentialIdentity())] = refusal
}

// of is the refusal that stands against the login that account has.
func (b *loginBook) of(account accounts.Account) (loginRefusal, bool) {
	if b == nil || account.ID == "" {
		return loginRefusal{}, false
	}
	refusal, refused := b.find(b.kept.refusals(), account)
	if !refused && b.older != nil {
		if words, marked := b.older(account); marked {
			b.refuse(account, loginRefusal{Kind: loginNotRenewed, Source: "renewal", ErrorMessage: words, cause: errors.New(words)})
			return b.find(b.kept.refusals(), account)
		}
	}
	return refusal, refused
}

// refuse writes a refusal down. One that takes more to end stands, and so does one that keeps the refresh token from being sent.
func (b *loginBook) refuse(account accounts.Account, refusal loginRefusal) {
	if b == nil || account.ID == "" {
		return
	}
	name, now := loginAccount(account), time.Now().UTC()
	refusal.Login, refusal.at, refusal.FirstSeen = loginFingerprint(account.CredentialIdentity()), now, now
	kind := loginKinds[refusal.Kind]
	lasts := kind.again == never
	before, stood := b.find(b.kept.refusals(), account)
	if old := loginKinds[before.Kind]; stood && before.rests(now) && (old.ends < kind.ends || old.spent && !kind.spent && !lasts || lasts && before.Kind == refusal.Kind) {
		return
	}
	if stood {
		refusal.FirstSeen = before.FirstSeen
	}
	if !lasts || b.kept == nil || b.kept.mutate(func(file *claudeCostStateFile, _ time.Time) {
		if now := file.Revoked[name]; now.Login != refusal.Login || now.Kind != loginNotRenewed {
			file.Revoked[name] = refusal
		}
	}) != nil {
		b.mu.Lock()
		if b.heard == nil {
			b.heard = map[string]loginRefusal{}
		}
		b.heard[name+"\x00"+refusal.Login] = refusal
		b.mu.Unlock()
	}
	if !stood || before.Kind != refusal.Kind {
		slog.Warn("a login does not work", "provider", accountProviderOrCodex(account), "account", account.ID, "kind", refusal.Kind, "status", refusal.Status,
			"error_type", refusal.ErrorType, "said", refusal.ErrorMessage, "request_id", refusal.RequestID, "source", refusal.Source)
		if !stood || loginKinds[before.Kind].again != never {
			b.remember("dead", account, refusal)
		}
	}
}

// works ends a refusal by proof of a request that was sent after it, at asked.
func (b *loginBook) works(account accounts.Account, asked time.Time, proof loginProof) {
	if b == nil {
		return
	}
	refusal, refused := b.find(b.kept.refusals(), account)
	if !refused || !asked.After(refusal.at) || loginKinds[refusal.Kind].ends < proof {
		return
	}
	name := loginAccount(account)
	b.mu.Lock()
	delete(b.heard, name+"\x00"+refusal.Login)
	b.mu.Unlock()
	if b.kept.refusals()[name].Login == refusal.Login {
		_ = b.kept.mutate(func(file *claudeCostStateFile, _ time.Time) {
			if file.Revoked[name].Login == refusal.Login {
				delete(file.Revoked, name)
			}
		})
	}
	b.remember("recovered", account, loginRefusal{Kind: refusal.Kind, FirstSeen: refusal.FirstSeen, Source: refusal.Source})
	slog.Info("a login works again", "provider", accountProviderOrCodex(account), "account", account.ID, "kind", refusal.Kind, "since", refusal.FirstSeen.Format(time.RFC3339))
}

// out is until when each loaded account stays out of the choice for its login, by the scheduler's key (AskLoginsOut).
func (b *loginBook) out(loaded func() []accounts.Account, now time.Time) map[string]time.Time {
	kept := b.kept.refusals()
	b.mu.Lock()
	none := len(kept)+len(b.heard) == 0
	b.mu.Unlock()
	if none {
		return nil
	}
	out := map[string]time.Time{}
	for _, account := range loaded() {
		if refusal, refused := b.find(kept, account); refused && refusal.rests(now) {
			out[selectacct.ScoreKey(schedulerAccountProvider(accountProviderOrCodex(account)), account.ID)] = refusal.until()
		}
	}
	return out
}

// logins is this machine's book, one for every Server over the same accounts.
func (r *AccountRef) logins() *loginBook {
	if r == nil {
		return nil
	}
	if r.loginBook.Load() == nil {
		r.loginBook.CompareAndSwap(nil, &loginBook{kept: r.claudeCostStore(), older: r.olderClaudeMark})
	}
	return r.loginBook.Load()
}

func (s Server) logins() *loginBook {
	if s.AccountRef != nil {
		return s.AccountRef.logins()
	}
	return s.ownLogins
}

// terminalCredFailure is why the refresh token of an account is not to be sent: the provider refused it for good, or what is
// stored was no use a while ago. A refresh token is good once, so it is asked before each renewal.
func (r *AccountRef) terminalCredFailure(account accounts.Account) (error, bool) {
	refusal, refused := r.logins().of(account)
	if !refused || !loginKinds[refusal.Kind].spent || !refusal.rests(time.Now()) {
		return nil, false
	}
	return refusal.cause, true
}

// noteCredResult takes in how a renewal of the login in account ended, nil where it worked or was not due. A Claude login that
// was refused is the one in the store, which may be newer than the one in memory.
func (r *AccountRef) noteCredResult(account accounts.Account, err error) {
	if err == nil {
		r.logins().works(account, time.Now(), byLook)
	} else if refusal, verdict := loginRefusalOf(err); verdict {
		if refusal.Kind == loginNotRenewed && goesOnServing(account) {
			refusal.Kind = loginUseless // a forced renewal: the account is tried again while the access token lasts
		}
		if current := r.credentialSnapshot(account.Provider, account.ID); current.Token != "" {
			r.adoptReplacedClaudeCredential(current)
		}
		r.logins().refuse(account, refusal)
	}
}

// replacedLogin reports that an account has another login by now than the one that was refused, so that the refusal says nothing
// about it: this daemon renewed it meanwhile, or Claude Code did beside it.
func (r *AccountRef) replacedLogin(refused accounts.Account) bool {
	if r == nil {
		return false
	}
	current := r.credentialSnapshot(refused.Provider, refused.ID)
	return current.Token != "" && (current.CredentialIdentity() != refused.CredentialIdentity() || r.adoptReplacedClaudeCredential(current))
}

// loaded is this server's own accounts as they are now.
func (s Server) loaded() []accounts.Account {
	if s.AccountRef != nil {
		return s.AccountRef.All()
	}
	return s.Accounts
}

// refuseLogin takes in the refusal of a request. Where nobody noted which login the request had, it is the account's own.
func (s Server) refuseLogin(account accounts.Account, refusal loginRefusal) {
	if account.CredentialIdentity() == "" {
		for _, loaded := range s.loaded() {
			if loaded.ID == account.ID && sameCredentialProvider(loaded.Provider, account.Provider) {
				account = loaded
			}
		}
	}
	if !s.AccountRef.replacedLogin(account) {
		s.logins().refuse(account, refusal)
	}
}

// turnServed takes in a turn that was answered with 200 for a request sent at asked. A stream can begin so and then refuse the turn,
// and a pinned turn has nobody who looked: where a refusal stands, the first event says whether the login works.
func (s Server) turnServed(account accounts.Account, asked time.Time, path string, response *http.Response) {
	s.Traffic.count(countServed, accountProviderOrCodex(account), account.ID, "")
	book := s.logins()
	if _, refused := book.of(account); !refused {
		book.hadTurn(account, s.loaded)
	} else if !(claudeMessagesPath(path) && claudeStreamRefusal(response) != "") {
		book.works(account, asked, byTurn)
	}
}

// restingLogin is the account as a sweep may ask the provider with it, or why it may not: its login is refused for good, or was
// a while ago and is not sent again. Another process may have given it another login since, which the store then holds.
func (r *AccountRef) restingLogin(ctx context.Context, account accounts.Account) (accounts.Account, loginRefusal, bool) {
	rests := func(account accounts.Account) (loginRefusal, bool) {
		refusal, refused := r.logins().of(account)
		return refusal, refused && (refusal.until().IsZero() || loginKinds[refusal.Kind].spent && refusal.rests(time.Now()))
	}
	refusal, resting := rests(account)
	if resting {
		if stored, ok := r.storedClaudeCredential(ctx, account); ok {
			if _, resting := rests(stored); !resting {
				return stored, loginRefusal{}, false
			}
		}
	}
	return account, refusal, resting
}

// hearLogin takes in what a probe or a usage read was told about a login. said is nil when the provider took it for a request
// sent at asked.
func (r *AccountRef) hearLogin(account accounts.Account, said error, asked time.Time) {
	if said == nil {
		r.logins().works(account, asked, byAnswer)
	} else if refusal, verdict := loginRefusalOf(said); verdict && !r.replacedLogin(account) {
		r.logins().refuse(account, refusal)
	}
}

// refreshReachedNoVerdict is sweepCut for the sweep's token refresh: the
// sweep's own clock or a silent credential store (sweepCut), and also every
// refresh the request path already calls a blip -- the token endpoint's
// 429/5xx, a dial, DNS or reset error (refreshFailureIsTransient). The proxy
// keeps a session on its account for exactly these (errRefreshTransient), and
// the published row must say the same thing a peer's hold hears: nobody got
// an answer, so sweep_cut and auth_checked:false, never auth_valid:false.
//
// It used to publish only the first two as a cut. A blip on a row with a
// last-good reading was papered over by the backfill below, but a row with
// none -- the first 15 minutes after every restart, i.e. every deploy, a
// newly added account, or a row whose usage reads have failed for 15 minutes
// -- went out as a checked, invalid credential. The deciding daemon reads that
// as a dead login: it stops placing there (fair) and ENDS every warm hold on
// the account as a forced switch (not fair: owner rule P8 lists "a refresh
// with no verdict" as transient). PATCHES §31, R3 fix 1.
//
// Kept apart from sweepCut on purpose: sweepCut also judges the USAGE fetch,
// whose credential already refreshed, and a network blip there is a stale
// reading of a live account, not an unchecked one.
func refreshReachedNoVerdict(err error) bool {
	return sweepCut(err) || refreshFailureIsTransient(nil, err)
}

// authLikeUsageError reports an error text that says a login was refused. A
// status counts as a word of its own: a broken connection names its port, and
// 54031 is no 403.
func authLikeUsageError(message string) bool {
	return saysRefused.MatchString(message)
}

var (
	saysRefused   = regexp.MustCompile(`(?i)(^|[\s(:"'])40[13]\b|unauthorized|forbidden|invalid_grant|no access token|no usable credential`)
	saysThrottled = regexp.MustCompile(`(?i)(^|[\s(:"'])429\b|too many requests`)
)

// isTerminalCredentialError reports whether an account refresh failed because
// its credential is dead and re-auth is required (so the account should be
// dropped from selection), as opposed to a transient or context failure.
// errRefreshTransient marks a refresh that reached no verdict on the account.
// The handler serves such a turn once from elsewhere WITHOUT moving the
// session, and a peer answers it with a marked 502 rather than the 503 that
// reads as "my pool is spent" -- see remotePoolTransientHeader.
var errRefreshTransient = errors.New("account token refresh did not complete")

// claudeRefreshStatus pulls the HTTP status out of the Claude store's
// "Claude OAuth refresh failed: <status> ..." error.
var claudeRefreshStatus = regexp.MustCompile(`OAuth refresh failed: (\d{3})\b`)

// refreshFailureIsTransient reports a refresh failure that is about the
// request or the token endpoint, not the account: the client went away, a
// deadline passed, the network failed before the endpoint answered, or the
// endpoint itself was rate limited or erroring (429/5xx). None of these is
// evidence the account cannot serve, so none may mark it or move a session.
func refreshFailureIsTransient(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if m := claudeRefreshStatus.FindStringSubmatch(err.Error()); m != nil {
		if code, convErr := strconv.Atoi(m[1]); convErr == nil && (code == http.StatusTooManyRequests || code >= 500) {
			return true
		}
	}
	var codexRefresh *accounts.CodexAuthRefreshError
	if errors.As(err, &codexRefresh) && (codexRefresh.StatusCode == http.StatusTooManyRequests || codexRefresh.StatusCode >= 500) {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// The local credential store did not answer: `security` killed on its own
	// 5 s clock while this request's is still running, a fork that failed
	// under load, a credentials file that would not read. The account was
	// never looked at (agentclaude.ErrCredentialUnchecked).
	if errors.Is(err, agentclaude.ErrCredentialUnchecked) {
		return true
	}
	// url.Error wraps only failures that happened before an HTTP response
	// existed; a token endpoint that ANSWERED (400/401 and the like) comes back
	// as a parsed refresh error instead.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

// refreshFailureCannotServe is the failover gate for a refresh that reached a
// verdict: upstream's terminal credential allowlist, plus the two local
// "nothing to refresh" states -- the profile is gone, or it holds no access
// token. Neither is on upstream's list, and the fork measured 1,382 of them in
// one fortnight (2026-09-10..24, PATCHES section 20): a session waiting on one
// is stranded, because like invalid_grant only a re-add revives the account.
// They are kept out of isTerminalCredentialError on purpose, so the credential
// failure cache and the long credential hold do not change for them.
func refreshFailureCannotServe(err error) bool {
	if err == nil {
		return false
	}
	if isTerminalCredentialError(err) {
		return true
	}
	// The local credential store refused, or has not answered for longer than
	// a transient may last: the account cannot serve until someone fixes the
	// store, and a session waiting on it would 502 every turn.
	if errors.Is(err, agentclaude.ErrCredentialUnavailable) || unavailableHere(err) {
		return true
	}
	// Anthropic put the account on hold (account_on_hold, a 403 from the
	// token endpoint): no refresh, retry or re-login lifts it. It is off
	// isTerminalCredentialError on purpose (PATCHES §29.2), so it keeps the
	// short mark and not the credential failure cache; but it is a verdict,
	// and without it here an unpinned request surfaced the refusal unmarked,
	// the turn ended in a 503, and the next pick could land on the account
	// again (PATCHES §35). A pin still gets §29.2's final 403.
	if accountOnHold(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "has no access token") ||
		(strings.Contains(msg, `profile "`) && strings.Contains(msg, `" not found`))
}

// unavailableHere is a login whose file cannot be read, or could not take a
// new one. The provider has said nothing about it.
func unavailableHere(err error) bool {
	return errors.Is(err, accounts.ErrCredentialUnavailable) || errors.Is(err, fsutil.ErrNoRoom)
}

func isTerminalCredentialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || unavailableHere(err) {
		return false
	}
	var storedCodexFailure *accounts.CodexStoredRefreshFailureError
	if errors.As(err, &storedCodexFailure) {
		return true
	}
	var unisolatedCredential *accounts.CodexUnisolatedCredentialError
	if errors.As(err, &unisolatedCredential) || errors.As(err, new(*accounts.CodexForeignHostClaimError)) {
		return true
	}
	var codexRefreshFailure *accounts.CodexAuthRefreshError
	if errors.As(err, &codexRefreshFailure) {
		return codexRefreshFailure.StatusCode == http.StatusUnauthorized ||
			codexRefreshFailure.ProviderCode == "refresh_token_reused" ||
			codexRefreshFailure.ProviderCode == "invalid_grant"
	}
	if oauthdevice.Unauthorized(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, terminal := range []string{
		"invalid_grant",
		"refresh_token_reused",
		"reauth required",
		"refresh token not found",
		"no refresh token",
		"has no refresh token",
		"no usable credential",
		// A stored credential that will not decode cannot be refreshed, so it
		// needs re-auth exactly like a rejected refresh token does. Treating it
		// as transient would retry the same unparseable blob forever instead of
		// failing over to an account that still works.
		"unreadable credential",
		"kimi credential for",
		"grok subscription credential was not found",
		"invalid_client",
		"unauthorized_client",
	} {
		if strings.Contains(msg, terminal) {
			return true
		}
	}
	return false
}

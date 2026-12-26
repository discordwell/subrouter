package claude

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/storepath"
)

const (
	usageURL        = "https://api.anthropic.com/api/oauth/usage"
	oauthBetaHeader = "oauth-2025-04-20"
	// usageReadQuery opts every usage read into the saved-reset block
	// (cedar_ember) at no extra request. skip_spend=1 is deliberately not
	// sent: the sweep reads spend (balance, auto-reload) from this answer.
	usageReadQuery = "?cedar_ember=1"
)

// messagesURL is a var so probe tests can point it at a local server.
var messagesURL = "https://api.anthropic.com/v1/messages"

const (
	FableModel        = "claude-fable-5"
	primaryUsageModel = "claude-sonnet-5"
	FableWindowName   = "oauth-apps-weekly"
	// Quota-pool family keys stamped on Claude usage windows and matched
	// against canonicalized request models ("claude-opus-4-8[1m]" and
	// "claude-opus-4-8" both belong to the opus pool).
	FableFeature  = "claude-fable"
	OpusFeature   = "claude-opus"
	SonnetFeature = "claude-sonnet"
	// OtherFeature is the pool of every Claude model outside those three
	// families (Haiku today). Anthropic meters it on the account-wide windows
	// but admits it where the families are refused: with the week read as
	// spent, it answered Haiku "allowed_warning" at 7d utilization 0.99 and
	// Opus and Sonnet 429 (PATCHES §130).
	OtherFeature = "claude-other"
)

var oauthTokenURL = "https://platform.claude.com/v1/oauth/token"

const oauthClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"

var reservedNames = map[string]bool{
	"add": true, "login": true, "list": true, "ls": true, "switch": true,
	"use": true, "remove": true, "rm": true, "env": true, "status": true,
	"run": true, "help": true,
	// The house grammar (cmd/subrouter/sr_grammar.go) reads a scope word and a
	// provider word in the two positions before the account name, so a profile
	// answering to one of them would make `sr shove remote claude` ambiguous
	// between "the account named remote" and "the default server". Reserving
	// them here is the cheap half of that guarantee; the parser's positional
	// rules are the other half. Existing profiles are unaffected -- this gate
	// runs on creation and rename only.
	"local": true, "remote": true,
	"claude": true, "anthropic": true,
	"codex": true, "openai": true, "chatgpt": true,
	"shove": true, "rename": true,
	// `sr claude reset <account>` is a verb (PATCHES §46).
	"reset": true,
}

type Store struct {
	Dir string
	// SharedStateDir is the user's ordinary Claude Code state directory.
	// Local credential profiles link high-growth history directories here so
	// Subrouter does not duplicate trajectories once per profile. Server-side
	// stores leave it empty because they never launch Claude Code.
	SharedStateDir string
	// syncDirectoryForTest injects registry directory-sync failures. Production
	// stores leave it nil (fsutil.SyncDir).
	syncDirectoryForTest func(string) error
}

type Profile struct {
	Name      string `json:"name"`
	CreatedAt string `json:"createdAt"`
	LastUsed  string `json:"lastUsed,omitempty"`
	Dir       string `json:"dir"`
	// MovingTo names the server a move is sending this profile to. The move
	// marks the profile before its credential leaves and removes the profile
	// once the server holds it, so a move cut short anywhere leaves the mark.
	// A marked profile is never refreshed and never served here: the server may
	// already hold the chain and refresh it, and a refresh token is refreshed
	// in one place only. A new credential installed into the profile (an
	// import, a login) clears the mark. ops/PATCHES.md §123.
	MovingTo    string `json:"movingTo,omitempty"`
	MovingSince string `json:"movingSince,omitempty"`
	// MovingPlace is the address and pin that it was sent to. Another machine
	// under the server's name knows nothing of this login.
	MovingPlace string `json:"movingPlace,omitempty"`
	// Supersedes names the servers whose login of this name is older than the
	// one here, whatever their end dates say or leave out: they held it when
	// this one was signed in, or were sent this one before it was replaced
	// here. ops/PATCHES.md §162.
	Supersedes []string `json:"supersedes,omitempty"`
}

// ErrProfileMoving is a refresh, or a new name, refused because the profile is
// marked as moving to a server (Profile.MovingTo).
var ErrProfileMoving = errors.New("Claude profile is moving to a server")

// MarkProfileMoving marks a profile as moving to server, which is at place
// ("" where that is not known). Its caller holds the
// profile's refresh lock, so no refresh is in flight when the mark lands, and
// every later refresh reads the mark under that lock and is refused.
func (s Store) MarkProfileMoving(name, server, place string) error {
	return s.setProfileMoving(name, server, place)
}

// ClearProfileMoving takes the mark off, so the profile serves and refreshes
// here again. Only a caller that knows the server does not hold the chain may.
func (s Store) ClearProfileMoving(name string) error {
	return s.setProfileMoving(name, "", "")
}

func (s Store) setProfileMoving(name, server, place string) error {
	return s.updateProfile("mark profile moving", name, func(profile *Profile) bool {
		if profile.MovingTo == server {
			return false
		}
		profile.MovingTo, profile.MovingSince, profile.MovingPlace = server, "", place
		if server != "" {
			profile.MovingSince = time.Now().UTC().Format(time.RFC3339)
		}
		return true
	})
}

// MarkProfileSupersedes records servers in the profile's Supersedes.
func (s Store) MarkProfileSupersedes(name string, servers ...string) error {
	return s.updateProfile("mark profile superseding", name, func(profile *Profile) bool {
		known := len(profile.Supersedes)
		for _, server := range servers {
			if !slices.Contains(profile.Supersedes, server) {
				profile.Supersedes = append(profile.Supersedes, server)
			}
		}
		return len(profile.Supersedes) > known
	})
}

// updateProfile writes the registry when change reports that it changed the
// profile.
func (s Store) updateProfile(operation, name string, change func(*Profile) bool) error {
	lock, err := s.lockList(context.Background())
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := s.readProfilesStrict()
	if err != nil {
		return err
	}
	profile, ok := data.Profiles[name]
	if !ok {
		return fmt.Errorf("no Claude profile named %q", name)
	}
	if !change(&profile) {
		return nil
	}
	data.Profiles[name] = profile
	return reportCommittedProfileRegistryWrite(operation, s.writeProfiles(data))
}

type profilesFile struct {
	Active   string             `json:"active,omitempty"`
	Profiles map[string]Profile `json:"profiles"`
}

type AuthStatus struct {
	LoggedIn         bool   `json:"loggedIn"`
	AuthMethod       string `json:"authMethod,omitempty"`
	APIProvider      string `json:"apiProvider,omitempty"`
	Email            string `json:"email,omitempty"`
	OrgID            string `json:"orgId,omitempty"`
	OrgName          string `json:"orgName,omitempty"`
	SubscriptionType string `json:"subscriptionType,omitempty"`
}

type CredentialInfo struct {
	AccessToken      string `json:"accessToken,omitempty"`
	RefreshToken     string `json:"refreshToken,omitempty"`
	SubscriptionType string `json:"subscriptionType,omitempty"`
	RateLimitTier    string `json:"rateLimitTier,omitempty"`
	ExpiresAt        int64  `json:"expiresAt,omitempty"`
	// RefreshTokenExpiresAt is when the login itself ends, whatever refreshes
	// happen before. Claude Code writes it at the browser sign-in.
	RefreshTokenExpiresAt int64 `json:"refreshTokenExpiresAt,omitempty"`
	// Scopes mirrors Claude Code's own credential file. Claude Code treats a
	// refresh-less credential as logged in only when scopes are present, so a
	// setup-token profile must carry them for `sr claude run` to launch.
	Scopes []string `json:"scopes,omitempty"`

	// What else the file holds: Claude Code's other fields of the login, and
	// what it keeps beside it, such as its sign-ins to MCP servers.
	more, beside map[string]json.RawMessage
}

// ErrProfileRegistryWriteCommitted means the registry rename is already
// visible but syncing its containing directory failed, so callers must not
// roll the visible mutation back as though the write never happened.
var ErrProfileRegistryWriteCommitted = errors.New("Claude profile registry write committed with uncertain durability")

type profileRegistryWriteCommittedError struct{ cause error }

func (e *profileRegistryWriteCommittedError) Error() string {
	return fmt.Sprintf("%v: %v", ErrProfileRegistryWriteCommitted, e.cause)
}

func (e *profileRegistryWriteCommittedError) Unwrap() []error {
	return []error{ErrProfileRegistryWriteCommitted, e.cause}
}

func profileRegistryWriteCommitted(err error) bool {
	return errors.Is(err, ErrProfileRegistryWriteCommitted)
}

func reportCommittedProfileRegistryWrite(operation string, err error) error {
	if !profileRegistryWriteCommitted(err) {
		return err
	}
	slog.Warn("Claude profile registry mutation is visible but directory durability is uncertain", "operation", operation, "error", err)
	return err
}

// PlanType returns the subscription label explicitly carried by a Claude
// credential. It never guesses a plan from token contents or observed usage.
//
// A Max plan carries its usage multiple when the credential's rateLimitTier
// names one: "default_claude_max_20x" is "max 20x", so the status table can
// tell the $100 plan from the $200 one (PATCHES §113). The owner, 2026-11-28:
// "It should indicate when it says Pro: basically is it the $20 plan, the
// $100 plan, or the max plan? Can we do the same for Claude because right now
// it just says tier 1 plan and it's really just kind of useless?" A tier that
// names no multiple leaves the plan "max".
func (credential *CredentialInfo) PlanType() string {
	if credential == nil {
		return "unknown"
	}
	plan := strings.TrimSpace(credential.SubscriptionType)
	if plan == "" {
		plan = strings.TrimSpace(credential.RateLimitTier)
	}
	if plan == "" {
		return "unknown"
	}
	for _, part := range planWords(plan) {
		switch part {
		case "max":
			return "max" + maxPlanMultiple(credential.RateLimitTier)
		case "pro", "free":
			return part
		}
	}
	if len(plan) > 32 || strings.IndexFunc(plan, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '_' || r == '.' || r == '+')
	}) >= 0 {
		return "unknown"
	}
	return plan
}

// planWords splits a credential's plan field into its lower-case words:
// "default_claude_max_20x" is default, claude, max, 20x.
func planWords(value string) []string {
	return strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// maxPlanMultiple is " 20x" for a rateLimitTier that names a Max plan's usage
// multiple right after "max", and "" for any other tier.
func maxPlanMultiple(tier string) string {
	words := planWords(tier)
	for i := 0; i+1 < len(words); i++ {
		multiple := words[i+1]
		if words[i] == "max" && len(multiple) > 1 && strings.HasSuffix(multiple, "x") &&
			strings.IndexFunc(strings.TrimSuffix(multiple, "x"), func(r rune) bool { return r < '0' || r > '9' }) < 0 {
			return " " + multiple
		}
	}
	return ""
}

type RateLimit struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

type ExtraUsage struct {
	IsEnabled    bool     `json:"is_enabled"`
	MonthlyLimit *float64 `json:"monthly_limit"`
	UsedCredits  *float64 `json:"used_credits"`
	Utilization  *float64 `json:"utilization"`
	// DisabledReason is Anthropic's machine reason when IsEnabled is false,
	// e.g. "out_of_credits".
	DisabledReason string `json:"disabled_reason,omitempty"`
}

// Spend carries the paid-usage spend block. Balance and AutoReload are kept
// as raw messages because Anthropic has only been observed returning null for
// them; the helpers below decode the documented shapes best-effort so an
// unexpected object cannot fail the whole usage fetch.
type Spend struct {
	Balance    json.RawMessage `json:"balance"`
	AutoReload json.RawMessage `json:"auto_reload"`
}

// BalanceCents extracts the prepaid credit balance in cents from shapes like
// {"amount_minor": 123, "currency": "USD", "exponent": 2}.
func (s *Spend) BalanceCents() (*float64, bool) {
	if s == nil || len(s.Balance) == 0 || string(s.Balance) == "null" {
		return nil, false
	}
	var money struct {
		AmountMinor *float64 `json:"amount_minor"`
	}
	if err := json.Unmarshal(s.Balance, &money); err != nil || money.AmountMinor == nil {
		return nil, false
	}
	return money.AmountMinor, true
}

// AutoReloadEnabled decodes auto_reload as either a bool or an
// {"enabled": bool} object.
func (s *Spend) AutoReloadEnabled() (*bool, bool) {
	if s == nil || len(s.AutoReload) == 0 {
		return nil, false
	}
	if string(s.AutoReload) == "null" {
		off := false
		return &off, true
	}
	var toggle bool
	if err := json.Unmarshal(s.AutoReload, &toggle); err == nil {
		return &toggle, true
	}
	var obj struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(s.AutoReload, &obj); err == nil && obj.Enabled != nil {
		return obj.Enabled, true
	}
	return nil, false
}

type UsageResponse struct {
	FiveHour          *RateLimit  `json:"five_hour"`
	SevenDay          *RateLimit  `json:"seven_day"`
	SevenDayOpus      *RateLimit  `json:"seven_day_opus"`
	SevenDaySonnet    *RateLimit  `json:"seven_day_sonnet"`
	SevenDayOAuthApps *RateLimit  `json:"seven_day_oauth_apps"`
	ExtraUsage        *ExtraUsage `json:"extra_usage"`
	Spend             *Spend      `json:"spend"`
	// Limits is the server's own list of meters. Claude Code shows each
	// weekly_scoped row as "Current week (<model>)"; the Fable limit is one.
	Limits UsageLimits `json:"limits,omitempty"`
	// CedarEmber is the saved usage-limit reset block, answered only when
	// the read opts in with ?cedar_ember=1 (PATCHES §46). Kept raw and
	// decoded on its own (ResetStatus), so a drifted block can never fail
	// the usage read that routing depends on.
	CedarEmber json.RawMessage `json:"cedar_ember,omitempty"`
}

// UsageLimit is one limits[] row, in Claude Code's shape: Percent is used
// percent 0-100 like RateLimit.Utilization, ResetsAt an ISO 8601 time or
// null.
type UsageLimit struct {
	Kind     string           `json:"kind"`
	Group    string           `json:"group,omitempty"`
	Percent  *float64         `json:"percent"`
	ResetsAt string           `json:"resets_at,omitempty"`
	Severity string           `json:"severity,omitempty"`
	IsActive bool             `json:"is_active"`
	Scope    *UsageLimitScope `json:"scope,omitempty"`
}

// UsageLimitScope names what a limits[] row meters.
type UsageLimitScope struct {
	Model   *UsageLimitScopeName `json:"model,omitempty"`
	Surface *UsageLimitScopeName `json:"surface,omitempty"`
}

// UsageLimitScopeName is the server's label for a scope, e.g. "Fable".
type UsageLimitScopeName struct {
	DisplayName string `json:"display_name"`
}

// UsageLimits decodes row by row: a row that does not decode is dropped and
// a list that is not a list reads as none, so drift in one meter can never
// fail the usage read that routing depends on.
type UsageLimits []UsageLimit

func (l *UsageLimits) UnmarshalJSON(data []byte) error {
	*l = nil
	var rows []json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil
	}
	for _, raw := range rows {
		var row UsageLimit
		if err := json.Unmarshal(raw, &row); err == nil {
			*l = append(*l, row)
		}
	}
	return nil
}

// FableLimit is the Fable weekly meter: the limits[] Fable row when the
// answer has one, else seven_day_oauth_apps. Claude Code never reads
// seven_day_oauth_apps, and its reset vocabulary names it as a limit apart
// from the Fable one (seven_day_overage_included).
func (u *UsageResponse) FableLimit() *RateLimit {
	if row := u.FableLimitRow(); row != nil {
		return row
	}
	if u == nil {
		return nil
	}
	return u.SevenDayOAuthApps
}

// FableLimitRow is the limits[] Fable row as a RateLimit, or nil: a
// weekly_scoped row whose model is named Fable-something, as Claude Code
// classifies rows by kind and model name. Of several, the most used one,
// since every Fable model spends the one pool.
func (u *UsageResponse) FableLimitRow() *RateLimit {
	if u == nil {
		return nil
	}
	var best *UsageLimit
	for i := range u.Limits {
		row := &u.Limits[i]
		if row.Kind != "weekly_scoped" || row.Percent == nil || row.Scope == nil || row.Scope.Model == nil {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(row.Scope.Model.DisplayName)), "fable") {
			continue
		}
		if best == nil || *row.Percent > *best.Percent {
			best = row
		}
	}
	if best == nil {
		return nil
	}
	percent := *best.Percent
	return &RateLimit{Utilization: &percent, ResetsAt: best.ResetsAt}
}

// ExtraUsageInfoFromUsage maps the OAuth usage response onto the shared
// status/routing metadata. Routing stays fail-closed inside Remaining; the
// prepaid balance, auto-reload toggle, and disable reason are display-only.
func ExtraUsageInfoFromUsage(usage *UsageResponse) *accounts.ExtraUsageInfo {
	if usage == nil || usage.ExtraUsage == nil {
		return nil
	}
	info := &accounts.ExtraUsageInfo{
		IsEnabled:      usage.ExtraUsage.IsEnabled,
		MonthlyLimit:   usage.ExtraUsage.MonthlyLimit,
		UsedCredits:    usage.ExtraUsage.UsedCredits,
		Utilization:    usage.ExtraUsage.Utilization,
		DisabledReason: usage.ExtraUsage.DisabledReason,
	}
	if cents, ok := usage.Spend.BalanceCents(); ok {
		info.CreditsBalance = cents
	}
	if usage.Spend != nil {
		// Anthropic returns auto_reload as null when the account never
		// enrolled; the Claude settings page renders that state as
		// "Auto-reload off", so only a missing spend block means unknown.
		toggle, _ := usage.Spend.AutoReloadEnabled()
		info.AutoReload = toggle
	}
	return info
}

type ProfileInfo struct {
	Name       string
	Active     bool
	CreatedAt  string
	Auth       *AuthStatus
	Credential *CredentialInfo
	Usage      *UsageResponse
	Error      error
}

// DefaultStore shares history with ~/.claude whatever CLAUDE_CONFIG_DIR says.
// Upstream #507 routes SharedStateDir through the caller's CLAUDE_CONFIG_DIR;
// this fork deliberately does not (PATCHES section 6): every `sr claude`
// session exports a CLAUDE_CONFIG_DIR, profile history is already linked to
// ~/.claude, and syncMCPServers reads $HOME/.claude.json, not the custom dir.
func DefaultStore() Store {
	home, _ := os.UserHomeDir()
	shared := ""
	if home != "" {
		shared = filepath.Join(home, ".claude")
	}
	return Store{Dir: storepath.CodexDir(), SharedStateDir: shared}
}

// DefaultStoreForReadOnlyInspection uses the same effective account root as
// DefaultStore without importing the legacy Codex store. Serving processes use
// this constructor so daemon startup cannot copy interactive credentials.
func DefaultStoreForReadOnlyInspection() Store {
	home, _ := os.UserHomeDir()
	shared := ""
	if home != "" {
		shared = filepath.Join(home, ".claude")
	}
	return Store{Dir: storepath.CodexDirForReadOnlyInspection(), SharedStateDir: shared}
}

func (s Store) ProfilesPath() string {
	return filepath.Join(s.Dir, "claude.json")
}

func (s Store) InstancesDir() string {
	return filepath.Join(s.Dir, "claude")
}

func (s Store) InstancePath(name string) string {
	data := s.readProfiles()
	profile, ok := data.Profiles[name]
	dir := sanitizeName(name)
	if ok && safeProfileDir(profile.Dir) {
		dir = profile.Dir
	}
	return filepath.Join(s.InstancesDir(), dir)
}

func (s Store) ClaudeConfigDir(name string) string {
	path := s.claudeInstancePath(name)
	if err := s.prepareSharedState(path); err != nil {
		slog.Warn("Claude shared history setup failed", "profile", name, "error", err)
	}
	return path
}

// claudeInstancePath is ClaudeConfigDir's path without preparing the shared
// history, which takes a lock that every profile shares and has no deadline.
// Turns and sweeps need only the path; launches and reloads prepare the
// history.
func (s Store) claudeInstancePath(name string) string {
	return s.PreferredInstancePath(s.InstancePath(name))
}

// PrepareSharedStateDir gives a credential-isolated Claude config home access
// to the same conversation history as direct and managed-profile launches.
// Non-credential Claude state is shared; authentication and routing files
// remain private to configDir.
func (s Store) PrepareSharedStateDir(configDir string) error {
	return s.prepareSharedState(configDir)
}

func (s Store) PreferredInstancePath(instancePath string) string {
	cleanInstance := filepath.Clean(instancePath)
	candidate, ok := s.legacyInstancePath(cleanInstance)
	if !ok {
		return cleanInstance
	}
	if info, err := os.Stat(candidate); err == nil && info.IsDir() {
		return candidate
	}
	return cleanInstance
}

func (s Store) legacyInstancePath(instancePath string) (string, bool) {
	cleanDir := filepath.Clean(s.Dir)
	cleanInstance := filepath.Clean(instancePath)
	if filepath.Base(cleanDir) != "codex" || filepath.Base(filepath.Dir(cleanDir)) != ".subrouter" {
		return "", false
	}
	rel, err := filepath.Rel(cleanDir, cleanInstance)
	if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || rel == ".." {
		return "", false
	}
	home := filepath.Dir(filepath.Dir(cleanDir))
	return filepath.Join(home, ".codex-accounts", rel), true
}

func profileInstancePathKey(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	if resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(resolvedParent, filepath.Base(path))
	}
	return path
}

// instancePathSpellings are the places where a login's folder can be: the
// folder in the store, and the one of that name in ~/.codex-accounts, which an
// older build used. An item is named after the spelling that Claude Code was
// started with.
func (s Store) instancePathSpellings(instancePath string) []string {
	folder := filepath.Join(s.InstancesDir(), filepath.Base(instancePath))
	if legacy, ok := s.legacyInstancePath(folder); ok {
		return []string{folder, filepath.Clean(legacy)}
	}
	return []string{folder}
}

func (s Store) ListProfiles() []Profile {
	data := s.readProfiles()
	out := make([]Profile, 0, len(data.Profiles))
	for _, profile := range data.Profiles {
		out = append(out, profile)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// ProfileInventoryCount returns the durable number of registered profiles and
// reports malformed or unreadable registry state. Routing can skip one broken
// credential, but capacity enforcement must not silently erase every profile
// when the registry itself cannot be inspected.
func (s Store) ProfileInventoryCount() (int, error) {
	data, err := s.readProfilesStrict()
	return len(data.Profiles), err
}

func (s Store) ListAccounts(ctx context.Context) ([]accounts.Account, error) {
	return s.ListAccountsKeeping(ctx, nil)
}

// ListAccountsKeeping is ListAccounts for the daemon, which must never lose an
// account to a read that got no answer. A profile whose credential read
// reached no verdict (ErrCredentialUnchecked) stays listed: with the entry
// previous returns for it, provided that entry is still the same instance
// directory, and otherwise -- the daemon's first listing at startup, a profile
// new since the last one, or a previous entry for an instance directory the
// profile no longer uses -- as a listing that carries no credential at all
// (uncheckedProfileAccount). Dropping it -- what ListAccounts does -- makes the
// account vanish from the pool, which the proxy reads as removed: every
// session pinned to it takes a fresh pick, a move a slow `security` must not
// cause. At startup there is no previous listing, so a deploy restart under
// load dropped every profile whose first read got no answer, and the warm
// sessions restored with pins to it moved for good.
//
// previous == nil is ListAccounts: every caller outside the daemon (status,
// imports, `sr`) keeps its old view, in which an account without a credential
// in hand is not listed. The daemon always passes a non-nil previous, empty at
// startup. A profile whose read ANSWERED -- absent, refused, unparseable -- is
// skipped as before, previous or not.
func (s Store) ListAccountsKeeping(ctx context.Context, previous func(id string) (accounts.Account, bool)) ([]accounts.Account, error) {
	if err := s.ProfilesUnknown(); err != nil {
		return nil, err
	}
	profiles := s.ListProfiles()
	out := make([]accounts.Account, 0, len(profiles))
	for _, profile := range profiles {
		if profile.MovingTo != "" {
			// On its way to a server, which may already serve it: not this
			// machine's to serve (Profile.MovingTo).
			continue
		}
		configDir := s.ClaudeConfigDir(profile.Name)
		credential, err := s.ReadCredential(ctx, configDir)
		if err != nil {
			if previous != nil && errors.Is(err, ErrCredentialUnchecked) {
				if kept, ok := previous(profile.Name); ok && kept.Source == configDir {
					slog.Warn("Claude profile credential not checked; keeping its previous listing", "profile", profile.Name, "error", err)
					out = append(out, kept)
					continue
				}
				// Nothing to keep that belongs to this instance directory: list
				// it with no credential rather than not at all. A stale entry for
				// another instance directory is never kept -- its token is some
				// earlier login's.
				slog.Warn("Claude profile credential not checked; listing it without a credential until a read answers", "profile", profile.Name, "error", err)
				out = append(out, uncheckedProfileAccount(profile, configDir))
				continue
			}
			// One profile with a corrupt credential (e.g. a malformed
			// keychain blob) must not drop every other Claude account.
			// Skip it and keep loading the rest.
			slog.Warn("Claude profile credential unreadable, skipping", "profile", profile.Name, "instance", configDir, "error", err)
			continue
		}
		account, ok := profileAccount(profile, configDir, credential)
		if !ok {
			if loginClearedByClaudeCode(credential) {
				slog.Error(clearedLoginLog, "profile", profile.Name, "do", "sr claude addr "+profile.Name)
			} else {
				slog.Error("Claude profile has no login that can be read, skipping", "profile", profile.Name, "do", "sr claude addr "+profile.Name, "instance", configDir)
			}
			continue
		}
		out = append(out, account)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s Store) FindProfile(name string) (Profile, bool) {
	profile, err := s.Profile(name)
	return profile, err == nil
}

// ErrNoProfile is a name that is not in the profile list.
var ErrNoProfile = errors.New("not found")

// Profile is FindProfile with the reason why there is none: the name is not in
// the list, or the list cannot be read.
func (s Store) Profile(name string) (Profile, error) {
	data, known, err := s.profiles()
	if !known {
		return Profile{}, err
	}
	profile, ok := data.Profiles[name]
	if !ok {
		return Profile{}, fmt.Errorf("Claude profile %q %w", name, ErrNoProfile)
	}
	return profile, nil
}

func (s Store) MatchProfile(selector string) (Profile, bool, error) {
	if profile, ok := s.FindProfile(selector); ok {
		return profile, true, nil
	}
	if err := s.ProfilesUnknown(); err != nil {
		return Profile{}, false, err
	}
	lower := strings.ToLower(selector)
	var matches []Profile
	for _, profile := range s.ListProfiles() {
		if strings.Contains(strings.ToLower(profile.Name), lower) {
			matches = append(matches, profile)
		}
	}
	if len(matches) == 0 {
		return Profile{}, false, nil
	}
	if len(matches) > 1 {
		names := make([]string, 0, len(matches))
		for _, match := range matches {
			names = append(names, match.Name)
		}
		return Profile{}, false, fmt.Errorf("multiple profiles match %q: %s", selector, strings.Join(names, ", "))
	}
	return matches[0], true, nil
}

func (s Store) ActiveProfile() string {
	return s.readProfiles().Active
}

func (s Store) SetActiveProfile(name string) error {
	lock, err := s.lockList(context.Background())
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := s.readProfilesStrict()
	if err != nil {
		return err
	}
	profile, ok := data.Profiles[name]
	if !ok {
		return fmt.Errorf("profile %q not found", name)
	}
	data.Active = name
	profile.LastUsed = time.Now().UTC().Format(time.RFC3339)
	data.Profiles[name] = profile
	return reportCommittedProfileRegistryWrite("set active profile", s.writeProfiles(data))
}

func (s Store) CreateProfile(name string) (string, error) {
	if err := ValidateProfileNameAllowEmail(name); err != nil {
		return "", err
	}
	lock, err := s.lockList(context.Background())
	if err != nil {
		return "", err
	}
	defer lock.Close()
	data, err := s.readProfilesStrict()
	if err != nil {
		return "", err
	}
	if _, ok := data.Profiles[name]; ok {
		return "", fmt.Errorf("profile %q already exists", name)
	}
	if twin, ok := caseTwin(data, name, ""); ok {
		return "", caseTwinError(name, twin)
	}
	// A free NAME does not mean a free directory. RenameProfile keeps the
	// directory it had, so after chip-a -> cookie a new `chip-a`
	// computes cookie's directory. Sharing a directory shares the credential
	// file and the keychain item, and RemoveProfile on either name then deletes
	// both -- which is what a move does to the profile it moves. So pick the
	// first directory nobody owns (a counter, never a refusal: a refusal left a
	// renamed-away name un-creatable forever), and keep the physical-identity
	// check below only as a backstop for aliases the registry cannot see.
	dir := freeProfileDir(data, profileDirForName(name), name)
	if err := s.ensureClaudeProfileInstanceDirAvailable(data, name, dir); err != nil {
		return "", err
	}
	instancePath := s.PreferredInstancePath(filepath.Join(s.InstancesDir(), dir))
	if err := s.initInstanceDir(instancePath); err != nil {
		return "", err
	}
	data.Profiles[name] = Profile{
		Name:      name,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Dir:       dir,
	}
	if data.Active == "" {
		data.Active = name
	}
	return instancePath, reportCommittedProfileRegistryWrite("create profile", s.writeProfiles(data))
}

func (s Store) CreateTempInstance() (string, string, error) {
	dir := fmt.Sprintf("_p%d", time.Now().UnixMilli())
	instancePath := s.PreferredInstancePath(filepath.Join(s.InstancesDir(), dir))
	return instancePath, dir, s.initInstanceDir(instancePath)
}

func (s Store) RegisterProfile(name, dir string) error {
	if err := ValidateProfileNameAllowEmail(name); err != nil {
		return err
	}
	if !safeProfileDir(dir) {
		return errors.New("Claude profile directory is invalid")
	}
	lock, err := s.lockList(context.Background())
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := s.readProfilesStrict()
	if err != nil {
		return err
	}
	if err := s.ensureClaudeProfileInstanceDirAvailable(data, name, dir); err != nil {
		return err
	}
	profile, ok := data.Profiles[name]
	if ok {
		profile.LastUsed = time.Now().UTC().Format(time.RFC3339)
		profile.Dir = dir
		// A login registered into the profile supersedes an unfinished move.
		profile.MovingTo, profile.MovingSince, profile.MovingPlace = "", "", ""
	} else {
		profile = Profile{
			Name:      name,
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
			Dir:       dir,
		}
	}
	data.Profiles[name] = profile
	if data.Active == "" {
		data.Active = name
	}
	return reportCommittedProfileRegistryWrite("register profile", s.writeProfiles(data))
}

// RenameProfile re-keys a profile in the registry and leaves its instance
// directory exactly where it is.
//
// Not moving the directory is the whole design. The path is referenced from
// outside this registry -- the daemon's account list, the settings.json written
// inside the instance, and any session already pinned to it -- so moving it
// would turn a label change into a credential outage. A directory that does not
// match its label is already the normal case anyway: CreateTempInstance mints
// "_p<epoch>", and importedProfileDir appends a digest, so Dir has never been
// derivable from Name.
//
// The active pointer is carried across because it stores a NAME, not a path: a
// rename that left it behind would silently deactivate the account it renamed.
func (s Store) RenameProfile(oldName, newName string) error {
	if err := ValidateProfileNameAllowEmail(newName); err != nil {
		return err
	}
	lock, err := s.lockList(context.Background())
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := s.readProfilesStrict()
	if err != nil {
		return err
	}
	profile, ok := data.Profiles[oldName]
	if !ok {
		return fmt.Errorf("no Claude profile named %q", oldName)
	}
	if oldName == newName {
		return nil
	}
	if profile.MovingTo != "" {
		// The server may hold this login already, under the old name. A new one
		// here would hide that from the move that finishes it (PATCHES §163).
		return fmt.Errorf("%w: %q is moving to %s and keeps its name until then", ErrProfileMoving, oldName, profile.MovingTo)
	}
	if _, exists := data.Profiles[newName]; exists {
		return fmt.Errorf("a Claude profile named %q already exists", newName)
	}
	if twin, ok := caseTwin(data, newName, oldName); ok {
		return caseTwinError(newName, twin)
	}
	// A registry written before every profile carried Dir resolves the
	// directory from the NAME; pin it before the name changes, or the renamed
	// profile would silently point at sanitizeName(newName) instead.
	if profile.Dir == "" {
		profile.Dir = resolvedClaudeProfileInstanceDir(oldName, profile)
	}
	profile.Name = newName
	profile.Supersedes = nil // of the old name
	delete(data.Profiles, oldName)
	data.Profiles[newName] = profile
	if data.Active == oldName {
		data.Active = newName
	}
	return reportCommittedProfileRegistryWrite("rename profile", s.writeProfiles(data))
}

// profileRefreshLockPath is the lock of one login (holdLogin). It lies beside
// the instance directory and is never deleted.
func profileRefreshLockPath(instancePath string) string {
	if resolved, err := filepath.EvalSymlinks(instancePath); err == nil {
		instancePath = resolved
	}
	return filepath.Clean(instancePath) + ".refresh.lock"
}

// lastProfilesPath is the copy of the profile list that every change writes
// before the list itself, so it is never behind. It stands in for a list that
// cannot be read. The logins' folders could not: that one of them is on its way
// to a server, or is being removed, is written in the list and nowhere else.
func (s Store) lastProfilesPath() string {
	return s.ProfilesPath() + ".last"
}

// saidUnreadable holds the lists whose failure is in the log.
var saidUnreadable sync.Map

// profiles is the profile list. err says that it cannot be read. The list is
// then its last copy, and known is false when that cannot be read either.
func (s Store) profiles() (data profilesFile, known bool, err error) {
	path := s.ProfilesPath()
	data, err = readProfilesFile(path)
	if err == nil {
		saidUnreadable.Delete(path)
		return data, true, nil
	}
	last, lastErr := readProfilesFile(s.lastProfilesPath())
	if errors.Is(err, os.ErrNotExist) && errors.Is(lastErr, os.ErrNotExist) {
		return data, true, nil
	}
	err = fmt.Errorf("the Claude profile list %s cannot be read (%w)", path, fsutil.WithoutPath(err))
	if lastErr == nil {
		data, known = last, true
		err = fmt.Errorf("%w; its last copy is used, and the next start of the daemon puts that in its place", err)
	} else {
		err = fmt.Errorf("%w: %w, and neither can its copy %s (%w); one of them has to be readable again, from a backup if need be",
			ErrCredentialUnavailable, err, s.lastProfilesPath(), fsutil.WithoutPath(lastErr))
	}
	if _, said := saidUnreadable.LoadOrStore(path, true); !said {
		slog.Error("the list of the Claude logins is damaged", "error", err)
	}
	return data, known, err
}

func (s Store) readProfiles() profilesFile {
	data, _, _ := s.profiles()
	return data
}

func readProfilesFile(path string) (profilesFile, error) {
	var data profilesFile
	body, err := readFileForAtomicReplace(path)
	if err == nil {
		err = json.Unmarshal(body, &data)
	}
	if err != nil || data.Profiles == nil {
		data = profilesFile{Active: data.Active, Profiles: map[string]Profile{}}
	}
	return data, err
}

// ProfileListError says that the profile list cannot be read, and what serves.
func (s Store) ProfileListError() error {
	_, _, err := s.profiles()
	return err
}

// ProfilesUnknown is ProfileListError where no copy serves either. No profile is
// found then, and that says nothing about which there are.
func (s Store) ProfilesUnknown() error {
	_, known, err := s.profiles()
	if known {
		return nil
	}
	return err
}

// readProfilesStrict is the profile list for a caller that writes it back or
// counts on it. One that cannot be read is an error.
func (s Store) readProfilesStrict() (profilesFile, error) {
	data, known, err := s.profiles()
	if err != nil {
		err = fmt.Errorf("nothing was changed: %w", err)
	}
	if !known {
		err = fmt.Errorf("%w. If neither can be saved, move both away and sign in to each account again", err)
	}
	return data, err
}

// settleProfiles is the profile list for the start of the daemon, under the
// registry's lock. It puts the copy in the place of a list that cannot be read,
// and keeps that file. A list that a program without the copy wrote gets one.
func (s Store) settleProfiles() (profilesFile, error) {
	data, known, err := s.profiles()
	if !known {
		return data, err
	}
	if err == nil {
		last, lastErr := readProfilesFile(s.lastProfilesPath())
		if lastErr == nil && reflect.DeepEqual(last, data) || errors.Is(lastErr, os.ErrNotExist) && len(data.Profiles) == 0 {
			return data, nil
		}
		err = s.writeProfiles(data)
	} else {
		kept, asideErr := fsutil.SetAside(s.ProfilesPath())
		if errors.Is(asideErr, os.ErrNotExist) {
			kept, asideErr = "", nil
		}
		if err = asideErr; err == nil {
			err = s.writeProfiles(data)
		}
		if err == nil {
			slog.Warn("the last copy of the Claude profile list is in its place, and the file that could not be read is kept",
				"path", s.ProfilesPath(), "copy", s.lastProfilesPath(), "kept", kept)
		}
	}
	if err != nil {
		slog.Error("the Claude profile list and its copy could not be brought in line", "path", s.ProfilesPath(), "error", err)
	}
	return data, nil
}

func (s Store) writeProfiles(data profilesFile) error {
	if data.Profiles == nil {
		data.Profiles = map[string]Profile{}
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if err := writePrivateFileAtomic(s.lastProfilesPath(), body); err != nil {
		return err
	}
	committed, err := writePrivateFileAtomicWithDirectorySync(s.ProfilesPath(), body, s.syncDirectoryForTest)
	if committed && err != nil {
		return &profileRegistryWriteCommittedError{cause: err}
	}
	return err
}

func safeProfileDir(dir string) bool {
	return dir != "" &&
		dir != "." &&
		!filepath.IsAbs(dir) &&
		filepath.VolumeName(dir) == "" &&
		filepath.Clean(dir) == dir &&
		filepath.Base(dir) == dir
}

func resolvedClaudeProfileInstanceDir(name string, profile Profile) string {
	if profile.Dir != "" {
		return profile.Dir
	}
	return sanitizeName(name)
}

func (s Store) ensureClaudeProfileInstanceDirAvailable(data profilesFile, targetName, targetDir string) error {
	if !safeProfileDir(targetDir) {
		return errors.New("Claude profile directory is invalid")
	}
	for name, profile := range data.Profiles {
		if name == targetName {
			continue
		}
		otherDir := resolvedClaudeProfileInstanceDir(name, profile)
		aliases, err := profileInstancePathsAliasForOS(runtime.GOOS, filepath.Join(s.InstancesDir(), targetDir), filepath.Join(s.InstancesDir(), otherDir))
		if err != nil {
			return fmt.Errorf("compare Claude profile instance directories %q and %q: %w", targetDir, otherDir, err)
		}
		if aliases {
			return fmt.Errorf("Claude profile instance directory %q is already owned by profile %q", targetDir, name)
		}
	}
	return nil
}

func profileInstancePathsAliasForOS(goos, first, second string) (bool, error) {
	firstAbs, err := filepath.Abs(filepath.Clean(first))
	if err != nil {
		return false, err
	}
	secondAbs, err := filepath.Abs(filepath.Clean(second))
	if err != nil {
		return false, err
	}
	if firstAbs == secondAbs {
		return true, nil
	}
	firstInfo, firstStatErr := os.Stat(firstAbs)
	secondInfo, secondStatErr := os.Stat(secondAbs)
	if firstStatErr == nil && secondStatErr == nil && os.SameFile(firstInfo, secondInfo) {
		return true, nil
	}
	for _, statErr := range []error{firstStatErr, secondStatErr} {
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return false, statErr
		}
	}
	firstIdentity, err := profileInstancePhysicalIdentity(firstAbs)
	if err != nil {
		return false, err
	}
	secondIdentity, err := profileInstancePhysicalIdentity(secondAbs)
	if err != nil {
		return false, err
	}
	if firstIdentity == secondIdentity {
		return true, nil
	}
	if goos == "darwin" || goos == "windows" {
		return strings.EqualFold(firstIdentity, secondIdentity), nil
	}
	return false, nil
}

func profileInstancePhysicalIdentity(path string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Abs(filepath.Clean(resolved))
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("unresolved Claude profile instance symlink %q", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(path)
	if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Abs(filepath.Join(resolvedParent, filepath.Base(path)))
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return filepath.Abs(filepath.Clean(path))
}

// WritePrivateFileAtomic writes a 0600 file so readers never observe a partial
// or missing payload: the bytes land in a same-directory temp file that is
// fsynced before an atomic rename over the target, and the directory is synced
// afterwards so the rename survives a crash. It is exported because the client
// config writers in cmd/subrouter (Claude Code's settings.json and
// .claude.json) need the same crash-safety as the credential files here.
func WritePrivateFileAtomic(path string, body []byte) error {
	return writePrivateFileAtomic(path, body)
}

func writePrivateFileAtomic(path string, body []byte) error {
	_, err := writePrivateFileAtomicWithDirectorySync(path, body, nil)
	return err
}

func writePrivateFileAtomicWithDirectorySync(path string, body []byte, syncDirectory func(string) error) (committed bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if err := fsutil.ReplaceFile(path, body, 0o600); err != nil {
		return false, err
	}
	if syncDirectory == nil {
		syncDirectory = fsutil.SyncDir
	}
	return true, syncDirectory(filepath.Dir(path))
}

func (s Store) initInstanceDir(instancePath string) error {
	if err := os.MkdirAll(instancePath, 0o700); err != nil {
		return err
	}
	for _, name := range []string{".anthropic"} {
		if err := os.MkdirAll(filepath.Join(instancePath, name), 0o700); err != nil {
			return err
		}
	}
	if err := s.prepareSharedState(instancePath); err != nil {
		return err
	}
	if strings.TrimSpace(s.SharedStateDir) == "" {
		for _, name := range claudeHighGrowthDirs {
			if err := os.MkdirAll(filepath.Join(instancePath, name), 0o700); err != nil {
				return err
			}
		}
		for _, name := range claudeSharedDirs {
			if err := os.MkdirAll(filepath.Join(instancePath, name), 0o700); err != nil {
				return err
			}
		}
	}
	return s.syncMCPServers(instancePath)
}

var claudeHighGrowthDirs = []string{
	"projects",
	"file-history",
	"session-env",
	"todos",
	"logs",
	"shell-snapshots",
	"debug",
}

// claudeSharedDirs are shared with the user's Claude home but are not part of
// the high-growth state that profile cleanup and eviction manage.
var claudeSharedDirs = []string{
	"sessions",
}

func (s Store) prepareSharedState(instancePath string) (err error) {
	if strings.TrimSpace(s.SharedStateDir) == "" {
		return nil
	}
	if err := os.MkdirAll(s.SharedStateDir, 0o700); err != nil {
		return err
	}
	sharedLock, err := fsutil.LockFile(
		context.Background(), filepath.Join(s.SharedStateDir, ".subrouter-shared-state-migration.credentials.lock"),
	)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sharedLock.Close()) }()

	for _, name := range claudeHighGrowthDirs {
		source := filepath.Join(instancePath, name)
		target := filepath.Join(s.SharedStateDir, name)
		if err := migrateDirectoryToShared(source, target); err != nil {
			return fmt.Errorf("share %s: %w", name, err)
		}
	}
	for _, name := range claudeSharedDirs {
		if err := migrateDirectoryToShared(filepath.Join(instancePath, name), filepath.Join(s.SharedStateDir, name)); err != nil {
			return fmt.Errorf("share %s: %w", name, err)
		}
	}
	for _, name := range claudeLinkWhenAbsentDirs {
		if err := linkSharedDirectoryWhenAbsent(filepath.Join(instancePath, name), filepath.Join(s.SharedStateDir, name)); err != nil {
			return fmt.Errorf("share %s: %w", name, err)
		}
	}
	return nil
}

// claudeLinkWhenAbsentDirs are shared with the user's Claude home only in
// profile and proxy directories that do not have them yet (upstream #435).
// "plugins" holds the plugin marketplace clones, which Claude downloads again
// into every new config directory (on 2026-09-28 several laptop profiles held
// their own 6.2 MB copy, and most were linked by hand). Unlike
// history, an existing plugins directory is never merged: a running Claude may
// be reading it, and merging two marketplace checkouts file by file would
// corrupt both. Existing profiles keep their own copy.
var claudeLinkWhenAbsentDirs = []string{
	"plugins",
}

// linkSharedDirectoryWhenAbsent points source at target when nothing exists
// at source. Anything already there, including a link elsewhere, is left
// exactly as it is.
func linkSharedDirectoryWhenAbsent(source, target string) error {
	if _, err := os.Lstat(source); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return err
	}
	if err := os.Symlink(target, source); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func migrateDirectoryToShared(source, target string) error {
	// The shared-state root is created by prepareSharedState, but keep this
	// helper safe for direct callers and first-run migrations as well.
	if err := validateMigrationSourceParents(filepath.Dir(source)); err != nil {
		return fmt.Errorf("validate profile parent path: %w", err)
	}
	sourceParent, err := openMigrationDirectoryRoot(filepath.Dir(source), false)
	if err != nil {
		return fmt.Errorf("open profile parent root: %w", err)
	}
	defer sourceParent.Close()
	// The user's shared directory may itself link to an older history store.
	// Resolve that configured destination once, then keep all migration writes
	// anchored to its directory handle, just as for a direct shared directory.
	targetRoot, err := openMigrationDirectoryRoot(target, true)
	if err != nil {
		return fmt.Errorf("open shared state root: %w", err)
	}
	defer targetRoot.Close()
	sourceName := filepath.Base(source)

	if info, err := sourceParent.Lstat(sourceName); err == nil && info.Mode()&os.ModeSymlink != 0 {
		current, readErr := sourceParent.Readlink(sourceName)
		if readErr != nil {
			return readErr
		}
		currentPath := current
		if !filepath.IsAbs(currentPath) {
			currentPath = filepath.Join(filepath.Dir(source), currentPath)
		}
		if sameConfigPath(currentPath, target) {
			return nil
		}
		return fmt.Errorf("existing symlink points to %s", current)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	} else if err == nil && info.Mode()&os.ModeIrregular != 0 {
		return errors.New("existing profile state is an unsupported reparse point")
	}
	if info, err := sourceParent.Lstat(sourceName); err == nil {
		if !info.IsDir() {
			return errors.New("existing profile state is not a directory")
		}
		sourceRoot, err := sourceParent.OpenRoot(sourceName)
		if err != nil {
			return fmt.Errorf("open profile state root: %w", err)
		}
		sourceRootClosed := false
		defer func() {
			if !sourceRootClosed {
				_ = sourceRoot.Close()
			}
		}()
		if err := mergeDirectoryPreservingConflicts(sourceRoot, targetRoot, source, targetRoot.Name()); err != nil {
			return err
		}
		if err := removeRootContents(sourceRoot); err != nil {
			return err
		}
		if err := sourceRoot.Close(); err != nil {
			return fmt.Errorf("close migrated profile state: %w", err)
		}
		sourceRootClosed = true
		if err := sourceParent.Remove(sourceName); err != nil {
			return fmt.Errorf("remove migrated profile state: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := sourceParent.Symlink(target, sourceName); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		// A launcher outside this process may have published the same link
		// without using Subrouter's lock. Treat only the exact intended link as
		// an idempotent success; every other replacement remains fail-closed.
		info, statErr := sourceParent.Lstat(sourceName)
		if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
			return err
		}
		current, readErr := sourceParent.Readlink(sourceName)
		if readErr != nil {
			return readErr
		}
		currentPath := current
		if !filepath.IsAbs(currentPath) {
			currentPath = filepath.Join(filepath.Dir(source), currentPath)
		}
		if sameConfigPath(currentPath, target) {
			return nil
		}
		return err
	}
	return nil
}

func sameConfigPath(left, right string) bool {
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	if filepath.Clean(leftAbs) == filepath.Clean(rightAbs) {
		return true
	}
	leftInfo, leftErr := os.Stat(leftAbs)
	rightInfo, rightErr := os.Stat(rightAbs)
	return leftErr == nil && rightErr == nil && os.SameFile(leftInfo, rightInfo)
}

func validateMigrationSourceParents(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	current := filepath.Clean(abs)
	for {
		info, statErr := os.Lstat(current)
		if statErr == nil {
			if info.Mode()&os.ModeIrregular != 0 {
				return fmt.Errorf("profile parent %q is a reparse point", current)
			}
			if info.Mode()&os.ModeSymlink != 0 && filepath.Clean(current) != string(filepath.Separator)+"var" {
				return fmt.Errorf("profile parent %q is a symbolic link", current)
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
		current = parent
	}
}

func openMigrationDirectoryRoot(path string, create bool) (*os.Root, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	path = filepath.Clean(absolute)
	var suffix []string
	for {
		if _, statErr := os.Lstat(path); statErr == nil {
			resolved, resolveErr := filepath.EvalSymlinks(path)
			if resolveErr != nil {
				return nil, resolveErr
			}
			for index := len(suffix) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, suffix[index])
			}
			path = resolved
			break
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, statErr
		}
		parent := filepath.Dir(path)
		if parent == path {
			if !create {
				return nil, os.ErrNotExist
			}
			break
		}
		suffix = append(suffix, filepath.Base(path))
		path = parent
	}
	volume := filepath.VolumeName(path)
	rootPath := volume + string(filepath.Separator)
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(rootPath, path)
	if err != nil {
		root.Close()
		return nil, err
	}
	if relative == "." {
		return root, nil
	}
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		info, statErr := root.Lstat(part)
		if errors.Is(statErr, os.ErrNotExist) && create {
			if statErr = root.Mkdir(part, 0o700); statErr == nil {
				info, statErr = root.Lstat(part)
			}
		}
		if statErr != nil {
			root.Close()
			return nil, statErr
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			root.Close()
			return nil, fmt.Errorf("migration parent component %q is not a directory", part)
		}
		next, openErr := root.OpenRoot(part)
		root.Close()
		if openErr != nil {
			return nil, openErr
		}
		root = next
	}
	return root, nil
}

func mergeDirectoryPreservingConflicts(source, target *os.Root, sourceAbsolute, targetAbsolute string) error {
	return mergeRootDirectory(source, target, ".", ".", sourceAbsolute, targetAbsolute)
}

func mergeRootDirectory(source, target *os.Root, sourceRelative, targetRelative, sourceAbsolute, targetAbsolute string) error {
	entries, err := readRootDirectory(source, sourceRelative)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		sourcePath := entry.Name()
		if sourceRelative != "." {
			sourcePath = filepath.Join(sourceRelative, sourcePath)
		}
		destination := entry.Name()
		if targetRelative != "." {
			destination = filepath.Join(targetRelative, destination)
		}
		info, err := source.Lstat(sourcePath)
		if err != nil {
			return err
		}
		isLink := info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
		isDirectory := !isLink && info.IsDir()
		if targetInfo, err := target.Lstat(destination); err == nil {
			if !isDirectory || !targetInfo.IsDir() {
				if !isDirectory && info.Mode().IsRegular() && targetInfo.Mode().IsRegular() {
					equal, compareErr := rootFilesEqual(source, target, sourcePath, destination, info)
					if compareErr != nil {
						return compareErr
					}
					if equal {
						current, statErr := source.Lstat(sourcePath)
						if statErr != nil {
							return statErr
						}
						if os.SameFile(info, current) && info.Size() == current.Size() && info.ModTime().Equal(current.ModTime()) && info.Mode().Perm() == targetInfo.Mode().Perm() && info.ModTime().Equal(targetInfo.ModTime()) && os.SameFile(info, targetInfo) {
							if removeErr := source.Remove(sourcePath); removeErr != nil {
								return fmt.Errorf("remove already migrated file %q: %w", sourcePath, removeErr)
							}
							continue
						}
					}
				}
				destination, err = availableRootPath(target, destination)
				if err != nil {
					return err
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if isDirectory {
			if err := target.MkdirAll(destination, 0o700); err != nil {
				return err
			}
			if err := mergeRootDirectory(source, target, sourcePath, destination, sourceAbsolute, targetAbsolute); err != nil {
				return err
			}
			if err := source.Remove(sourcePath); err != nil {
				return fmt.Errorf("remove migrated directory %q: %w", sourcePath, err)
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := source.Readlink(sourcePath)
			if err != nil {
				return err
			}
			if err := target.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
				return err
			}
			if err := target.Symlink(link, destination); err != nil {
				return err
			}
			if err := source.Remove(sourcePath); err != nil {
				return fmt.Errorf("remove migrated symlink %q: %w", sourcePath, err)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported profile state entry %q", sourcePath)
		}
		if err := linkRootFile(source, target, sourcePath, destination, sourceAbsolute, targetAbsolute); err != nil {
			return err
		}
	}
	return nil
}

func rootFilesEqual(source, target *os.Root, sourcePath, targetPath string, sourceInfo os.FileInfo) (bool, error) {
	targetInfo, err := target.Stat(targetPath)
	if err != nil {
		return false, err
	}
	if sourceInfo.Size() != targetInfo.Size() {
		return false, nil
	}
	input, err := source.Open(sourcePath)
	if err != nil {
		return false, err
	}
	defer input.Close()
	output, err := target.Open(targetPath)
	if err != nil {
		return false, err
	}
	defer output.Close()
	left := make([]byte, 32*1024)
	right := make([]byte, len(left))
	for {
		leftN, leftErr := input.Read(left)
		rightN, rightErr := output.Read(right)
		if leftN != rightN || !bytes.Equal(left[:leftN], right[:rightN]) {
			return false, nil
		}
		if leftErr == io.EOF || rightErr == io.EOF {
			return leftErr == io.EOF && rightErr == io.EOF, nil
		}
		if leftErr != nil {
			return false, leftErr
		}
		if rightErr != nil {
			return false, rightErr
		}
	}
}

func readRootDirectory(root *os.Root, relative string) ([]os.DirEntry, error) {
	directory, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	return directory.ReadDir(-1)
}

func availableRootPath(root *os.Root, path string) (string, error) {
	for index := 1; ; index++ {
		candidate := fmt.Sprintf("%s.subrouter-legacy-%d", path, index)
		if _, err := root.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
}

func linkRootFile(source, target *os.Root, sourcePath, targetPath, sourceAbsolute, targetAbsolute string) error {
	if err := target.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		return err
	}
	volume := filepath.VolumeName(sourceAbsolute)
	if volume != filepath.VolumeName(targetAbsolute) {
		return fmt.Errorf("cannot migrate file %q across filesystem volumes", sourcePath)
	}
	rootPath := volume + string(filepath.Separator)
	volumeRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer volumeRoot.Close()
	sourcePathAbsolute := filepath.Join(sourceAbsolute, sourcePath)
	targetPathAbsolute := filepath.Join(targetAbsolute, targetPath)
	sourceRelative, err := filepath.Rel(rootPath, sourcePathAbsolute)
	if err != nil {
		return err
	}
	targetRelative, err := filepath.Rel(rootPath, targetPathAbsolute)
	if err != nil {
		return err
	}
	if _, err := volumeRoot.Lstat(targetRelative); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return errors.New("target file appeared during migration")
		}
		return err
	}
	temporaryRelative := targetRelative + ".subrouter-migrating"
	for index := 1; ; index++ {
		if _, statErr := volumeRoot.Lstat(temporaryRelative); errors.Is(statErr, os.ErrNotExist) {
			break
		} else if statErr != nil {
			return statErr
		}
		temporaryRelative = fmt.Sprintf("%s-%d", targetRelative+".subrouter-migrating", index)
	}
	if err := volumeRoot.Link(sourceRelative, temporaryRelative); err != nil {
		if renameErr := volumeRoot.Rename(sourceRelative, targetRelative); renameErr != nil {
			return fmt.Errorf("link migrated file: %w (rename fallback: %v)", err, renameErr)
		}
		return nil
	}
	removeTemporary := true
	defer func() {
		if removeTemporary {
			_ = volumeRoot.Remove(temporaryRelative)
		}
	}()
	if err := volumeRoot.Link(temporaryRelative, targetRelative); err != nil {
		return err
	}
	info, err := volumeRoot.Lstat(sourceRelative)
	if err != nil {
		return err
	}
	targetInfo, err := volumeRoot.Lstat(targetRelative)
	if err != nil {
		return err
	}
	if !os.SameFile(info, targetInfo) {
		return errors.New("source and target files differ after linking")
	}
	if err := volumeRoot.Remove(temporaryRelative); err != nil {
		return fmt.Errorf("remove temporary migration link: %w", err)
	}
	removeTemporary = false
	if err := source.Remove(sourcePath); err != nil {
		return fmt.Errorf("remove migrated file %q: %w", sourcePath, err)
	}
	return nil
}

func removeRootContents(root *os.Root) error {
	entries, err := readRootDirectory(root, ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := root.RemoveAll(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) syncMCPServers(instancePath string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	body, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		return nil
	}
	var global map[string]any
	if err := json.Unmarshal(body, &global); err != nil {
		return nil
	}
	mcp, ok := global["mcpServers"].(map[string]any)
	if !ok || len(mcp) == 0 {
		return nil
	}

	instanceJSON := filepath.Join(instancePath, ".claude.json")
	content := map[string]any{}
	if body, err := os.ReadFile(instanceJSON); err == nil {
		_ = json.Unmarshal(body, &content)
	}
	existing, _ := content["mcpServers"].(map[string]any)
	merged := map[string]any{}
	for key, value := range mcp {
		merged[key] = value
	}
	for key, value := range existing {
		merged[key] = value
	}
	content["mcpServers"] = merged
	out, err := json.MarshalIndent(content, "", "  ")
	if err != nil {
		return nil
	}
	out = append(out, '\n')
	return writePrivateFileAtomic(instanceJSON, out)
}

func ValidateProfileName(name string) error {
	if name == "" {
		return errors.New("profile name is required")
	}
	if reservedNames[strings.ToLower(name)] {
		return fmt.Errorf("%q is a reserved command name", name)
	}
	if !validSimpleName(name) {
		return errors.New("invalid name. Use letters, numbers, dash, underscore. Must start with a letter")
	}
	return nil
}

func ValidateProfileNameAllowEmail(name string) error {
	for _, char := range name {
		if unicode.IsControl(char) || unicode.In(char, unicode.Cf, unicode.Zl, unicode.Zp) {
			return errors.New("profile name contains terminal control characters")
		}
	}
	if strings.Contains(name, "@") {
		if name[0] == '@' || strings.HasSuffix(name, "@") {
			return errors.New("invalid email profile name")
		}
		return nil
	}
	return ValidateProfileName(name)
}

func validSimpleName(name string) bool {
	if name == "" || !isASCIIAlpha(name[0]) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !isASCIIAlpha(c) && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func sanitizeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.ToLower(b.String())
}

// profileDirForName picks the instance directory for a NEW profile.
//
// A simple name keeps the flat, readable directory it has always had. An email
// name cannot: sanitizeName folds every '@' and '.' to '-', so alice@corp.com
// and alice-corp-com sanitize to the SAME directory, while CreateProfile only
// rejects a duplicate NAME. Two profiles sharing an instance directory share a
// credential file, which is credential mixing rather than a cosmetic clash.
// Email names therefore reuse importedProfileDir's digest suffix -- the
// collision-resistant scheme the server-import path has used all along.
func profileDirForName(name string) string {
	if validSimpleName(name) {
		return sanitizeName(name)
	}
	return importedProfileDir(name)
}

// freeProfileDir returns preferred when no registered profile owns it, else the
// first free directory in name's digest family: importedProfileDir(name), then
// that with -2, -3, ... appended. A counter rather than a refusal, because the
// digest directory itself can be owned -- an email name's first choice IS its
// digest directory, so rename-then-recreate of alice@x.com lands on it -- and a
// refusal there left a name that could never be created again.
func freeProfileDir(data profilesFile, preferred, name string) string {
	if !profileDirInUse(data, preferred) {
		return preferred
	}
	base := importedProfileDir(name)
	if !profileDirInUse(data, base) {
		return base
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", base, i)
		if !profileDirInUse(data, candidate) {
			return candidate
		}
	}
}

// caseTwin reports a registered profile, other than except, whose name differs
// from name only in case. A box matches Claude names case-insensitively (its
// account-import rotates the existing profile), so two local accounts that
// differ only in case would overwrite each other there.
func caseTwin(data profilesFile, name, except string) (string, bool) {
	for existing := range data.Profiles {
		if existing != name && existing != except && strings.EqualFold(existing, name) {
			return existing, true
		}
	}
	return "", false
}

func caseTwinError(name, twin string) error {
	return fmt.Errorf("Claude profile %q differs from existing profile %q only in case; "+
		"a server treats them as one account -- use %q, or a different name", name, twin, twin)
}

// profileDirInUse reports whether a registered profile already owns dir. A
// profile with no Dir field owns its legacy implicit directory, as InstancePath
// resolves it. Compared without case because the default macOS volume is
// case-insensitive, so `Main` and `main` are one directory on disk there.
func profileDirInUse(data profilesFile, dir string) bool {
	for name, profile := range data.Profiles {
		if strings.EqualFold(resolvedClaudeProfileInstanceDir(name, profile), dir) {
			return true
		}
	}
	return false
}

func importedProfileDir(name string) string {
	base := strings.Trim(sanitizeName(name), "-")
	if base == "" {
		base = "profile"
	}
	if len(base) > 80 {
		base = base[:80]
	}
	digest := sha256.Sum256([]byte(name))
	return base + "-" + hex.EncodeToString(digest[:8])
}

func DetectCLI() (string, bool) {
	path, err := exec.LookPath("claude")
	return path, err == nil && path != ""
}

func EnvForConfigDir(instancePath string) []string {
	remove := make(map[string]bool, len(claudeRoutingEnvKeys))
	for _, key := range claudeRoutingEnvKeys {
		remove[strings.ToUpper(key)] = true
	}
	env := make([]string, 0, len(os.Environ())+1)
	for _, item := range os.Environ() {
		key, _, ok := strings.Cut(item, "=")
		if ok && (remove[strings.ToUpper(key)] || isSubrouterEnvName(key)) {
			continue
		}
		env = append(env, item)
	}
	return append(env, "CLAUDE_CONFIG_DIR="+instancePath)
}

// RoutingEnvKeys returns every known environment selector that can redirect a
// Claude process away from its intended login or gateway.
func RoutingEnvKeys() []string {
	return append([]string(nil), claudeRoutingEnvKeys...)
}

var claudeRoutingEnvKeys = []string{
	"ANTHROPIC_BASE_URL",
	"ANTHROPIC_AUTH_TOKEN",
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_CUSTOM_HEADERS",
	// A process-env socket beats ANTHROPIC_BASE_URL for every API request
	// (Claude Code 2.1.284, measured), so a child launched for a REMOTE server
	// from a socket-mode shell would talk to the LOCAL daemon -- or write TLS
	// into it. Only stripping it from the env works: an empty value in
	// --settings does not override the env's socket, though an empty value
	// anywhere is harmless (Claude treats it as unset). PATCHES section 29.
	"ANTHROPIC_UNIX_SOCKET",
	"CLAUDE_CONFIG_DIR",
	"CLAUDE_CODE_CONFIG_DIR",
	// Claude Code (2.1.329) names its credential store after this one ahead
	// of CLAUDE_CONFIG_DIR, so an inherited value sends a profile's login,
	// status and refreshes to another store. The claude-route shim exports
	// one in every pooled session. PATCHES §73.
	"CLAUDE_SECURESTORAGE_CONFIG_DIR",
	"CLAUDE_CODE_OAUTH_TOKEN",
	"CLAUDE_CODE_API_KEY",
	"CLAUDE_CODE_AUTH_TOKEN",
	"CLAUDE_CODE_BASE_URL",
	"CLAUDE_CODE_USE_BEDROCK",
	"ANTHROPIC_BEDROCK_BASE_URL",
	"CLAUDE_CODE_SKIP_BEDROCK_AUTH",
	"CLAUDE_CODE_USE_VERTEX",
	"ANTHROPIC_VERTEX_BASE_URL",
	"ANTHROPIC_VERTEX_PROJECT",
	"CLAUDE_CODE_SKIP_VERTEX_AUTH",
	"CLAUDE_CODE_USE_FOUNDRY",
	"ANTHROPIC_FOUNDRY_BASE_URL",
	"CLAUDE_CODE_SKIP_FOUNDRY_AUTH",
	"CLAUDE_CODE_USE_MANTLE",
	"ANTHROPIC_BEDROCK_MANTLE_BASE_URL",
	"CLAUDE_CODE_SKIP_MANTLE_AUTH",
	"CLAUDE_CODE_USE_ANTHROPIC_AWS",
	"ANTHROPIC_AWS_BASE_URL",
	"CLAUDE_CODE_SKIP_ANTHROPIC_AWS_AUTH",
	"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD",
	"ANTHROPIC_GOOGLE_CLOUD_BASE_URL",
	"CLAUDE_CODE_SKIP_ANTHROPIC_GOOGLE_CLOUD_AUTH",
	"CLAUDE_CODE_USE_GATEWAY",
	"ANTHROPIC_GATEWAY_BASE_URL",
	"CLAUDE_CODE_GATEWAY_BASE_URL",
	"CLAUDE_CODE_SKIP_GATEWAY_AUTH",
}

func isSubrouterEnvName(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	return strings.HasPrefix(upper, "SUBROUTER_")
}

func AuthStatusForPath(ctx context.Context, claudePath, instancePath string) (*AuthStatus, error) {
	if claudePath == "" {
		return nil, nil
	}
	if _, err := os.Stat(instancePath); err != nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, claudePath, "auth", "status")
	cmd.Env = EnvForConfigDir(instancePath)
	body, err := cmd.Output()
	if err != nil {
		return nil, nil
	}
	body = []byte(strings.TrimSpace(string(body)))
	if len(body) == 0 {
		return nil, nil
	}
	var status AuthStatus
	if err := json.Unmarshal(body, &status); err != nil {
		return nil, nil
	}
	return &status, nil
}

// ErrCredentialUnchecked marks a credential read that reached NO verdict: the
// store holding the credential did not answer. `security` was killed by a
// deadline or could not be started, the keychain refused, or the credentials
// file exists but could not be read. That is the opposite fact to "this
// profile has no access token", and every caller that acts on the difference
// tells them apart with errors.Is, never by reading a message.
//
// Measured on the laptop 2026-09-27/28, at sampled loads of 88 to 1009: the
// proxy scores the whole pool under ONE 5 s budget, a `security` read cut by
// that budget came back as "signal: killed", keychainCredential turned every
// vault failure into "no keychain credential", and the renewal
// reported a healthy account as `has no access token`. The proxy reads that
// text as an auth verdict: it zeroed the account's headroom, carried the zero
// into the next sweep as its seed, and scored the account evicted -- the one
// state that moves a warm session. Since PATCHES section 25 made a move stick,
// every false reading moved its sessions for good and cold-cached their
// prompts: 14 of the 15 moves committed in the first two hours after that
// deploy, off accounts with 13-75% of their week left.
//
// Only an answer is a verdict: `security` exit 44 or an empty item, a
// credentials file that does not exist, a stored credential with no access
// token -- and a credentials file the file system refuses outright
// (ErrCredentialUnavailable). Every other failure to read wraps this
// sentinel, and the proxy keeps the account's standing and the session's pin
// through it (sweepCut, refreshFailureIsTransient). The benefit of the doubt
// is bounded: a store that stays silent for credentialSilenceVerdictAfter
// (credentialHangVerdictAfter when `security` only ever hung) becomes
// ErrCredentialUnavailable too (observeCredentialRead), so an account that can
// never answer does not answer every turn with a 502 forever.
var ErrCredentialUnchecked = errors.New("credential not checked (the store did not answer)")

func credentialUnchecked(err error) error {
	return fmt.Errorf("%w: %w", ErrCredentialUnchecked, err)
}

// credentialLockFailure classifies a failure to take the lock of a login. It
// used to be returned raw, ahead of every
// classifier: a lock file the process could not open -- ENFILE, seen live on
// 2026-09-06 02:45 on eleven-alpha.credentials.lock, or a lock the daemon's
// user may not open -- was neither unchecked nor a verdict. The reload dropped
// the account, which the proxy reads as removed and moves every session on it
// (a false forced switch), while the pick path, finding the error neither
// transient nor cannot-serve, answered 503 on every turn and never evicted it
// (probed: 10 of 10 warm turns and 5 of 5 new sessions). It is classified the
// way readCredentialFile classifies the file: an errno the file system repeats
// until someone fixes the lock is a verdict (ErrCredentialUnavailable), any
// other is unchecked and bounded by observeCredentialRead, and a wait the
// caller's clock cut is an unchecked cut, which never counts. The path is
// dropped from the text for the reason readCredentialFile drops it.
func credentialLockFailure(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return credentialUnchecked(fmt.Errorf("wait for the lock of the Claude login: %w", err))
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	if credentialFileRefused(err) {
		return fmt.Errorf("%w: take the lock of the Claude login: %w", ErrCredentialUnavailable, err)
	}
	return credentialUnchecked(fmt.Errorf("take the lock of the Claude login: %w", err))
}

// systemKeychain is the process-wide credential-vault seam. Production code
// reaches the macOS keychain through it; tests swap in fakes so the
// keychain-backed paths run on every OS instead of only where `security`
// exists. Before the seam, Ubuntu CI executed none of this logic -- and the
// hex-mangled-payload brick (fixed by PATCHES §7) lived exactly here.
var systemKeychain keychain = defaultKeychain()

// keychain is the minimal vault surface the store needs. Items are addressed
// by (service, account) exactly as `security` addresses generic passwords.
type keychain interface {
	// available reports whether this platform has a vault at all. When it is
	// false the store behaves as the old runtime.GOOS checks did: reads find
	// nothing, deletes and pre-removal backups are no-ops, and writes fail
	// with the file-only error.
	available() bool
	// read returns an item's raw payload. found=false with a nil error means
	// the item is missing (`security` exit 44) or empty; a non-nil error means
	// the vault could not be asked (locked, denied, timed out), which callers
	// that must not mistake "unknown" for "absent" -- removal's credential
	// fingerprint -- report instead of skipping. Payloads pass through
	// verbatim, including the hex-printed form `security` emits for
	// non-printable data, which parseCredentialPayload undoes.
	read(ctx context.Context, service, account string) (payload []byte, found bool, err error)
	// delete removes an item; deleting a missing item is not an error.
	delete(ctx context.Context, service, account string) error
}

func defaultKeychain() keychain {
	if runtime.GOOS == "darwin" {
		return securityKeychain{}
	}
	return unavailableKeychain{}
}

// keychainService names the keychain item for one profile instance directory.
// The service string is shared with Claude Code itself, which reads and
// rewrites the same entry.
func keychainService(instancePath string) string {
	return "Claude Code-credentials-" + keychainHash(instancePath)
}

// securityKeychain shells out to macOS `security` (securityTool: by absolute
// path, /usr/bin/security, outside tests), preserving the exact invocations
// the store has always used.
type securityKeychain struct{}

func (securityKeychain) available() bool { return true }

// securityItemNotFound is the exit status `security` uses for a missing item.
const securityItemNotFound = 44

// securityReadTimeout bounds one `security find-generic-password`. A var so a
// test can let it fire without waiting five seconds.
var securityReadTimeout = 5 * time.Second

// errSecurityReadHung is a `security` read that ran out its own clock while
// the caller was still waiting. It deliberately does not wrap
// context.DeadlineExceeded, and its text carries no context error: a hang is
// the store not answering, which observeCredentialRead counts (against the
// longer hang bound), where a read the caller's clock cut is load and never
// counts. See read.
var errSecurityReadHung = errors.New("security find-generic-password did not answer")

// errSecurityReadNotRun is a `security` read that never got to answer, with
// neither clock fired: the process could not be started (fork EAGAIN or
// ENOMEM under a per-user process limit or memory pressure, a missing tool),
// it was killed by a signal nobody here sent (jetsam), or its output could not
// be read. None of that is the keychain refusing -- the keychain was never
// asked -- and a fork that fails for want of processes fails for every
// profile at once. So, like a hang, it counts against the hour
// (credentialHangVerdictAfter) and never takes the account out of new
// placements (CredentialStoreNotAnswering); only an exit status from a
// `security` that ran is a refusal and starts the quarter hour. Its text,
// like the hang's, carries the cause but wraps no context or file-system
// error. See read.
var errSecurityReadNotRun = errors.New("security find-generic-password did not run to an answer")

// securityNeverAnswered reports a read that got no answer from the keychain
// because `security` never gave one -- a hang or a read that never ran --
// rather than an answer the keychain refused with. observeCredentialRead gives
// a streak of only these the hour, not the quarter hour.
func securityNeverAnswered(err error) bool {
	return errors.Is(err, errSecurityReadHung) || errors.Is(err, errSecurityReadNotRun)
}

// securitySearchNotCreated is what `security` writes to stderr when it could
// not even create its keychain search: "SecKeychainSearchCreateFromAttributes:
// One or more parameters passed to a function were not valid." (-50). A shell
// left in a macOS login session that has ended (PATCHES §47: Superset's
// terminal daemon, or a tmux server, outliving a logout) has no security
// server to ask, and there `security` prints this line, then
// "SecKeychainSearchCopyNext: The specified item could not be found in the
// keychain.", and exits 44 -- the exit status and the words of the vault's
// answer that an item is missing, although no item was ever looked for.
const securitySearchNotCreated = "SecKeychainSearchCreateFromAttributes"

// securityCouldNotSearch reports `security` output that carries
// securitySearchNotCreated. It is checked before exit 44 and before "could
// not be found" are read as answers, because both follow it in that output.
//
// Today user.Current() fails first in such a shell (`user: unknown userid
// 502`), so the store never gets this far there. That shield is an accident:
// a $USER fallback for the lookup, or a caller that names the account itself,
// would turn every keychain-only profile into "has no access token" and every
// keychain delete into a success. This makes the store's own reading of the
// tool correct whatever runs before it.
func securityCouldNotSearch(output []byte) bool {
	return bytes.Contains(output, []byte(securitySearchNotCreated))
}

// securityReadFailure classifies a failed `security find-generic-password`
// run: nil for the vault's answer that the item is missing (exit 44), a cut
// for the caller's clock, errSecurityReadHung for this read's own clock,
// errSecurityReadNotRun for a `security` that never ran to an answer -- or
// ran but could not create its search (securityCouldNotSearch) -- and the
// exit itself for one that ran and refused. parent is the caller's context,
// ctx the read's own clock over it.
func securityReadFailure(parent, ctx context.Context, err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && securityCouldNotSearch(exitErr.Stderr) {
		// Not an answer, whatever the exit status says: the keychain was never
		// searched. It is bounded like a read that never ran
		// (securityNeverAnswered), not counted as a refusal: a session with no
		// security server fails every profile's read at once, exactly like a
		// fork that fails for want of processes.
		return fmt.Errorf("%w (%s failed, so no keychain search ran: %s; no security server answers in this login session)",
			errSecurityReadNotRun, securitySearchNotCreated, exitErr)
	}
	if errors.As(err, &exitErr) && exitErr.ExitCode() == securityItemNotFound {
		return nil
	}
	// A read a clock cut is not an answer, and it must not look like one.
	// When ctx ends, exec kills `security` and reports the kill ("signal:
	// killed"), which does NOT wrap the context error; the kill wins over
	// ctx.Err() in exec's own result. So the clocks are consulted here,
	// and the two clocks mean different things.
	//
	// The CALLER's clock is load. The proxy scores the whole pool under
	// one 5 s budget and a read late in the queue is cut by it; that was
	// every false `has no access token` of 2026-09-27/28. Name it, so
	// errors.Is(err, context.DeadlineExceeded) holds and the read neither
	// starts nor ends a silent streak. A pool budget always started before
	// this read's own clock, so its deadline is the earlier one and it,
	// not this read, is what fired.
	if parentErr := parent.Err(); parentErr != nil {
		return fmt.Errorf("security find-generic-password: %w (%v)", parentErr, err)
	}
	// This read's OWN clock, with the caller still waiting (a request
	// with no deadline, the reload's Background, the serial pre-read on
	// the 60 s sweep clock), is `security` not answering for five
	// seconds: a keychain blocked behind an unlock or access prompt
	// nobody is there to click, as well as a very slow host. It used to
	// be named a deadline too, so a keychain that hung on every read never
	// counted toward a verdict and stayed transient forever -- probed, 49
	// reads over four hours, still unchecked; every turn waited 5 s for a
	// 502 and new sessions kept landing on the account. It is
	// errSecurityReadHung now: it counts, against credentialHangVerdictAfter
	// rather than the quarter hour, because own-clock expiry is also what
	// a loaded Mac looks like (`security` writes killed on this same 5 s
	// under load, 2026-09-27 17:41-17:44). Only the exit status goes into
	// the text; err is ctx.Err() itself when the clock ran out before the
	// process started, and context text in a verdict would read as a cut.
	if ctx.Err() != nil {
		detail := "killed"
		if exitErr != nil {
			detail = exitErr.Error()
		}
		return fmt.Errorf("%w within %s (%s)", errSecurityReadHung, securityReadTimeout, detail)
	}
	// Neither clock fired. Only a `security` that ran and exited with a
	// status of its own (36 locked, 51 denied, ...) answered for the
	// keychain, and that is a refusal. Anything else -- it could not be
	// started, a signal nobody here sent ended it, its output could not
	// be read -- means the keychain was never asked, which is what a Mac
	// out of processes or memory looks like (errSecurityReadNotRun).
	if exitErr == nil || !exitErr.Exited() {
		return fmt.Errorf("%w (%v)", errSecurityReadNotRun, err)
	}
	return err
}

func (securityKeychain) read(ctx context.Context, service, account string) ([]byte, bool, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, securityReadTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, securityTool, "find-generic-password", "-s", service, "-a", account, "-w")
	body, err := cmd.Output()
	if err != nil {
		return nil, false, securityReadFailure(parent, ctx, err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, false, nil
	}
	return body, true, nil
}

func (securityKeychain) delete(ctx context.Context, service, account string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(
		ctx,
		securityTool,
		"delete-generic-password",
		"-s", service,
		"-a", account,
	).CombinedOutput()
	if securityCouldNotSearch(output) {
		// The search behind the delete could not be created, so nothing was
		// found or deleted -- yet the output goes on to say the item "could not
		// be found" (PATCHES §47). Reading that as an absent item reported a
		// delete that never happened as done: RemoveProfile would drop the
		// profile with its Keychain item still in place, and `sr claude move`
		// would believe the local copy gone after the upload.
		status := "exit status 0"
		if err != nil {
			status = securityStartFailure(err).Error()
		}
		return credentialUnchecked(fmt.Errorf("security delete-generic-password: %s failed, so no keychain search ran (%s); "+
			"no security server answers in this login session, and nothing was deleted", securitySearchNotCreated, status))
	}
	if err == nil || strings.Contains(strings.ToLower(string(output)), "could not be found") {
		return nil
	}
	return securityStartFailure(err)
}

// unavailableKeychain stands in on every platform without a supported vault.
type unavailableKeychain struct{}

func (unavailableKeychain) available() bool { return false }

func (unavailableKeychain) read(context.Context, string, string) ([]byte, bool, error) {
	return nil, false, nil
}

func (unavailableKeychain) delete(context.Context, string, string) error { return nil }

// keychainCredentialIsFresher chooses between the file and the item of one
// folder. A setup token's year says nothing beside a login that can be renewed,
// so that one wins. A tie goes to the file.
func keychainCredentialIsFresher(file, keychain *CredentialInfo) bool {
	if keychain == nil || keychain.AccessToken == "" {
		return false
	}
	if file == nil || file.AccessToken == "" {
		return true
	}
	if file.LongLived() != keychain.LongLived() {
		return !keychain.LongLived()
	}
	// A renewal keeps the date on which a login ends, so two dates are two
	// sign-ins, and the later one ends later.
	if a, b := file.RefreshTokenExpiresAt, keychain.RefreshTokenExpiresAt; a != b && a != 0 && b != 0 {
		return b > a
	}
	return keychain.ExpiresAt > file.ExpiresAt
}

// keychainCredential reads the keychain item for exactly instancePath. Only
// the vault's answer that the item is missing or empty (found=false, nil)
// means "no keychain credential". A vault that could not be asked returns
// ErrCredentialUnchecked. It used to read as "no keychain credential" as well,
// and that alone produced every false `has no access token` of 2026-09-27/28
// (see ErrCredentialUnchecked).
func (s Store) keychainCredential(ctx context.Context, instancePath string) (*CredentialInfo, error) {
	if !systemKeychain.available() {
		return nil, nil
	}
	u, err := user.Current()
	if err != nil {
		return nil, credentialUnchecked(fmt.Errorf("resolve current user for Claude Keychain lookup: %w", err))
	}
	body, found, err := systemKeychain.read(ctx, keychainService(instancePath), u.Username)
	if err != nil {
		return nil, credentialUnchecked(fmt.Errorf("read Claude credential from keychain: %w", err))
	}
	if !found {
		return nil, nil
	}
	return parseCredentialPayload(body, "keychain")
}

// readCredentialFile reads the profile's .credentials.json. A file that does
// not exist is an answer (no file credential). So is a refusal the file system
// will repeat on every retry -- EACCES, EPERM, EISDIR, ENOTDIR, ELOOP -- and
// it returns ErrCredentialUnavailable: the account cannot serve until someone
// fixes the file (credentialFileRefused). Any other read failure -- EMFILE or
// EIO under load -- is not an answer, and returns ErrCredentialUnchecked
// instead of posing as absence, which on a vault-less host (the box) is "has
// no access token". A file that reads but will not parse keeps its old
// meaning (no file credential), unchanged.
//
// settled is false for a login that lies beside its file (fsutil.Newest).
func readCredentialFile(instancePath string) (credential *CredentialInfo, settled bool, err error) {
	body, at, err := fsutil.Newest(loginPath(instancePath), loginBodyVersion)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		// The path is dropped from the message: the proxy still string-matches
		// "401"/"403" as auth failures, and an instance path may hold digits.
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		if credentialFileRefused(err) {
			return nil, false, fmt.Errorf("%w: read Claude credentials file: %w", ErrCredentialUnavailable, err)
		}
		return nil, false, credentialUnchecked(fmt.Errorf("read Claude credentials file: %w", err))
	}
	credential, err = parseCredentialPayload(body, "credentials file")
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrCredentialUnavailable, err)
	}
	return credential, credential != nil && at == loginPath(instancePath), nil
}

// parseCredentialPayload decodes a stored credential blob. source names where
// the blob came from, and appears in the decode error along with a redacted
// summary of the payload's shape: a decode failure is otherwise indistinguishable
// between a keychain wrapper, a partial write, and a corrupt file.
func parseCredentialPayload(body []byte, source string) (*CredentialInfo, error) {
	credential, err := decodeCredentialPayload(body)
	if err == nil {
		return credential, nil
	}
	// Claude Code may store the credential as generic-password data instead of
	// a string. On macOS, `security ... -w` renders that data as hexadecimal
	// text. Accept that representation only for keychain reads and only when
	// the complete decoded value is itself a valid credential payload.
	if source == "keychain" {
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 && len(trimmed)%2 == 0 {
			decoded := make([]byte, hex.DecodedLen(len(trimmed)))
			if _, decodeErr := hex.Decode(decoded, trimmed); decodeErr == nil {
				if credential, decodeErr := decodeCredentialPayload(decoded); decodeErr == nil {
					return credential, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("%s from %s (%s): %w", unreadableCredentialPhrase, source, describeCredentialPayload(body, err), err)
}

func decodeCredentialPayload(body []byte) (*CredentialInfo, error) {
	var beside, more map[string]json.RawMessage
	var credential *CredentialInfo
	if err := json.Unmarshal(body, &beside); err != nil {
		return nil, err
	}
	login := beside["claudeAiOauth"]
	if len(login) == 0 {
		return nil, nil
	}
	if err := errors.Join(json.Unmarshal(login, &credential), json.Unmarshal(login, &more)); err != nil || credential == nil {
		return nil, err
	}
	credential.more, credential.beside = more, beside
	return credential, nil
}

// credentialPayload is the login's file. A field that this program does not
// know is written back as it was read.
func credentialPayload(credential CredentialInfo) ([]byte, error) {
	known, err := json.Marshal(credential)
	if err != nil {
		return nil, err
	}
	login := map[string]json.RawMessage{}
	maps.Copy(login, credential.more)
	for _, name := range credentialFields {
		delete(login, name)
	}
	if err := json.Unmarshal(known, &login); err != nil {
		return nil, err
	}
	file := map[string]any{}
	for name, value := range credential.beside {
		file[name] = value
	}
	file["claudeAiOauth"] = login
	body, err := json.MarshalIndent(file, "", "  ")
	return append(body, '\n'), err
}

var credentialFields = []string{"accessToken", "refreshToken", "subscriptionType", "rateLimitTier", "expiresAt", "refreshTokenExpiresAt", "scopes"}

func credentialExpired(credential *CredentialInfo, skew time.Duration) bool {
	return credentialExpiredAt(credential, skew, time.Now())
}

func credentialExpiredAt(credential *CredentialInfo, skew time.Duration, now time.Time) bool {
	if credential == nil || credential.ExpiresAt <= 0 {
		return false
	}
	expiresAt := time.UnixMilli(credential.ExpiresAt)
	return !now.Add(skew).Before(expiresAt)
}

func RefreshCredential(ctx context.Context, client *http.Client, credential CredentialInfo) (CredentialInfo, error) {
	if credential.RefreshToken == "" {
		return credential, nil
	}
	if client == nil {
		client = http.DefaultClient
	}
	payload := map[string]string{
		"client_id":     oauthClientID,
		"grant_type":    "refresh_token",
		"refresh_token": credential.RefreshToken,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return credential, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthTokenURL, bytes.NewReader(body))
	if err != nil {
		return credential, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-beta", oauthBetaHeader)
	res, answer, err := accounts.Exchange(ctx, client, req)
	if err != nil {
		return credential, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return credential, fmt.Errorf("Claude OAuth refresh failed: %s: %s", res.Status, strings.TrimSpace(string(answer)))
	}
	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		// any: whatever this holds, decoding must not fail and lose the
		// rotated tokens beside it.
		LoginEndsIn any `json:"refresh_token_expires_in"`
	}
	if err := json.Unmarshal(answer, &refreshed); err != nil {
		return credential, err
	}
	if refreshed.AccessToken == "" {
		return credential, fmt.Errorf("Claude OAuth refresh response missing access_token")
	}
	credential.AccessToken = refreshed.AccessToken
	if refreshed.RefreshToken != "" {
		credential.RefreshToken = refreshed.RefreshToken
	}
	if refreshed.ExpiresIn > 0 {
		credential.ExpiresAt = time.Now().Add(time.Duration(refreshed.ExpiresIn) * time.Second).UnixMilli()
	}
	// A refresh does not extend a login, so it never moves a date it has.
	if seconds, ok := refreshed.LoginEndsIn.(float64); ok && seconds > 0 && credential.RefreshTokenExpiresAt == 0 {
		credential.RefreshTokenExpiresAt = time.Now().Add(time.Duration(seconds) * time.Second).UnixMilli()
	}
	return credential, nil
}

// loginClearedByClaudeCode reports a stored login with neither token: what
// Claude Code leaves when the provider refuses its refresh token
// (invalid_grant). It rewrites the login with an empty access token, an empty
// refresh token and no expiry, and keeps the rest (PATCHES §129).
func loginClearedByClaudeCode(credential *CredentialInfo) bool {
	return credential != nil && credential.AccessToken == "" && credential.RefreshToken == ""
}

const clearedLoginLog = "Claude profile's login has no tokens: Claude Code clears a login whose refresh token the provider refused; it needs a new login"

// noAccessTokenError is the refusal of a profile whose store holds no access
// token. A login Claude Code cleared is named, and logged, as a login that
// needs signing in again. The text keeps "has no access token", which the
// proxy reads as an account that cannot serve.
func noAccessTokenError(name string, credential *CredentialInfo) error {
	if !loginClearedByClaudeCode(credential) {
		return fmt.Errorf("Claude profile %q has no access token", name)
	}
	slog.Error(clearedLoginLog, "profile", name, "do", "sr claude addr "+name)
	return fmt.Errorf("Claude profile %q has no access token: its login was cleared, as Claude Code does when the provider refuses the refresh token, and it needs a new login", name)
}

func profileAccount(profile Profile, configDir string, credential *CredentialInfo) (accounts.Account, bool) {
	if credential == nil || credential.AccessToken == "" {
		return accounts.Account{}, false
	}
	account := uncheckedProfileAccount(profile, configDir)
	account.Token = credential.AccessToken
	account.CredentialVersion = accountpkg.OAuthCredentialVersion(
		credential.AccessToken, credential.RefreshToken,
	)
	return account, true
}

// uncheckedProfileAccount is a profile's listing with no credential in it: the
// daemon's entry for a profile whose read got no answer and that it has no
// earlier listing of (ListAccountsKeeping). It carries no token on purpose.
// Every path that serves or measures a Claude OAuth account refreshes it
// through the store first (AccountRef.Refresh -> RefreshCredentialIfExpired),
// which reads the credential and returns the real account -- or, while the
// store still does not answer, an unchecked error the proxy treats as
// transient -- so an empty token never reaches an upstream, and the first read
// that answers replaces this entry with the real one.
func uncheckedProfileAccount(profile Profile, configDir string) accounts.Account {
	addedAt, _ := time.Parse(time.RFC3339, profile.CreatedAt)
	email := ""
	if strings.Contains(profile.Name, "@") {
		email = profile.Name
	}
	return accounts.Account{
		ID:       profile.Name,
		Provider: accounts.ProviderClaude,
		AuthMode: accounts.AuthModeOAuth,
		Label:    profile.Name,
		Email:    email,
		AddedAt:  addedAt,
		Source:   configDir,
	}
}

func keychainHash(instancePath string) string {
	sum := sha256.Sum256([]byte(instancePath))
	return hex.EncodeToString(sum[:])[:8]
}

// UsageThrottleError preserves the provider's requested retry deadline so
// quota collectors can stop querying an already-throttled endpoint. It is
// intentionally limited to telemetry; ordinary model-request routing is
// managed separately.
type UsageThrottleError struct {
	Status  string
	RetryAt time.Time
	Windows []accounts.UsageWindow
}

func (e *UsageThrottleError) Error() string { return "usage fetch failed: " + e.Status }

const usageThrottleFallbackWait = 5 * time.Minute

func usageThrottleRetryAt(raw string, now time.Time) time.Time {
	raw = strings.TrimSpace(raw)
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds > 0 {
		// Bound the arithmetic while preserving long provider holds.
		if seconds < int64((30*24*time.Hour)/time.Second) {
			return now.Add(time.Duration(seconds) * time.Second)
		}
		return now.Add(30 * 24 * time.Hour)
	}
	if deadline, err := http.ParseTime(raw); err == nil && deadline.After(now) {
		maxDeadline := now.Add(30 * 24 * time.Hour)
		if deadline.After(maxDeadline) {
			return maxDeadline
		}
		return deadline
	}
	// Retry-After: 0 and absent/malformed hints do not mean that a
	// saturated usage endpoint has recovered. Give its budget room to clear.
	return now.Add(usageThrottleFallbackWait)
}

// UsageScopeError means the token lacks the scope the usage endpoint requires.
// A setup token carries only user:inference, so for it this is permanent: no
// later call with the same token can succeed. Its message matches the generic
// usage failure so existing error classification is unchanged.
type UsageScopeError struct {
	Status string
}

func (e *UsageScopeError) Error() string {
	return "usage fetch failed: " + e.Status
}

func FetchUsage(ctx context.Context, client *http.Client, accessToken string) (*UsageResponse, error) {
	if accessToken == "" {
		return nil, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, usageURL+usageReadQuery, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("anthropic-beta", oauthBetaHeader)
	req.Header.Set("Content-Type", "application/json")
	// Claude Code's identity: Anthropic grades reset eligibility by surface
	// and CLI version, and a Go default User-Agent is neither (PATCHES §46).
	req.Header.Set("User-Agent", ResetClientUserAgent)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		now := time.Now()
		return nil, &UsageThrottleError{
			Status:  res.Status,
			RetryAt: usageThrottleRetryAt(res.Header.Get("Retry-After"), now),
			Windows: usageWindowsFromFableHeaders(res.Header, now),
		}
	}
	if res.StatusCode == http.StatusForbidden {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 8<<10))
		if bytes.Contains(body, []byte("oauth_scope_insufficient")) {
			return nil, &UsageScopeError{Status: res.Status}
		}
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("usage fetch failed: %s", res.Status)
	}
	var usage UsageResponse
	if err := json.NewDecoder(res.Body).Decode(&usage); err != nil {
		return nil, err
	}
	return &usage, nil
}

// FetchFableUsageWindows probes the Messages API because Anthropic's OAuth
// usage endpoint often omits the hidden Fable/OAuth-app weekly bucket. The
// response headers are the authoritative source for that bucket.
func FetchFableUsageWindows(ctx context.Context, client *http.Client, accessToken string) ([]accounts.UsageWindow, error) {
	if accessToken == "" {
		return nil, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	// The probe must look like Claude Code: Anthropic rejects subscription
	// OAuth Messages calls that lack the Claude Code system prompt, beta tag,
	// and client identity with a headerless 429 rate_limit_error regardless of
	// quota (observed live 2026-07-04: a fresh Max 20x account with 0.0
	// utilization 429'd the bare probe but answered 200 with unified headers,
	// including 7d_oi, once the request carried the Claude Code shape).
	result, err := FableProbe(ctx, client, accessToken)
	if err != nil {
		return nil, err
	}
	if len(result.Windows) > 0 {
		return result.Windows, nil
	}
	// A headerless 429 is a transient burst or bot-shape rejection, never an
	// authoritative quota signal (the taxonomy that governs the proxy's own
	// exhaustion marking). Synthesizing 100% here falsely cooked every
	// account's fable pool and pushed all Fable traffic to Bedrock/API key.
	// Return no windows so the caller keeps the last known state.
	if result.Failure != nil {
		return nil, result.Failure
	}
	return nil, nil
}

// FableProbeResult is one Messages probe answer. Failure is set for a 401,
// and for a 403 whose body is a credential death (see
// ClassifyCredentialDeath); other statuses keep the probe's historical
// "no windows, no error" meaning.
type FableProbeResult struct {
	StatusCode int
	Windows    []accounts.UsageWindow
	// CreditsRequired: the plan has no Fable, which says nothing about the
	// account's other models.
	CreditsRequired bool
	Failure         *ProbeError
	// quotaHeaders is set when the answer carried anthropic-ratelimit-unified-*
	// headers, which only an authenticated credential gets.
	quotaHeaders bool
}

// Alive reports whether the Messages API accepted this credential: a 2xx,
// or a 429 that carries the account's unified quota headers. A headerless
// 429 can come from an edge limit before authentication, so it proves
// nothing.
func (r FableProbeResult) Alive() bool {
	return (r.StatusCode >= 200 && r.StatusCode < 300) ||
		(r.StatusCode == http.StatusTooManyRequests && r.quotaHeaders)
}

func hasUnifiedQuotaHeaders(header http.Header) bool {
	for key := range header {
		if strings.HasPrefix(strings.ToLower(key), "anthropic-ratelimit-unified-") {
			return true
		}
	}
	return false
}

// FableProbe sends the Claude Code shaped Messages probe and reports its
// status, its quota headers, and the provider's error envelope on failure.
func FableProbe(ctx context.Context, client *http.Client, accessToken string) (FableProbeResult, error) {
	return messagesUsageProbe(ctx, client, accessToken, FableModel)
}

// PrimaryUsageProbe is FableProbe on a model that every plan has.
func PrimaryUsageProbe(ctx context.Context, client *http.Client, accessToken string) (FableProbeResult, error) {
	return messagesUsageProbe(ctx, client, accessToken, primaryUsageModel)
}

func messagesUsageProbe(ctx context.Context, client *http.Client, accessToken, model string) (FableProbeResult, error) {
	if accessToken == "" {
		return FableProbeResult{}, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := newMessagesProbeRequest(ctx, accessToken, model)
	if err != nil {
		return FableProbeResult{}, err
	}
	res, err := client.Do(req)
	if err != nil {
		return FableProbeResult{}, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	result := FableProbeResult{
		StatusCode: res.StatusCode, Windows: usageWindowsFromFableHeaders(res.Header, time.Now()),
		quotaHeaders: hasUnifiedQuotaHeaders(res.Header),
	}
	if res.StatusCode == http.StatusTooManyRequests {
		var rejection struct {
			Error struct {
				Type    string `json:"type"`
				Details struct {
					Code string `json:"error_code"`
				} `json:"details"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &rejection) == nil {
			result.CreditsRequired = rejection.Error.Type == "rate_limit_error" && rejection.Error.Details.Code == "credits_required"
		}
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		failure := NewProbeError(res.StatusCode, res.Status, res.Header, body)
		if res.StatusCode == http.StatusUnauthorized || ClassifyCredentialDeath(res.StatusCode, failure.ErrorType, failure.Message) != "" {
			result.Failure = failure
		}
	}
	return result, nil
}

// WithUnusedFableWindow is the null-means-unused fallback for the Fable
// meter: a non-empty window set with no Fable window gains one at 0% used.
// Callers apply it only after the probe declined to supply a real one. Beyond
// Fable routing, this window carries scheduling weight: it is how the
// scheduler recognizes a Claude-family account (Opus and Sonnet publish no
// placeholder pool to do it). Without it the account would lose the Fable
// reservation on its non-Fable weekly headroom when that is on (PATCHES §57),
// and so be over-ranked, would be ranked on 5h expiry pressure, and, with no
// `five_hour` reading, would be scored weekly-only, with its week floored as
// if it were a 5h window (PATCHES §62). The daemon and `sr status` both apply
// it so they score an account alike.
func WithUnusedFableWindow(windows []accounts.UsageWindow) []accounts.UsageWindow {
	if len(windows) == 0 {
		return windows
	}
	for _, window := range windows {
		if window.Name == FableWindowName {
			return windows
		}
	}
	return append(windows, accounts.UsageWindow{
		Name:               FableWindowName,
		LimitWindowSeconds: int64(7 * 24 * 60 * 60),
		Feature:            FableFeature,
	})
}

func usageWindowsFromFableHeaders(header http.Header, now time.Time) []accounts.UsageWindow {
	const (
		fiveHourSeconds = int64(5 * 60 * 60)
		sevenDaySeconds = int64(7 * 24 * 60 * 60)
	)
	var windows []accounts.UsageWindow
	add := func(prefix, name string, windowSeconds int64, feature string) {
		status := strings.ToLower(strings.TrimSpace(header.Get("anthropic-ratelimit-unified-" + prefix + "-status")))
		rawUtil := strings.TrimSpace(header.Get("anthropic-ratelimit-unified-" + prefix + "-utilization"))
		rawReset := strings.TrimSpace(header.Get("anthropic-ratelimit-unified-" + prefix + "-reset"))
		if status == "" && rawUtil == "" && rawReset == "" {
			return
		}
		used, utilizationOK := parseFableUtilization(rawUtil)
		if !utilizationOK && status != "rejected" {
			// A status or reset header without a valid utilization is not a
			// quota observation. Treating it as zero used would advertise 100%
			// availability and can route into an unknown pool.
			return
		}
		if status == "rejected" && used < 100 {
			used = 100
		}
		window := accounts.UsageWindow{
			Name:               name,
			UsedPercent:        used,
			LimitWindowSeconds: windowSeconds,
			Feature:            feature,
		}
		if rawReset != "" {
			if epoch, err := strconv.ParseInt(rawReset, 10, 64); err == nil && epoch > 0 {
				window.ResetAt = time.Unix(epoch, 0)
				seconds := int64(window.ResetAt.Sub(now).Seconds())
				if seconds < 0 {
					seconds = 0
				}
				window.ResetAfterSeconds = seconds
			}
		}
		windows = append(windows, window)
	}
	add("5h", "5h", fiveHourSeconds, "")
	add("7d", "7d", sevenDaySeconds, "")
	add("7d_oi", FableWindowName, sevenDaySeconds, FableFeature)
	add("7d_opus", "opus-weekly", sevenDaySeconds, "claude-opus")
	add("7d_sonnet", "sonnet-weekly", sevenDaySeconds, "claude-sonnet")
	return windows
}

// claudeUserConfigEntries are the user's own Claude skills, subagents,
// commands, memory file and key bindings (upstream #441). They hold no
// credentials or routing, so a proxy config home links them to the user's
// real Claude home instead of starting without them: `sr claude proxy` homes
// (claude-proxy/<hash>) otherwise ran with none of the user's skills or
// CLAUDE.md. settings.json is deliberately absent: launches carry it in the
// private --settings file with routing keys and credential sources removed
// (withClaudeUserSettings), which a linked file would bypass. .claude.json is
// absent too; it holds the proxy home's own login and onboarding state.
var claudeUserConfigEntries = []string{
	"CLAUDE.md",
	"skills",
	"agents",
	"commands",
	"keybindings.json",
}

// ShareUserConfigDir links the user's Claude configuration entries into a
// proxy config home. It is only for proxy homes: a profile directory is a
// login a user may launch and customize directly, so it is left as it is.
//
// An entry is linked when the user has it and the proxy home has nothing
// there, or only an empty directory (which is kept beside the link with a
// .subrouter-local suffix, in case something was about to use it). Anything
// else in the proxy home -- a file, a populated directory, a link to anywhere
// -- is left alone, so a choice made inside a proxy session survives.
func (s Store) ShareUserConfigDir(configDir string) error {
	if strings.TrimSpace(s.SharedStateDir) == "" {
		return nil
	}
	var errs []error
	for _, name := range claudeUserConfigEntries {
		if err := shareUserConfigEntry(configDir, s.SharedStateDir, name); err != nil {
			errs = append(errs, fmt.Errorf("share %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func shareUserConfigEntry(configDir, userDir, name string) error {
	target := filepath.Join(userDir, name)
	if _, err := os.Stat(target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	link := filepath.Join(configDir, name)
	info, err := os.Lstat(link)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return os.Symlink(target, link)
	case err != nil:
		return err
	case info.Mode()&os.ModeSymlink != 0:
		return nil // already linked, possibly to the user's own choice
	case !info.IsDir():
		return nil // a file the proxy home owns
	}
	if entries, err := os.ReadDir(link); err != nil || len(entries) != 0 {
		return err // a populated directory the proxy home owns
	}
	if err := os.Rename(link, link+".subrouter-local"); err != nil {
		return err
	}
	return os.Symlink(target, link)
}

// parseFableUtilization accepts Anthropic's current fractional header form
// (0..1) and the percentage form used by some gateway responses (0..100).
// Invalid, non-finite, and out-of-range values are unknown rather than zero.
func parseFableUtilization(raw string) (float64, bool) {
	if strings.TrimSpace(raw) == "" {
		return 0, false
	}
	parsed, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 || parsed > 100 {
		return 0, false
	}
	// Anthropic reports unified utilization as a fraction in [0, 1].
	// Some intermediaries also emit percentage values in (1, 100]; retain
	// those for compatibility. In particular, a bare "1" must be treated as
	// FULL utilization, not 1%: underestimating an exhausted bucket would
	// route requests into an account that cannot serve them.
	if parsed <= 1 {
		parsed *= 100
	}
	return parsed, true
}

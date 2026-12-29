package accounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/storepath"
)

type CodexStore struct {
	Dir                   string
	DisableActiveAuthSync bool
	RequireIsolatedOAuth  bool
}

// waitForStoredAccount takes the lock of one login. Its name is an older
// worker's too. A renewed login that could not be put in its record's place
// gets there now.
func (s CodexStore) waitForStoredAccount(ctx context.Context, email string) (*fsutil.Lock, error) {
	lock, err := fsutil.LockFile(ctx, filepath.Join(s.Dir, "."+accountLockFilename(email)+".lock"))
	if err != nil {
		return nil, err
	}
	if err := fsutil.FinishReplace((StoredCodexAccount{Email: email}).SourcePath(s), codexRecordVersion); err != nil {
		slog.Warn("a renewed Codex login is still beside its record", "account", email, "error", err)
	}
	return lock, nil
}

func (s CodexStore) lockStoredAccount(email string) (*fsutil.Lock, error) {
	return s.waitForStoredAccount(context.Background(), email)
}

type StorageKeyCollisionError struct {
	Identifier         string
	ExistingIdentifier string
}

func (e *StorageKeyCollisionError) Error() string {
	return fmt.Sprintf("account identifier %q collides with stored account %q", e.Identifier, e.ExistingIdentifier)
}

type StoredCodexAccount struct {
	// Email is the durable account key, including legacy emails and provider
	// aliases. For Codex OAuth, LoginEmail returns the actual sign-in email.
	Email                 string                     `json:"email"`
	Label                 string                     `json:"label,omitempty"`
	Provider              Provider                   `json:"provider,omitempty"`
	OAuthCredentialOrigin CodexOAuthCredentialOrigin `json:"oauthCredentialOrigin,omitempty"`
	AddedAt               string                     `json:"addedAt"`
	Auth                  CodexAuthFile              `json:"auth"`
	ProjectID             string                     `json:"projectId,omitempty"`
	ProjectName           string                     `json:"projectName,omitempty"`
	AdminKeyLabel         string                     `json:"adminKeyLabel,omitempty"`
	Breadcrumbs           []CodexAuthBreadcrumb      `json:"breadcrumbs,omitempty"`
	// Batch is the migration that brought the account (codex_batch.go).
	Batch string `json:"migrationBatchId,omitempty"`
}

type CodexOAuthCredentialOrigin string

const (
	CodexOAuthOriginInteractiveImport   CodexOAuthCredentialOrigin = "interactive-import"
	CodexOAuthOriginIsolatedServerLogin CodexOAuthCredentialOrigin = "isolated-server-login"
	CodexOAuthOriginServerAttested      CodexOAuthCredentialOrigin = "server-attested-transfer"
)

type CodexAuthFile struct {
	Tokens         *CodexTokens         `json:"tokens,omitempty"`
	LastRefresh    string               `json:"last_refresh,omitempty"`
	AuthMode       string               `json:"auth_mode,omitempty"`
	OpenAIAPIKey   string               `json:"OPENAI_API_KEY,omitempty"`
	RefreshFailure *CodexRefreshFailure `json:"refresh_failure,omitempty"`
}

type CodexTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	AccountID    string `json:"account_id,omitempty"`
}

type CodexRefreshFailure struct {
	At              string `json:"at"`
	StatusCode      int    `json:"status_code,omitempty"`
	ProviderType    string `json:"provider_type,omitempty"`
	ProviderCode    string `json:"provider_code,omitempty"`
	ProviderMessage string `json:"provider_message,omitempty"`
}

type CodexAuthBreadcrumb struct {
	At                 string `json:"at"`
	Event              string `json:"event"`
	Source             string `json:"source,omitempty"`
	Reason             string `json:"reason,omitempty"`
	Host               string `json:"host,omitempty"`
	PID                int    `json:"pid,omitempty"`
	PPID               int    `json:"ppid,omitempty"`
	Executable         string `json:"executable,omitempty"`
	WorkingDir         string `json:"working_dir,omitempty"`
	StoreDir           string `json:"store_dir,omitempty"`
	SourcePath         string `json:"source_path,omitempty"`
	Force              bool   `json:"force"`
	LastRefresh        string `json:"last_refresh,omitempty"`
	AccessExp          string `json:"access_exp,omitempty"`
	AccessExpired      bool   `json:"access_expired"`
	AccessFP           string `json:"access_fp,omitempty"`
	RefreshFP          string `json:"refresh_fp,omitempty"`
	AccountID          string `json:"account_id,omitempty"`
	OldAccessExp       string `json:"old_access_exp,omitempty"`
	OldAccessFP        string `json:"old_access_fp,omitempty"`
	OldRefreshFP       string `json:"old_refresh_fp,omitempty"`
	OldAccountID       string `json:"old_account_id,omitempty"`
	NewAccessExp       string `json:"new_access_exp,omitempty"`
	NewAccessFP        string `json:"new_access_fp,omitempty"`
	NewRefreshFP       string `json:"new_refresh_fp,omitempty"`
	NewAccountID       string `json:"new_account_id,omitempty"`
	RecoveredAccessExp string `json:"recovered_access_exp,omitempty"`
	RecoveredAccessFP  string `json:"recovered_access_fp,omitempty"`
	RecoveredRefreshFP string `json:"recovered_refresh_fp,omitempty"`
	RecoveredAccountID string `json:"recovered_account_id,omitempty"`
	StatusCode         int    `json:"status_code,omitempty"`
	ProviderType       string `json:"provider_type,omitempty"`
	ProviderCode       string `json:"provider_code,omitempty"`
	ProviderMessage    string `json:"provider_message,omitempty"`
}

func DefaultCodexStore() CodexStore {
	return CodexStore{Dir: filepath.Join(storepath.CodexDir(), "accounts")}
}

// DefaultCodexStoreForReadOnlyInspection resolves the same effective source as
// DefaultCodexStore's best-effort legacy migration without copying any state.
func DefaultCodexStoreForReadOnlyInspection() CodexStore {
	return CodexStoreForStateRootReadOnlyInspection(storepath.StateDir())
}

// CodexStoreForStateRootReadOnlyInspection resolves the effective account
// source for an explicit state root without performing legacy migration.
func CodexStoreForStateRootReadOnlyInspection(stateRoot string) CodexStore {
	return CodexStore{Dir: filepath.Join(storepath.CodexDirForStateRootReadOnlyInspection(stateRoot), "accounts")}
}

func (s CodexStore) StoreDir() string {
	return filepath.Dir(s.Dir)
}

func (s CodexStore) List() ([]Account, error) {
	stored, err := s.ListStored()
	if err != nil {
		return nil, err
	}
	accounts := make([]Account, 0, len(stored))
	for _, item := range stored {
		account, ok := item.toAccount(item.SourcePath(s))
		if ok {
			accounts = append(accounts, account)
		}
	}
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].ID < accounts[j].ID
	})
	return accounts, nil
}

// ListStored reads the records without creating a lock file. Writers publish
// each file atomically.
func (s CodexStore) ListStored() ([]StoredCodexAccount, error) {
	stored, _, err := s.readStored()
	return stored, err
}

// ListStoredStrict is ListStored for a caller that compares or moves
// a whole store: one record that cannot be read is an error.
func (s CodexStore) ListStoredStrict() ([]StoredCodexAccount, error) {
	stored, unreadable, err := s.readStored()
	for _, record := range unreadable {
		err = errors.Join(err, record)
	}
	return stored, err
}

// Unreadable names the records that the listings leave out because they
// cannot be read. Each costs its own account and no other.
func (s CodexStore) Unreadable() []*UnreadableRecordError {
	_, unreadable, _ := s.readStored()
	return unreadable
}

// ErrCredentialUnavailable marks a login that cannot serve until something on
// this machine is put right. The provider has said nothing about it.
var ErrCredentialUnavailable = errors.New("the login is not available")

// UnreadableRecordError is a record that cannot be read. Nothing deletes the
// file, or writes over it: a sign-in to its account sets it aside.
type UnreadableRecordError struct {
	Path string
	// Login is the email that is still legible in the file, else its name.
	Login string
	Err   error
}

func (e *UnreadableRecordError) Error() string {
	return fmt.Sprintf("the login of %s cannot be read from %s (%v)", e.Login, e.Path, e.Err)
}

func (e *UnreadableRecordError) Unwrap() []error { return []error{ErrCredentialUnavailable, e.Err} }

// tokenPart and emailClaim find whose login a file is that no longer parses:
// its tokens name the account, and half of one often still does.
var (
	tokenPart  = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+`)
	emailClaim = regexp.MustCompile(`"email":\s*"([^"]+)"`)
)

// ID is what the account is called where its record can be read, or close to
// it: some characters of a name are others in its file's.
func (e *UnreadableRecordError) ID() string {
	return strings.TrimSuffix(filepath.Base(e.Path), ".json")
}

func (e *UnreadableRecordError) AuthMode() AuthMode {
	if strings.HasPrefix(e.ID(), "apikey_") {
		return AuthModeAPIKey
	}
	return AuthModeOAuth
}

func unreadableRecord(path string, body []byte, err error) *UnreadableRecordError {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	record := &UnreadableRecordError{Path: path, Err: err}
	record.Login = record.ID()
	for _, part := range tokenPart.FindAll(body, -1) {
		claims, _ := base64.RawURLEncoding.DecodeString(string(part[:len(part)/4*4]))
		if email := emailClaim.FindSubmatch(claims); email != nil {
			record.Login = string(email[1])
		}
	}
	return record
}

// readRecord reads one file of the store. A file that is not there is
// os.ErrNotExist, and any other failure an UnreadableRecordError.
func readRecord(path string) (stored StoredCodexAccount, err error) {
	body, _, err := fsutil.Newest(path, codexRecordVersion)
	if errors.Is(err, os.ErrNotExist) {
		return stored, err
	}
	if err == nil {
		err = json.Unmarshal(body, &stored)
	}
	if err != nil {
		return StoredCodexAccount{}, unreadableRecord(path, body, err)
	}
	return stored, nil
}

// ClaudeCostStateFile lies among the records and is not one.
const ClaudeCostStateFile = "claude-cost-state.json"

// readStored is the records that count, without those that wait for their batch.
func (s CodexStore) readStored() (accounts []StoredCodexAccount, unreadable []*UnreadableRecordError, err error) {
	accounts, unreadable, err = s.readAll()
	return slices.DeleteFunc(accounts, s.waits), unreadable, err
}

func (s CodexStore) readAll() (accounts []StoredCodexAccount, unreadable []*UnreadableRecordError, err error) {
	files, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	accounts = make([]StoredCodexAccount, 0, len(files))
	for _, file := range files {
		if strings.HasPrefix(file.Name(), ".") || !strings.HasSuffix(file.Name(), ".json") || file.Name() == ClaudeCostStateFile {
			continue
		}
		path := filepath.Join(s.Dir, file.Name())
		stored, err := readRecord(path)
		var bad *UnreadableRecordError
		switch {
		case errors.As(err, &bad):
			unreadable = append(unreadable, bad)
		case err == nil && strings.TrimSpace(stored.Email) != "":
			accounts = append(accounts, stored)
		}
	}
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].Email < accounts[j].Email
	})
	return accounts, unreadable, nil
}

func (a StoredCodexAccount) SourcePath(s CodexStore) string {
	// Before workspace identifiers, punctuation was replaced with underscores.
	// Keep an existing record at that path, but do not adopt another alias.
	if emailToFilename(a.Email) != legacyEmailToFilename(a.Email) {
		legacyPath := filepath.Join(s.Dir, legacyEmailToFilename(a.Email))
		if body, err := os.ReadFile(legacyPath); err == nil {
			var legacy StoredCodexAccount
			if json.Unmarshal(body, &legacy) == nil && strings.EqualFold(strings.TrimSpace(legacy.Email), strings.TrimSpace(a.Email)) {
				return legacyPath
			}
		}
	}
	return filepath.Join(s.Dir, emailToFilename(a.Email))
}

func (a StoredCodexAccount) IsAPIKey() bool {
	return a.Auth.AuthMode == "apikey" || a.Auth.OpenAIAPIKey != ""
}

func (a StoredCodexAccount) APIKeyLabel() string {
	return strings.TrimPrefix(a.Email, "apikey:")
}

func (a StoredCodexAccount) ProviderOrDefault() Provider {
	if a.Provider != "" {
		return a.Provider
	}
	return ProviderCodex
}

func (a StoredCodexAccount) LoginEmail() string {
	if a.Auth.Tokens != nil {
		if email, err := ExtractEmailFromJWT(a.Auth.Tokens.IDToken); err == nil && strings.TrimSpace(email) != "" {
			return strings.TrimSpace(email)
		}
	}
	return a.Email
}

// DisplayName is what a person reads for this record: its login email. The
// stored key of an owner-identified record is an opaque "codex-owner-<hash>"
// and never appears. The subscription plan is never part of the name; views
// show it in its own field (PlanType) so two workspaces under one email stay
// distinguishable without overloading the account name. When an
// owner-identified record has no plan claim, a workspace prefix stands in as
// the disambiguator. An explicit label always wins; API keys keep their
// identifier.
func (a StoredCodexAccount) DisplayName() string {
	if label := strings.TrimSpace(a.Label); label != "" {
		return label
	}
	if a.IsAPIKey() || a.Auth.Tokens == nil {
		return a.LoginEmail()
	}
	email := a.LoginEmail()
	if a.PlanType() == "" && strings.HasPrefix(a.Email, codexOwnerKeyPrefix) {
		if workspace := ExtractChatGPTAccountID(a.Auth); len(workspace) >= 8 {
			return email + " [workspace " + workspace[:8] + "]"
		}
	}
	return email
}

// PlanType returns the subscription plan carried by an OAuth record's claims
// ("pro", "team", "plus", ...), or "" for API keys and unknown plans. It is
// display data shown next to the account name, never inside it.
func (a StoredCodexAccount) PlanType() string {
	if a.IsAPIKey() || a.Auth.Tokens == nil {
		return ""
	}
	return ExtractChatGPTPlanType(a.Auth)
}

func (a StoredCodexAccount) toAccount(source string) (Account, bool) {
	id := strings.TrimSpace(a.Email)
	if id == "" {
		return Account{}, false
	}

	addedAt, _ := time.Parse(time.RFC3339, a.AddedAt)
	label := a.DisplayName()
	out := Account{
		ID:       id,
		Provider: a.ProviderOrDefault(),
		Label:    label,
		Email:    id,
		AddedAt:  addedAt,
		Source:   source,
	}

	if a.IsAPIKey() {
		out.AuthMode = AuthModeAPIKey
		out.Token = a.Auth.OpenAIAPIKey
		return out, out.Token != ""
	}

	if a.Auth.Tokens == nil || a.Auth.Tokens.AccessToken == "" {
		return Account{}, false
	}

	out.AuthMode = AuthModeOAuth
	out.Token = a.Auth.Tokens.AccessToken
	out.CredentialVersion = accountpkg.OAuthCredentialVersion(
		a.Auth.Tokens.AccessToken, a.Auth.Tokens.RefreshToken,
	)
	out.AccountID = ExtractChatGPTAccountID(a.Auth)
	out.Email = a.LoginEmail()
	return out, true
}

func (a StoredCodexAccount) Account(source string) (Account, bool) {
	return a.toAccount(source)
}

func (s CodexStore) SaveStored(account StoredCodexAccount) error {
	if err := validateStoredAccountIdentifier(account.Email); err != nil {
		return err
	}
	lock, err := s.lockStoredAccount(account.Email)
	if err != nil {
		return err
	}
	defer lock.Close()
	return s.saveStoredUnlocked(account)
}

// ReplaceStoredOAuthWithIsolated replaces one existing Codex OAuth credential
// after an account-manager login whose identity has already been checked. The
// read and write share the account lock so a concurrent repair, removal, or
// refresh cannot be overwritten by a stale pre-login snapshot.
func (s CodexStore) ReplaceStoredOAuthWithIsolated(ctx context.Context, identifier string, auth CodexAuthFile) error {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return errors.New("account identifier is required")
	}
	if auth.Tokens == nil || strings.TrimSpace(auth.Tokens.AccessToken) == "" ||
		strings.TrimSpace(auth.Tokens.RefreshToken) == "" || strings.TrimSpace(auth.Tokens.IDToken) == "" {
		return errors.New("isolated Codex login did not produce complete OAuth auth")
	}
	lock, err := s.lockStoredAccount(identifier)
	if err != nil {
		return err
	}
	defer lock.Close()
	account, found, err := s.findStoredExact(identifier)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("account %q changed or was removed during migration", identifier)
	}
	if account.IsAPIKey() || account.ProviderOrDefault() != ProviderCodex {
		return fmt.Errorf("account %q is not a Codex OAuth account", identifier)
	}
	if !CanReplaceCodexOAuthIdentity(account.Auth, auth) {
		return errors.New("isolated Codex login identity does not match the stored account")
	}
	previous := account
	account.Auth = auth
	account.Auth.RefreshFailure = nil
	account.OAuthCredentialOrigin = CodexOAuthOriginIsolatedServerLogin
	appendCodexAuthBreadcrumb(
		ctx, s, &account, "credential_reenrolled_isolated", "account_manager", false,
		&previous, &account, nil, nil,
	)
	return s.saveStoredUnlocked(account)
}

// saveStoredUnlocked writes account's own record and reads no other: whatever
// the others look like, a renewed login is saved.
func (s CodexStore) saveStoredUnlocked(account StoredCodexAccount) (err error) {
	if err := validateStoredAccountIdentifier(account.Email); err != nil {
		return err
	}
	path := account.SourcePath(s)
	existing, err := readRecord(path)
	if errors.Is(err, os.ErrNotExist) {
		// An account that is stored under this name in another case is the same
		// account and keeps its name.
		if path, err = s.otherCase(account.Email, path); err != nil {
			return err
		}
		existing, err = readRecord(path)
	}
	var unreadable *UnreadableRecordError
	switch {
	case errors.Is(err, os.ErrNotExist):
	case errors.As(err, &unreadable):
		// Whose login it was can't be told any more, so the file is kept.
		aside, moveErr := fsutil.SetAside(path)
		if moveErr != nil {
			return errors.Join(unreadable, moveErr)
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, os.Rename(aside, path))
				return
			}
			slog.Warn("a login that could not be read has been replaced; its old file is kept", "path", path, "kept", aside, "error", unreadable.Err)
		}()
	default:
		if !strings.EqualFold(strings.TrimSpace(existing.Email), strings.TrimSpace(account.Email)) {
			return &StorageKeyCollisionError{
				Identifier:         account.Email,
				ExistingIdentifier: existing.Email,
			}
		}
		account.Email = existing.Email
		existingOwner, ownerErr := ParseCodexOwner(existing.Auth)
		incomingOwner, incomingErr := ParseCodexOwner(account.Auth)
		if existing.ProviderOrDefault() == ProviderCodex && account.ProviderOrDefault() == ProviderCodex &&
			!existing.IsAPIKey() && !account.IsAPIKey() &&
			(ownerErr != nil || incomingErr != nil || !codexOwnerTransitionAllowed(existingOwner, incomingOwner)) {
			return fmt.Errorf("Codex workspace does not match stored account %q", account.Email)
		}
	}
	if account.AddedAt == "" {
		account.AddedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(account, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	return writeFileAtomic(path, body, 0o600)
}

// otherCase is the record of identifier in another case, or path when there is
// none. One that cannot be read goes by its file's name.
func (s CodexStore) otherCase(identifier, path string) (string, error) {
	files, err := os.ReadDir(s.Dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	found := path
	for _, file := range files {
		name := strings.EqualFold(file.Name(), emailToFilename(identifier))
		if !name && !strings.EqualFold(file.Name(), legacyEmailToFilename(identifier)) {
			continue
		}
		record, err := readRecord(filepath.Join(s.Dir, file.Name()))
		if err == nil && !strings.EqualFold(record.Email, identifier) || err != nil && !name {
			continue
		}
		if found != path {
			return "", fmt.Errorf("multiple stored accounts differ only by case: %q and %q", filepath.Base(found), file.Name())
		}
		found = filepath.Join(s.Dir, file.Name())
	}
	return found, nil
}

func validateStoredAccountIdentifier(identifier string) error {
	trimmed := strings.TrimSpace(identifier)
	if trimmed == "" {
		return errors.New("account email is required")
	}
	if strings.HasPrefix(emailToFilename(trimmed), ".") {
		return errors.New("account identifier cannot create a hidden store entry")
	}
	// Save, lock, and atomic-temp paths all decorate this component. Bounding
	// the undecorated filename leaves room below common 255-byte filesystem
	// limits for every decoration.
	if len(emailToFilename(trimmed)) > 220 {
		return errors.New("account identifier is too long for the credential store")
	}
	return nil
}

func (s CodexStore) FindStored(identifier string) (StoredCodexAccount, bool, error) {
	needle := strings.TrimSpace(identifier)
	if needle == "" {
		return StoredCodexAccount{}, false, nil
	}
	if account, ok, err := s.findStoredExact(needle); err != nil || ok {
		return account, ok, err
	}

	if !strings.HasPrefix(needle, "apikey:") && !strings.Contains(needle, "@") {
		if account, ok, err := s.findStoredExact("apikey:" + needle); err != nil || ok {
			return account, ok, err
		}
	}

	all, err := s.ListStored()
	if err != nil {
		return StoredCodexAccount{}, false, err
	}
	// sr list shows DisplayName ("email [plan]" or a label), so the exact
	// text it prints must select the account it names.
	var named []StoredCodexAccount
	for _, account := range all {
		if strings.EqualFold(strings.TrimSpace(account.DisplayName()), needle) {
			named = append(named, account)
		}
	}
	lower := strings.ToLower(needle)
	var matches []StoredCodexAccount
	sharedLogin := 0
	for _, account := range all {
		if strings.Contains(strings.ToLower(account.Email), lower) || strings.Contains(strings.ToLower(account.LoginEmail()), lower) {
			matches = append(matches, account)
		}
		if strings.EqualFold(strings.TrimSpace(account.LoginEmail()), needle) {
			sharedLogin++
		}
	}
	// A bare email shared by several workspaces stays ambiguous even when one
	// of them displays as just that email.
	if len(named) == 1 && sharedLogin <= 1 {
		return named[0], true, nil
	}
	// Several accounts can print the same text in sr list; that is ambiguous,
	// not missing.
	if len(named) > 1 {
		matches = named
	}
	if len(matches) == 0 {
		return StoredCodexAccount{}, false, nil
	}
	if len(matches) > 1 {
		names := make([]string, 0, len(matches))
		for _, match := range matches {
			names = append(names, match.Email)
		}
		return StoredCodexAccount{}, false, fmt.Errorf("multiple accounts match %q: %s", identifier, strings.Join(names, ", "))
	}
	return matches[0], true, nil
}

// ErrAmbiguousStoredName is FindStoredByName's answer for a name that more
// than one record answers to, such as a login email two workspaces share.
var ErrAmbiguousStoredName = errors.New("more than one account has that name")

// FindStoredByName finds the one record a person named in full, ignoring
// case: its stored key, else an API key's label ("work" for "apikey:work"),
// else its login email or a name views print for it (CodexRecordsNamed). A
// fragment never matches, so a command that destroys what it finds cannot
// land on a record whose email merely contains the name, as FindStored's
// substring fallback can. A stored key is unique, so it always selects one
// record; a login email or display name that two records share is
// ErrAmbiguousStoredName.
func (s CodexStore) FindStoredByName(name string) (StoredCodexAccount, bool, error) {
	if strings.TrimSpace(name) == "" {
		return StoredCodexAccount{}, false, nil
	}
	all, err := s.ListStored()
	if err != nil {
		return StoredCodexAccount{}, false, err
	}
	matches, byName := CodexRecordsNamed(all, name)
	if len(matches) == 0 {
		matches = byName
	}
	switch len(matches) {
	case 0:
		return StoredCodexAccount{}, false, nil
	case 1:
		return all[matches[0]], true, nil
	}
	return StoredCodexAccount{}, false, fmt.Errorf("%w: %q", ErrAmbiguousStoredName, name)
}

func (s CodexStore) findStoredExact(identifier string) (StoredCodexAccount, bool, error) {
	needle := strings.TrimSpace(identifier)
	if needle == "" {
		return StoredCodexAccount{}, false, nil
	}
	account, err := readRecord((StoredCodexAccount{Email: needle}).SourcePath(s))
	if err == nil {
		if strings.EqualFold(strings.TrimSpace(account.Email), needle) {
			return account, true, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return StoredCodexAccount{}, false, err
	}

	return StoredCodexAccount{}, false, nil
}

// RemoveStoredKey removes the record stored under exactly key, re-read under
// its lock, and nothing else: a key that is gone by then removes nothing. It is
// the removal for a record FindStoredByName found.
func (s CodexStore) RemoveStoredKey(key string) (StoredCodexAccount, bool, error) {
	if strings.TrimSpace(key) == "" {
		return StoredCodexAccount{}, false, nil
	}
	lock, err := s.lockStoredAccount(key)
	if err != nil {
		return StoredCodexAccount{}, false, err
	}
	defer lock.Close()
	account, ok, err := s.findStoredExact(key)
	if err != nil || !ok {
		return account, ok, err
	}
	if err := os.Remove(account.SourcePath(s)); err != nil {
		return account, false, err
	}
	fsutil.DropSuccessors(account.SourcePath(s))
	return account, true, nil
}

// FindStoredKey finds the record stored under exactly key, the ID a record is
// loaded under, and nothing else: a key that is gone finds nothing, where
// FindStored would fall back to a record whose email contains it. It is the
// lookup for code that holds a loaded account's ID.
func (s CodexStore) FindStoredKey(key string) (StoredCodexAccount, bool, error) {
	return s.findStoredExact(key)
}

// MigratedDirName holds credentials this machine has handed to the team vault.
// The store does not scan it, so the local daemon stops refreshing them: the
// provider rotates refresh tokens on use, so a credential must have exactly one
// refresher or the two invalidate each other.
const MigratedDirName = "migrated"

// MigrateStoredAway moves a stored account out of the active store and into the
// migrated directory, keeping it as a rollback record the daemon will not touch.
// It returns the path the record now lives at.
func (s CodexStore) MigrateStoredAway(key string) (string, bool, error) {
	account, ok, err := s.FindStoredKey(key)
	if err != nil || !ok {
		return "", ok, err
	}
	lock, err := s.lockStoredAccount(account.Email)
	if err != nil {
		return "", false, err
	}
	defer lock.Close()
	account, ok, err = s.findStoredExact(account.Email)
	if err != nil || !ok {
		return "", ok, err
	}
	name := filepath.Base(account.SourcePath(s))
	dest := filepath.Join(s.Dir, MigratedDirName)
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return "", false, err
	}
	target := filepath.Join(dest, name)
	if err := os.Rename(filepath.Join(s.Dir, name), target); err != nil {
		return "", false, err
	}
	return target, true, nil
}

func emailToFilename(email string) string {
	if strings.Contains(email, "#") {
		// '%' never appeared in legacy filenames. Escaping '#' and '%' reserves
		// a namespace that cannot collide with underscore-normalized aliases.
		return url.PathEscape(email) + ".json"
	}
	return legacyEmailToFilename(email)
}

func legacyEmailToFilename(email string) string {
	var b strings.Builder
	for _, r := range email {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '@' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String() + ".json"
}

func accountLockFilename(identifier string) string {
	// Keep locks compatible with an older worker while its connections drain.
	return legacyEmailToFilename(strings.ToLower(strings.TrimSpace(identifier)))
}

func writeFileAtomic(path string, body []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := fsutil.ReplaceFile(path, body, perm); err != nil {
		return err
	}
	_ = fsutil.SyncDir(filepath.Dir(path))
	return nil
}

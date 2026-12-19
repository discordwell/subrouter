package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

const codexIsolationRemediation = "sr codex migrate-isolation"
const codexIsolatedEnrollmentCommand = "sr codex enroll-isolated"
const codexIsolationCheckCommand = "sr codex isolation-check"
const codexIsolationComparisonRemediation = "verify candidate and retiring credential stores before activation"
const codexIsolationAllowSharedEnv = "SUBROUTER_CODEX_ISOLATION_ALLOW_SHARED"

var errCodexIsolationCheckFailed = errors.New("codex credential isolation preflight failed")

// codexAccountCommand is a Codex account command answered under `sr codex`
// itself. The other Codex account verbs fold out to their bare form first
// (foldAccountGrammar), so they never reach here.
type codexAccountCommand struct {
	verb string
	// usage is the arguments after the verb, as codexAccountUsage names them.
	usage string
	run   func(r srRunner, ctx context.Context, args []string) error
}

// codexAccountCommands is the one table isCodexAccountCommand, codexAccount
// and codexAccountUsage read, in the order the usage names them. A function,
// not a variable, so the handlers may name the usage without an
// initialization cycle.
func codexAccountCommands() []codexAccountCommand {
	return []codexAccountCommand{
		{"isolation-check", "[--json] [--retiring-state-dir PATH] [--allow-shared-active ACCOUNT]...",
			func(r srRunner, _ context.Context, args []string) error { return r.checkCodexIsolation(args) }},
		{"migrate-isolation", "[--device-auth]", srRunner.migrateCodexIsolation},
		{"enroll-isolated", "--retiring-state-dir PATH [--device-auth] [--only ACCOUNT]...", srRunner.enrollCodexIsolation},
		{"attest-legacy", "[--state-dir PATH] [--dry-run] [--only ACCOUNT]...", srRunner.attestLegacyCodexCredentials},
		// `sr codex reset <account>` (PATCHES §46).
		{"reset", "<name|email>", srRunner.codexReset},
	}
}

// lookupCodexAccountCommand finds verb in codexAccountCommands without regard
// to case, as the fold reads `sr codex LIST` (PATCHES §136). Every caller that
// asks whether a word is one of these commands asks here.
func lookupCodexAccountCommand(verb string) (codexAccountCommand, bool) {
	verb = strings.ToLower(verb)
	for _, command := range codexAccountCommands() {
		if command.verb == verb {
			return command, true
		}
	}
	return codexAccountCommand{}, false
}

// codexAccountVerb is the verb of `codex <verb> …`, as codexAccountCommands
// spells it, when it is one of them, and "" otherwise.
func codexAccountVerb(args []string) string {
	if len(args) < 2 || args[0] != "codex" {
		return ""
	}
	command, ok := lookupCodexAccountCommand(args[1])
	if !ok {
		return ""
	}
	return command.verb
}

// isCodexAccountCommand reports whether args are `codex <verb>` for a verb of
// codexAccountCommands. The launcher would otherwise start Codex with the verb
// as its prompt.
func isCodexAccountCommand(args []string) bool {
	return codexAccountVerb(args) != ""
}

// codexAccountUsage names every command of codexAccountCommands, under the
// program the user typed.
func codexAccountUsage(program string) string {
	commands := codexAccountCommands()
	forms := make([]string, len(commands))
	for i, command := range commands {
		forms[i] = program + " codex " + command.verb + " " + command.usage
	}
	last := len(forms) - 1
	return strings.Join(forms[:last], ", ") + ", or " + forms[last]
}

// codexCommandFor is command, an `sr codex …` line, under the program typed
// (PATCHES §136), for a usage error. The JSON remediation and the status
// banner keep the constant itself.
func codexCommandFor(program, command string) string {
	return program + strings.TrimPrefix(command, "sr")
}

func isCodexIsolationCheckCommand(args []string) bool {
	return codexAccountVerb(args) == "isolation-check"
}

func isCodexIsolatedEnrollmentCommand(args []string) bool {
	return codexAccountVerb(args) == "enroll-isolated"
}

type codexIsolationCheckResult struct {
	SchemaVersion              int  `json:"schema_version"`
	OK                         bool `json:"ok"`
	AccountsRequiringMigration int  `json:"accounts_requiring_migration"`
	// AccountsToMigrate names the accounts counted above (PATCHES §136):
	// additive, and absent when there are none.
	AccountsToMigrate     []codexIsolationAccount         `json:"accounts_to_migrate,omitempty"`
	AccountsAllowedShared int                             `json:"accounts_allowed_shared_active,omitempty"`
	Remediation           string                          `json:"remediation,omitempty"`
	Comparison            *codexIsolationComparisonResult `json:"comparison,omitempty"`
}

// codexIsolationAccount is one account isolation-check says needs an
// isolated login: its stored key, which --only also takes, its label, and
// why the serving daemon refuses it (accounts.CodexServingRefusal, the
// not_serving_reason of sr status --json).
type codexIsolationAccount struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Reason string `json:"reason"`
}

type codexIsolationComparisonResult struct {
	OK                              bool `json:"ok"`
	RootsDistinct                   bool `json:"roots_distinct"`
	CandidateStoreAnchored          bool `json:"candidate_store_anchored"`
	RetiringStoreAnchored           bool `json:"retiring_store_anchored"`
	EffectiveStoresDistinct         bool `json:"effective_stores_distinct"`
	CandidateAccountCount           int  `json:"candidate_account_count"`
	RetiringAccountCount            int  `json:"retiring_account_count"`
	CandidateDuplicateSelectorCount int  `json:"candidate_duplicate_normalized_selector_count"`
	RetiringDuplicateSelectorCount  int  `json:"retiring_duplicate_normalized_selector_count"`
	NormalizedSelectorsUnique       bool `json:"normalized_account_selectors_unique"`
	NonzeroAccountInventory         bool `json:"nonzero_account_inventory"`
	AccountInventoryMatch           bool `json:"account_inventory_match"`
	CandidateMissingIdentityCount   int  `json:"candidate_missing_immutable_identity_count"`
	RetiringMissingIdentityCount    int  `json:"retiring_missing_immutable_identity_count"`
	ImmutableIdentitiesComplete     bool `json:"immutable_account_identities_complete"`
	CandidateOAuthAccountCount      int  `json:"candidate_oauth_account_count"`
	CandidateUntrustedOAuthCount    int  `json:"candidate_untrusted_oauth_count"`
	CandidateOAuthOriginsTrusted    bool `json:"candidate_oauth_origins_trusted"`
	CandidateMissingRefreshCount    int  `json:"candidate_missing_oauth_refresh_token_count"`
	CandidateDuplicateChainCount    int  `json:"candidate_duplicate_oauth_refresh_chain_count"`
	CandidateOAuthChainsValid       bool `json:"candidate_oauth_refresh_chains_valid"`
	SharedOAuthRefreshTokenCount    int  `json:"shared_oauth_refresh_token_count"`
	OAuthRefreshTokenChainsUnique   bool `json:"oauth_refresh_token_chains_unique"`
}

type activeCodexAuthSnapshot struct {
	exists bool
	body   []byte
}

func snapshotActiveCodexAuth() (activeCodexAuthSnapshot, error) {
	body, err := os.ReadFile(accounts.DefaultCodexAuthPath())
	if errors.Is(err, os.ErrNotExist) {
		return activeCodexAuthSnapshot{}, nil
	}
	if err != nil {
		return activeCodexAuthSnapshot{}, err
	}
	return activeCodexAuthSnapshot{exists: true, body: body}, nil
}

func (snapshot activeCodexAuthSnapshot) unchanged() (bool, error) {
	current, err := snapshotActiveCodexAuth()
	if err != nil {
		return false, err
	}
	return snapshot.exists == current.exists && bytes.Equal(snapshot.body, current.body), nil
}

func codexIsolationTargets(store accounts.CodexStore) ([]codexNotServing, error) {
	return codexIsolationTargetsFromList(store, store.ListStored)
}

func codexIsolationTargetsReadOnly(store accounts.CodexStore) ([]codexNotServing, error) {
	return codexIsolationTargetsFromList(store, store.ListStoredReadOnly)
}

func codexIsolationTargetsReadOnlyWithAllowlist(
	store accounts.CodexStore,
	allowShared map[string]struct{},
) ([]codexNotServing, int, error) {
	return codexIsolationTargetsFromListWithAllowlist(store, store.ListStoredReadOnly, allowShared)
}

func codexIsolationTargetsFromList(
	store accounts.CodexStore,
	list func() ([]accounts.StoredCodexAccount, error),
) ([]codexNotServing, error) {
	targets, _, err := codexIsolationTargetsFromListWithAllowlist(store, list, nil)
	return targets, err
}

func codexIsolationTargetsFromListWithAllowlist(
	store accounts.CodexStore,
	list func() ([]accounts.StoredCodexAccount, error),
	allowShared map[string]struct{},
) ([]codexNotServing, int, error) {
	stored, err := list()
	if err != nil {
		return nil, 0, err
	}
	// The serving daemon's own question (accounts.CodexServingCheck): a target
	// is a record it refuses, with why, as sr status names it.
	targets := make([]codexNotServing, 0)
	allowed := 0
	for _, account := range codexServingAnswers(stored).notServing {
		if account.refusal == accounts.CodexRefusalSharesPersonalLogin && codexIsolationSharedAccountAllowed(account.StoredCodexAccount, allowShared) {
			// A named, trusted account may be deliberately quarantined while
			// it still shares the machine's interactive chain. This exception
			// applies only to the deployment preflight. Serving still rejects
			// the shared chain, so the account cannot rotate the interactive
			// credential.
			allowed++
			continue
		}
		targets = append(targets, account)
	}
	return targets, allowed, nil
}

func codexIsolationSharedAccountAllowed(account accounts.StoredCodexAccount, allowShared map[string]struct{}) bool {
	if len(allowShared) == 0 || account.OAuthCredentialOrigin != accounts.CodexOAuthOriginServerAttested {
		return false
	}
	for _, selector := range []string{
		strings.ToLower(strings.TrimSpace(account.Email)),
		strings.ToLower(strings.TrimSpace(accounts.ExtractChatGPTAccountID(account.Auth))),
	} {
		if selector != "" {
			if _, ok := allowShared[selector]; ok {
				return true
			}
		}
	}
	return false
}

func codexIsolationAllowlist(values []string) (map[string]struct{}, error) {
	allowed := make(map[string]struct{})
	values = append(values, os.Getenv(codexIsolationAllowSharedEnv))
	for _, raw := range values {
		for _, selector := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r'
		}) {
			selector = strings.ToLower(strings.TrimSpace(selector))
			if selector == "" {
				continue
			}
			if _, duplicate := allowed[selector]; duplicate {
				return nil, fmt.Errorf("duplicate shared-active Codex account selector %q", selector)
			}
			allowed[selector] = struct{}{}
		}
	}
	return allowed, nil
}

func compareCodexIsolationStores(
	candidateRoot, retiringRoot string,
	candidateStore, retiringStore accounts.CodexStore,
	allowShared map[string]struct{},
) (codexIsolationComparisonResult, error) {
	normalizedCandidate, err := normalizeStateRoot(candidateRoot)
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("normalize candidate state root: %w", err)
	}
	normalizedRetiring, err := normalizeStateRoot(retiringRoot)
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("normalize retiring state root: %w", err)
	}
	rootsDistinct, err := distinctStateRoots(normalizedCandidate, normalizedRetiring)
	if err != nil {
		return codexIsolationComparisonResult{}, err
	}
	normalizedCandidateStore, err := normalizeStateRoot(candidateStore.Dir)
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("normalize candidate credential store: %w", err)
	}
	normalizedRetiringStore, err := normalizeStateRoot(retiringStore.Dir)
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("normalize retiring credential store: %w", err)
	}
	expectedCandidateStore, err := normalizeStateRoot(filepath.Join(normalizedCandidate, "codex", "accounts"))
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("normalize expected candidate credential store: %w", err)
	}
	candidateStoreAnchored := normalizedCandidateStore == expectedCandidateStore
	expectedRetiringStore, err := normalizeStateRoot(filepath.Join(normalizedRetiring, "codex", "accounts"))
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("normalize expected retiring credential store: %w", err)
	}
	retiringStoreAnchored := normalizedRetiringStore == expectedRetiringStore
	effectiveStoresDistinct, err := distinctStateRoots(normalizedCandidateStore, normalizedRetiringStore)
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("compare effective credential stores: %w", err)
	}
	candidate, err := candidateStore.ListStoredReadOnly()
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("inspect candidate credential store: %w", err)
	}
	retiring, err := retiringStore.ListStoredReadOnly()
	if err != nil {
		return codexIsolationComparisonResult{}, fmt.Errorf("inspect retiring credential store: %w", err)
	}

	candidateIDs, candidateMissingIdentity, candidateDuplicateSelectors := codexStoredAccountInventory(candidate)
	retiringIDs, retiringMissingIdentity, retiringDuplicateSelectors := codexStoredAccountInventory(retiring)
	nonzeroInventory := len(candidate) > 0 && len(retiring) > 0
	selectorsUnique := candidateDuplicateSelectors == 0 && retiringDuplicateSelectors == 0
	identitiesComplete := candidateMissingIdentity == 0 && retiringMissingIdentity == 0
	inventoryMatch := nonzeroInventory && selectorsUnique && identitiesComplete && equalStoredAccountInventories(candidateIDs, retiringIDs)

	candidateRefresh := make(map[[sha256.Size]byte]int)
	candidateRefreshAllowed := make(map[[sha256.Size]byte]bool)
	retiringRefresh := make(map[[sha256.Size]byte]struct{})
	candidateOAuthCount := 0
	candidateUntrusted := 0
	candidateMissingRefresh := 0
	for _, account := range candidate {
		if !storedCodexOAuthAccount(account) {
			continue
		}
		candidateOAuthCount++
		if !trustedCodexOAuthOrigin(account.OAuthCredentialOrigin) {
			candidateUntrusted++
		}
		if account.Auth.Tokens == nil || strings.TrimSpace(account.Auth.Tokens.RefreshToken) == "" {
			candidateMissingRefresh++
			continue
		}
		token := strings.TrimSpace(account.Auth.Tokens.RefreshToken)
		fingerprint := sha256.Sum256([]byte(token))
		candidateRefresh[fingerprint]++
		if _, exists := candidateRefreshAllowed[fingerprint]; !exists {
			candidateRefreshAllowed[fingerprint] = true
		}
		if !codexIsolationSharedAccountAllowed(account, allowShared) {
			candidateRefreshAllowed[fingerprint] = false
		}
	}
	for _, account := range retiring {
		if !storedCodexOAuthAccount(account) {
			continue
		}
		if account.Auth.Tokens != nil {
			if token := strings.TrimSpace(account.Auth.Tokens.RefreshToken); token != "" {
				retiringRefresh[sha256.Sum256([]byte(token))] = struct{}{}
			}
		}
	}
	candidateDuplicateChains := 0
	for _, count := range candidateRefresh {
		if count > 1 {
			candidateDuplicateChains++
		}
	}
	sharedRefresh := 0
	for fingerprint := range candidateRefresh {
		if _, shared := retiringRefresh[fingerprint]; shared && !candidateRefreshAllowed[fingerprint] {
			sharedRefresh++
		}
	}

	result := codexIsolationComparisonResult{
		RootsDistinct:                   rootsDistinct,
		CandidateStoreAnchored:          candidateStoreAnchored,
		RetiringStoreAnchored:           retiringStoreAnchored,
		EffectiveStoresDistinct:         effectiveStoresDistinct,
		CandidateAccountCount:           len(candidate),
		RetiringAccountCount:            len(retiring),
		CandidateDuplicateSelectorCount: candidateDuplicateSelectors,
		RetiringDuplicateSelectorCount:  retiringDuplicateSelectors,
		NormalizedSelectorsUnique:       selectorsUnique,
		NonzeroAccountInventory:         nonzeroInventory,
		AccountInventoryMatch:           inventoryMatch,
		CandidateMissingIdentityCount:   candidateMissingIdentity,
		RetiringMissingIdentityCount:    retiringMissingIdentity,
		ImmutableIdentitiesComplete:     identitiesComplete,
		CandidateOAuthAccountCount:      candidateOAuthCount,
		CandidateUntrustedOAuthCount:    candidateUntrusted,
		CandidateOAuthOriginsTrusted:    candidateUntrusted == 0,
		CandidateMissingRefreshCount:    candidateMissingRefresh,
		CandidateDuplicateChainCount:    candidateDuplicateChains,
		CandidateOAuthChainsValid:       candidateMissingRefresh == 0 && candidateDuplicateChains == 0,
		SharedOAuthRefreshTokenCount:    sharedRefresh,
		OAuthRefreshTokenChainsUnique:   sharedRefresh == 0,
	}
	result.OK = result.RootsDistinct && result.CandidateStoreAnchored && result.RetiringStoreAnchored &&
		result.EffectiveStoresDistinct && result.NonzeroAccountInventory &&
		result.AccountInventoryMatch && result.NormalizedSelectorsUnique &&
		result.ImmutableIdentitiesComplete &&
		result.CandidateOAuthOriginsTrusted &&
		result.CandidateOAuthChainsValid && result.OAuthRefreshTokenChainsUnique
	return result, nil
}

func storedCodexOAuthAccount(account accounts.StoredCodexAccount) bool {
	return !account.IsAPIKey() && account.ProviderOrDefault() == accounts.ProviderCodex
}

func trustedCodexOAuthOrigin(origin accounts.CodexOAuthCredentialOrigin) bool {
	return origin == accounts.CodexOAuthOriginIsolatedServerLogin ||
		origin == accounts.CodexOAuthOriginServerAttested
}

type codexStoredAccountIdentity struct {
	provider           accounts.Provider
	authMode           string
	immutableAccountID string
}

func codexStoredAccountInventory(stored []accounts.StoredCodexAccount) (map[string]codexStoredAccountIdentity, int, int) {
	inventory := make(map[string]codexStoredAccountIdentity, len(stored))
	missingIdentity := 0
	duplicateSelectors := 0
	for _, account := range stored {
		if id := strings.ToLower(strings.TrimSpace(account.Email)); id != "" {
			if _, exists := inventory[id]; exists {
				duplicateSelectors++
			}
			identity := codexStoredAccountIdentity{provider: account.ProviderOrDefault()}
			if account.IsAPIKey() {
				identity.authMode = "apikey"
			} else {
				identity.authMode = "oauth"
				identity.immutableAccountID = strings.TrimSpace(accounts.ExtractChatGPTAccountID(account.Auth))
				if identity.immutableAccountID == "" {
					missingIdentity++
				}
			}
			inventory[id] = identity
		}
	}
	return inventory, missingIdentity, duplicateSelectors
}

func equalStoredAccountInventories(left, right map[string]codexStoredAccountIdentity) bool {
	if len(left) != len(right) {
		return false
	}
	for id, identity := range left {
		if other, ok := right[id]; !ok || other != identity {
			return false
		}
	}
	return true
}

func normalizeStateRoot(root string) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", errors.New("state root is empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	cursor := abs
	missing := make([]string, 0)
	for {
		resolved, evalErr := filepath.EvalSymlinks(cursor)
		if evalErr == nil {
			for index := len(missing) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, missing[index])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(evalErr, os.ErrNotExist) {
			return "", evalErr
		}
		parent := filepath.Dir(cursor)
		if parent == cursor {
			return abs, nil
		}
		missing = append(missing, filepath.Base(cursor))
		cursor = parent
	}
}

func distinctStateRoots(candidate, retiring string) (bool, error) {
	if candidate == retiring {
		return false, nil
	}
	candidateInfo, candidateErr := os.Stat(candidate)
	if candidateErr != nil && !errors.Is(candidateErr, os.ErrNotExist) {
		return false, fmt.Errorf("stat candidate state root: %w", candidateErr)
	}
	retiringInfo, retiringErr := os.Stat(retiring)
	if retiringErr != nil && !errors.Is(retiringErr, os.ErrNotExist) {
		return false, fmt.Errorf("stat retiring state root: %w", retiringErr)
	}
	if candidateErr == nil && retiringErr == nil && os.SameFile(candidateInfo, retiringInfo) {
		return false, nil
	}
	return true, nil
}

func isolatedCodexAuthSharesActive(auth accounts.CodexAuthFile) bool {
	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil || !ok || active.Tokens == nil || auth.Tokens == nil {
		return false
	}
	return active.Tokens.RefreshToken != "" && active.Tokens.RefreshToken == auth.Tokens.RefreshToken
}

// codexIsolationDoctorChecks is one failed row per record the daemon refuses,
// by its label with its reason and the command that fixes it, as sr status
// names it, and the all-at-once row for two or more (PATCHES §136). Upstream
// printed a count.
func codexIsolationDoctorChecks(store accounts.CodexStore, program string) []doctorCheck {
	targets, err := codexIsolationTargets(store)
	if err != nil {
		return []doctorCheck{{"fail", "Codex isolation", err.Error()}}
	}
	if len(targets) == 0 {
		return []doctorCheck{{"ok", "Codex isolation", "all local OAuth accounts are isolated"}}
	}
	var checks []doctorCheck
	for _, line := range codexNotServingLines(program, targets) {
		checks = append(checks, doctorCheck{"fail", "Codex isolation", line})
	}
	return checks
}

func localCodexStoreServesLegacy(store accounts.CodexStore) bool {
	runner := srRunner{store: store}
	server, selected, err := runner.defaultRemoteServer()
	if err != nil {
		return false
	}
	if selected {
		return sameEndpoint(server.URL, localBaseURL())
	}
	configured, err := defaultCodexBaseURLForHealth()
	return err == nil && (configured == "" || sameEndpoint(configured, localBaseURL()))
}

// printCodexIsolationStatus is upstream's `sr status` banner: a count of the
// records serve refuses. The fork's status names each one under the local
// table instead (printCodexNotServing, PATCHES §136). Kept, with upstream's
// test, so upstream edits to it merge.
func printCodexIsolationStatus(out io.Writer, store accounts.CodexStore) error {
	targets, err := codexIsolationTargets(store)
	if err != nil {
		return err
	}
	if len(targets) > 0 {
		_, err = fmt.Fprintf(out, "Codex isolation: %d account(s) need isolated re-login; run '%s'\n\n", len(targets), codexIsolationRemediation)
	}
	return err
}

// reportCodexIsolationRemaining names, when a migration stops, each account
// still to migrate, by its label with its reason (PATCHES §136). Upstream
// printed a count.
func reportCodexIsolationRemaining(out io.Writer, store accounts.CodexStore) {
	remaining, err := codexIsolationTargets(store)
	if err != nil {
		fmt.Fprintf(out, "Could not recount remaining Codex accounts: %v\n", err)
		return
	}
	if len(remaining) == 0 {
		fmt.Fprintln(out, "Nothing is left to migrate.")
		return
	}
	fmt.Fprintln(out, "Not migrated yet:")
	printCodexTargetReasons(out, remaining)
}

func (r srRunner) codexAccount(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: %s", codexAccountUsage(r.programOrSubrouter()))
	}
	command, ok := lookupCodexAccountCommand(args[0])
	if !ok {
		return fmt.Errorf("unknown Codex account command %q; usage: %s", args[0], codexAccountUsage(r.programOrSubrouter()))
	}
	return command.run(r, ctx, args[1:])
}

func (r srRunner) checkCodexIsolation(args []string) error {
	command := codexCommandFor(r.programOrSubrouter(), codexIsolationCheckCommand)
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	retiringStateDir := flags.String("retiring-state-dir", "", "compare against the retiring service state root")
	var allowShared stringList
	flags.Var(&allowShared, "allow-shared-active", "allow one trusted shared-active account in this preflight (repeatable)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("usage: %s [--json] [--retiring-state-dir PATH] [--allow-shared-active ACCOUNT]...", command)
	}
	comparisonRequested := false
	flags.Visit(func(parsed *flag.Flag) {
		if parsed.Name == "retiring-state-dir" {
			comparisonRequested = true
		}
	})
	if comparisonRequested && strings.TrimSpace(*retiringStateDir) == "" {
		return errors.New("--retiring-state-dir must not be empty")
	}
	allowedShared, err := codexIsolationAllowlist(allowShared)
	if err != nil {
		return err
	}
	targets, allowedCount, err := codexIsolationTargetsReadOnlyWithAllowlist(r.store, allowedShared)
	if err != nil {
		return err
	}
	result := codexIsolationCheckResult{
		SchemaVersion:              1,
		OK:                         len(targets) == 0,
		AccountsRequiringMigration: len(targets),
		AccountsAllowedShared:      allowedCount,
	}
	for _, target := range targets {
		result.AccountsToMigrate = append(result.AccountsToMigrate, codexIsolationAccount{
			ID: target.Email, Label: codexRecordLabel(target.StoredCodexAccount), Reason: string(target.refusal),
		})
	}
	if comparisonRequested {
		normalizedRetiring, normalizeErr := normalizeStateRoot(*retiringStateDir)
		if normalizeErr != nil {
			return fmt.Errorf("normalize retiring state root: %w", normalizeErr)
		}
		comparison, compareErr := compareCodexIsolationStores(
			storepath.StateDir(), *retiringStateDir, r.store,
			accounts.CodexStoreForStateRootReadOnlyInspection(normalizedRetiring),
			allowedShared,
		)
		if compareErr != nil {
			return compareErr
		}
		result.Comparison = &comparison
		result.OK = result.OK && comparison.OK
	}
	if !result.OK {
		if result.Comparison != nil && !result.Comparison.OK {
			result.Remediation = codexIsolationComparisonRemediation
		} else {
			result.Remediation = codexIsolationRemediation
		}
	}
	if *jsonOutput {
		if err := json.NewEncoder(r.out).Encode(result); err != nil {
			return err
		}
	} else if result.OK {
		if result.AccountsAllowedShared > 0 {
			fmt.Fprintf(r.out, "Codex credential isolation preflight passed with %d explicitly allowed shared-active account(s).\n", result.AccountsAllowedShared)
		} else {
			fmt.Fprintln(r.out, "Codex credential isolation preflight passed.")
		}
	} else {
		if result.Comparison != nil && !result.Comparison.OK {
			fmt.Fprintf(r.out, "Codex credential isolation comparison failed: %s.\n", result.Remediation)
		} else {
			fmt.Fprintln(r.out, "Codex credential isolation preflight failed:")
		}
		// Each account by its label, with its reason and the command that
		// fixes it, as sr status names it (PATCHES §136); upstream printed
		// a count.
		for _, line := range codexNotServingLines(r.programOrSubrouter(), targets) {
			fmt.Fprintln(r.out, "  "+line)
		}
	}
	if !result.OK {
		return errCodexIsolationCheckFailed
	}
	return nil
}

func (r srRunner) migrateCodexIsolation(ctx context.Context, args []string) error {
	command := codexCommandFor(r.programOrSubrouter(), codexIsolationRemediation)
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	deviceAuth := flags.Bool("device-auth", false, "use codex login --device-auth")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("usage: %s [--device-auth]", command)
	}
	targets, err := codexIsolationTargets(r.store)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		fmt.Fprintln(r.out, "All local Codex OAuth accounts are isolated. No migration needed.")
		return nil
	}
	originalActive, err := snapshotActiveCodexAuth()
	if err != nil {
		return fmt.Errorf("snapshot local Codex auth: %w", err)
	}
	fmt.Fprintf(r.out, "Found %d Codex OAuth account(s) that need isolated re-login:\n", len(targets))
	printCodexTargetReasons(r.out, targets)
	fmt.Fprintln(r.out, "Each login uses a temporary CODEX_HOME; ~/.codex/auth.json will not be changed.")
	daemon := readCodexDaemonStore(r.store)

	for index, target := range targets {
		fmt.Fprintf(r.out, "\nSign in as %s (%d/%d).\n", target.name, index+1, len(targets))
		auth, email, loginErr := r.isolatedCodexLogin(ctx, *deviceAuth, "")
		if loginErr != nil {
			reportCodexIsolationRemaining(r.out, r.store)
			return fmt.Errorf("isolated login for %s: %w", target.name, loginErr)
		}
		unchanged, checkErr := originalActive.unchanged()
		if checkErr != nil {
			reportCodexIsolationRemaining(r.out, r.store)
			return fmt.Errorf("verify local Codex auth after login: %w", checkErr)
		}
		if !unchanged {
			reportCodexIsolationRemaining(r.out, r.store)
			return errors.New("local Codex auth changed unexpectedly; no stored credential was replaced for this login")
		}
		if !accounts.CanReplaceCodexOAuthIdentity(target.Auth, auth) {
			fmt.Fprintln(r.out, "No stored credential was changed for this login.")
			reportCodexIsolationRemaining(r.out, r.store)
			loggedIn, expected := codexWrongLoginNames(email, auth, target)
			return fmt.Errorf("logged in as %s, expected %s", loggedIn, expected)
		}
		if isolatedCodexAuthSharesActive(auth) {
			fmt.Fprintln(r.out, "No stored credential was changed for this login.")
			reportCodexIsolationRemaining(r.out, r.store)
			return errors.New("isolated login returned the active Codex refresh-token chain; retry the isolated login")
		}
		err := proxy.PublishAccountDiskMutation(ctx, r.store.StoreDir(), func() (bool, error) {
			replaceErr := r.store.ReplaceStoredOAuthWithIsolated(ctx, target.Email, auth)
			return replaceErr == nil, replaceErr
		})
		if err != nil {
			reportCodexIsolationRemaining(r.out, r.store)
			return fmt.Errorf("replace isolated credential for %s: %w", target.name, target.storeError(err))
		}
		// Every target is a record the daemon refuses to serve
		// (codexIsolationTargets), and the replacement is an isolated login.
		added := newCodexAdded(auth, email, codexAddToThisMachine)
		added.again, added.revived, added.daemon = true, true, daemon
		r.printCodexAdded(added)
	}

	remaining, err := codexIsolationTargets(r.store)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return fmt.Errorf("migration incomplete: %s still need isolated re-login", codexTargetLabels(remaining))
	}
	unchanged, err := originalActive.unchanged()
	if err != nil {
		return err
	}
	if !unchanged {
		return errors.New("local Codex auth changed unexpectedly during migration")
	}
	fmt.Fprintf(r.out, "\nMigrated %d Codex OAuth account(s).\n", len(targets))
	r.printCodexAddsDone()
	return nil
}

// codexWrongLoginNames names a login that is not the account asked for, and
// that account. A login of the right email in another workspace names both
// workspaces (accounts.StoredCodexAccount.InWorkspace), the whole IDs when
// their first eight characters match; the email alone would say the login
// was the account it was asked for (PATCHES §136).
func codexWrongLoginNames(email string, auth accounts.CodexAuthFile, target codexNotServing) (string, string) {
	if !strings.EqualFold(strings.TrimSpace(email), codexRecordLabel(target.StoredCodexAccount)) {
		return email, target.name
	}
	login := accounts.StoredCodexAccount{Email: email, Auth: auth}
	full := strings.EqualFold(login.InWorkspace(false), target.InWorkspace(false))
	loggedIn, expected := login.InWorkspace(full), target.InWorkspace(full)
	if loggedIn == "" || expected == "" {
		return email, target.name
	}
	return loggedIn, expected
}

type codexEnrollmentInventory struct {
	retiring         []accounts.StoredCodexAccount
	retiringByEmail  map[string]accounts.StoredCodexAccount
	candidateByEmail map[string]accounts.StoredCodexAccount
	retiringRefresh  map[[sha256.Size]byte]struct{}
	candidateRefresh map[[sha256.Size]byte]struct{}
}

func rawCodexStoreForStateRoot(root string) accounts.CodexStore {
	return accounts.CodexStore{
		Dir:                   filepath.Join(root, "codex", "accounts"),
		DisableActiveAuthSync: true,
		RequireIsolatedOAuth:  true,
	}
}

func validateEnrollmentRoots(candidate, retiring string) error {
	if candidate == retiring {
		return errors.New("candidate and retiring state roots must be different")
	}
	for _, pair := range [][2]string{{candidate, retiring}, {retiring, candidate}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err != nil {
			return fmt.Errorf("compare candidate and retiring state roots: %w", err)
		}
		if rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return errors.New("candidate and retiring state roots must not be nested")
		}
	}
	return nil
}

func completeCodexOAuth(auth accounts.CodexAuthFile) bool {
	return auth.Tokens != nil && strings.TrimSpace(auth.Tokens.AccessToken) != "" &&
		strings.TrimSpace(auth.Tokens.RefreshToken) != "" && strings.TrimSpace(auth.Tokens.IDToken) != ""
}

func activeCodexRefreshToken() string {
	auth, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil || !ok || auth.Tokens == nil {
		return ""
	}
	return strings.TrimSpace(auth.Tokens.RefreshToken)
}

func inspectCodexEnrollmentInventories(
	candidateStore, retiringStore accounts.CodexStore,
) (codexEnrollmentInventory, error) {
	retiring, err := retiringStore.ListStoredReadOnly()
	if err != nil {
		return codexEnrollmentInventory{}, fmt.Errorf("inspect retiring credential store: %w", err)
	}
	candidate, err := candidateStore.ListStoredReadOnly()
	if err != nil {
		return codexEnrollmentInventory{}, fmt.Errorf("inspect candidate credential store: %w", err)
	}

	inventory := codexEnrollmentInventory{
		retiring:         make([]accounts.StoredCodexAccount, 0, len(retiring)),
		retiringByEmail:  make(map[string]accounts.StoredCodexAccount, len(retiring)),
		candidateByEmail: make(map[string]accounts.StoredCodexAccount, len(candidate)),
		retiringRefresh:  make(map[[sha256.Size]byte]struct{}, len(retiring)),
		candidateRefresh: make(map[[sha256.Size]byte]struct{}, len(candidate)),
	}
	for _, account := range retiring {
		if !storedCodexOAuthAccount(account) {
			continue
		}
		email := strings.ToLower(strings.TrimSpace(account.Email))
		accountID := strings.TrimSpace(accounts.ExtractChatGPTAccountID(account.Auth))
		if email == "" || !completeCodexOAuth(account.Auth) || accountID == "" {
			return codexEnrollmentInventory{}, errors.New("retiring Codex OAuth inventory must contain complete accounts with immutable identities")
		}
		if _, exists := inventory.retiringByEmail[email]; exists {
			return codexEnrollmentInventory{}, errors.New("retiring credential store has duplicate normalized account selectors")
		}
		fingerprint := sha256.Sum256([]byte(strings.TrimSpace(account.Auth.Tokens.RefreshToken)))
		if _, exists := inventory.retiringRefresh[fingerprint]; exists {
			return codexEnrollmentInventory{}, errors.New("retiring credential store has duplicate OAuth refresh-token chains")
		}
		inventory.retiringByEmail[email] = account
		inventory.retiringRefresh[fingerprint] = struct{}{}
		inventory.retiring = append(inventory.retiring, account)
	}
	if len(inventory.retiring) == 0 {
		return codexEnrollmentInventory{}, errors.New("retiring credential store has no Codex OAuth accounts")
	}

	activeRefresh := activeCodexRefreshToken()
	for _, account := range candidate {
		email := strings.ToLower(strings.TrimSpace(account.Email))
		if !storedCodexOAuthAccount(account) {
			if _, collides := inventory.retiringByEmail[email]; collides {
				return codexEnrollmentInventory{}, errors.New("candidate credential store has a non-Codex credential colliding with a retiring Codex account selector")
			}
			continue
		}
		if email == "" || !completeCodexOAuth(account.Auth) || !trustedCodexOAuthOrigin(account.OAuthCredentialOrigin) {
			return codexEnrollmentInventory{}, errors.New("candidate credential store is not an exact safe subset of the retiring OAuth inventory")
		}
		if _, exists := inventory.candidateByEmail[email]; exists {
			return codexEnrollmentInventory{}, errors.New("candidate credential store has duplicate normalized account selectors")
		}
		retiringAccount, exists := inventory.retiringByEmail[email]
		if !exists || strings.TrimSpace(accounts.ExtractChatGPTAccountID(account.Auth)) == "" ||
			strings.TrimSpace(accounts.ExtractChatGPTAccountID(account.Auth)) != strings.TrimSpace(accounts.ExtractChatGPTAccountID(retiringAccount.Auth)) {
			return codexEnrollmentInventory{}, errors.New("candidate credential store is not an exact safe subset of the retiring OAuth inventory")
		}
		refresh := strings.TrimSpace(account.Auth.Tokens.RefreshToken)
		fingerprint := sha256.Sum256([]byte(refresh))
		if _, exists := inventory.candidateRefresh[fingerprint]; exists {
			return codexEnrollmentInventory{}, errors.New("candidate credential store has duplicate OAuth refresh-token chains")
		}
		if _, shared := inventory.retiringRefresh[fingerprint]; shared || (activeRefresh != "" && refresh == activeRefresh) {
			return codexEnrollmentInventory{}, errors.New("candidate credential store shares an OAuth refresh-token chain")
		}
		inventory.candidateByEmail[email] = account
		inventory.candidateRefresh[fingerprint] = struct{}{}
	}
	return inventory, nil
}

func validateFreshEnrollmentAuth(
	auth accounts.CodexAuthFile,
	email string,
	target accounts.StoredCodexAccount,
	inventory codexEnrollmentInventory,
) error {
	if !completeCodexOAuth(auth) {
		return errors.New("isolated Codex login did not produce complete OAuth auth")
	}
	if !accounts.CanReplaceCodexOAuthIdentity(target.Auth, auth) {
		return errors.New("isolated Codex login immutable account identity does not match the retiring account")
	}
	wantID := strings.TrimSpace(accounts.ExtractChatGPTAccountID(target.Auth))
	gotID := strings.TrimSpace(accounts.ExtractChatGPTAccountID(auth))
	if gotID == "" || gotID != wantID {
		return errors.New("isolated Codex login immutable account identity does not match the retiring account")
	}
	refresh := strings.TrimSpace(auth.Tokens.RefreshToken)
	fingerprint := sha256.Sum256([]byte(refresh))
	if _, shared := inventory.retiringRefresh[fingerprint]; shared {
		return errors.New("isolated Codex login returned a retiring OAuth refresh-token chain")
	}
	if _, shared := inventory.candidateRefresh[fingerprint]; shared {
		return errors.New("isolated Codex login returned an already-enrolled OAuth refresh-token chain")
	}
	if active := activeCodexRefreshToken(); active != "" && refresh == active {
		return errors.New("isolated Codex login returned the active Codex refresh-token chain")
	}
	return nil
}

func snapshotStateTree(root string) (map[string]string, error) {
	snapshot := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) && path == root {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		kind := info.Mode().String()
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256([]byte(target))
			snapshot[rel] = fmt.Sprintf("%s:%x", kind, sum)
			return nil
		}
		if entry.Type().IsRegular() {
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(body)
			snapshot[rel] = fmt.Sprintf("%s:%x", kind, sum)
			return nil
		}
		snapshot[rel] = kind
		return nil
	})
	return snapshot, err
}

func equalStateTreeSnapshots(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for path, value := range left {
		if right[path] != value {
			return false
		}
	}
	return true
}

func verifyEnrollmentSourcesUnchanged(originalActive activeCodexAuthSnapshot, retiringRoot string, retiringBefore map[string]string) error {
	unchanged, err := originalActive.unchanged()
	if err != nil {
		return fmt.Errorf("verify local Codex auth: %w", err)
	}
	if !unchanged {
		return errors.New("local Codex auth changed unexpectedly during isolated enrollment")
	}
	retiringAfter, err := snapshotStateTree(retiringRoot)
	if err != nil {
		return fmt.Errorf("verify retiring state tree: %w", err)
	}
	if !equalStateTreeSnapshots(retiringBefore, retiringAfter) {
		return errors.New("retiring Codex account store changed during isolated enrollment")
	}
	return nil
}

func codexEnrollmentComplete(inventory codexEnrollmentInventory) bool {
	return len(inventory.candidateByEmail) == len(inventory.retiringByEmail)
}

// selectCodexRecordsByName is the --only of attest-legacy and enroll-isolated
// (PATCHES §136): each selector names one record in full, ignoring case,
// as accounts.CodexRecordsNamed reads a name: its stored key, its login
// email, its label, or its login email with its workspace, so a name the
// command printed selects it. A fragment names nothing. A name two records
// answer to, one email's two workspaces or one record's stored key that is
// another's login email, is refused and names each by a name that selects
// it alone. Two selectors that name one record are a duplicate. It returns
// the index in records of each selected one, in selector order; notFound
// completes the error for a name that selects none.
func selectCodexRecordsByName(records []accounts.StoredCodexAccount, selectors []string, notFound string) ([]int, error) {
	selected := make([]int, 0, len(selectors))
	seen := make(map[int]struct{}, len(selectors))
	for _, raw := range selectors {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, errors.New("--only account selector must not be empty")
		}
		index, err := codexRecordNamed(records, name)
		if err != nil {
			return nil, err
		}
		if index < 0 {
			return nil, fmt.Errorf("--only account %q is %s", name, notFound)
		}
		if _, duplicate := seen[index]; duplicate {
			return nil, fmt.Errorf("duplicate --only account selector %q", name)
		}
		seen[index] = struct{}{}
		selected = append(selected, index)
	}
	return selected, nil
}

// codexRecordNamed is the index of the one record name names in full, -1 for
// none (accounts.CodexRecordsNamed). Unlike FindStoredByName, a stored key
// does not win over another record's login email or label: --only cannot
// tell which the person meant (PATCHES §136).
func codexRecordNamed(records []accounts.StoredCodexAccount, name string) (int, error) {
	byKey, byName := accounts.CodexRecordsNamed(records, name)
	matches := append(byKey, byName...)
	switch len(matches) {
	case 0:
		return -1, nil
	case 1:
		return matches[0], nil
	}
	names := make([]string, len(matches))
	for i, index := range matches {
		names[i] = strconv.Quote(codexRecordSoleName(records, index))
	}
	return -1, fmt.Errorf("--only account %q names %d Codex accounts; name one of them: %s", name, len(matches), strings.Join(names, ", "))
}

// codexRecordSoleName is a name that selects records[index] alone as --only
// reads names: its login email with its workspace, the whole workspace ID
// when the short one is shared, else its stored key, which --only also takes.
func codexRecordSoleName(records []accounts.StoredCodexAccount, index int) string {
	record := records[index]
	for _, name := range []string{record.InWorkspace(false), record.InWorkspace(true)} {
		if name == "" {
			continue
		}
		if byKey, byName := accounts.CodexRecordsNamed(records, name); len(byKey)+len(byName) == 1 {
			return name
		}
	}
	return record.Email
}

func codexEnrollmentTargets(
	inventory codexEnrollmentInventory,
	selectors []string,
) ([]accounts.StoredCodexAccount, error) {
	if len(selectors) == 0 {
		return append([]accounts.StoredCodexAccount(nil), inventory.retiring...), nil
	}
	selected, err := selectCodexRecordsByName(inventory.retiring, selectors, "not a retiring Codex OAuth identity")
	if err != nil {
		return nil, err
	}
	targets := make([]accounts.StoredCodexAccount, len(selected))
	for i, index := range selected {
		targets[i] = inventory.retiring[index]
	}
	return targets, nil
}

func selectedCodexEnrollmentComplete(
	inventory codexEnrollmentInventory,
	targets []accounts.StoredCodexAccount,
) bool {
	for _, target := range targets {
		selector := strings.ToLower(strings.TrimSpace(target.Email))
		if _, ok := inventory.candidateByEmail[selector]; !ok {
			return false
		}
	}
	return true
}

func (r srRunner) enrollCodexIsolation(ctx context.Context, args []string) error {
	command := codexCommandFor(r.programOrSubrouter(), codexIsolatedEnrollmentCommand)
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	retiringStateDir := flags.String("retiring-state-dir", "", "read the retiring service state root")
	deviceAuth := flags.Bool("device-auth", false, "use codex login --device-auth")
	var only stringList
	flags.Var(&only, "only", "enroll one retiring Codex OAuth identity (repeatable; partial candidates cannot pass full activation preflight)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(*retiringStateDir) == "" {
		return fmt.Errorf("usage: %s --retiring-state-dir PATH [--device-auth] [--only ACCOUNT]...", command)
	}
	candidateRoot, err := normalizeStateRoot(storepath.StateDir())
	if err != nil {
		return fmt.Errorf("normalize candidate state root: %w", err)
	}
	retiringRoot, err := normalizeStateRoot(*retiringStateDir)
	if err != nil {
		return fmt.Errorf("normalize retiring state root: %w", err)
	}
	if err := validateEnrollmentRoots(candidateRoot, retiringRoot); err != nil {
		return err
	}
	candidateStore := rawCodexStoreForStateRoot(candidateRoot)
	retiringStore := rawCodexStoreForStateRoot(retiringRoot)
	inventory, err := inspectCodexEnrollmentInventories(candidateStore, retiringStore)
	if err != nil {
		return err
	}
	targets, err := codexEnrollmentTargets(inventory, only)
	if err != nil {
		return err
	}
	originalActive, err := snapshotActiveCodexAuth()
	if err != nil {
		return fmt.Errorf("snapshot local Codex auth: %w", err)
	}
	retiringBefore, err := snapshotStateTree(retiringStore.Dir)
	if err != nil {
		return fmt.Errorf("snapshot retiring state tree: %w", err)
	}

	pending := make([]accounts.StoredCodexAccount, 0, len(targets))
	for _, target := range targets {
		if _, enrolled := inventory.candidateByEmail[strings.ToLower(strings.TrimSpace(target.Email))]; !enrolled {
			pending = append(pending, target)
		}
	}
	if len(pending) == 0 {
		if err := verifyEnrollmentSourcesUnchanged(originalActive, retiringStore.Dir, retiringBefore); err != nil {
			return err
		}
		if codexEnrollmentComplete(inventory) {
			fmt.Fprintln(r.out, "Candidate already contains the complete isolated Codex account inventory. No enrollment needed.")
			return nil
		}
		if len(only) == 0 || !selectedCodexEnrollmentComplete(inventory, targets) {
			return errCodexIsolationCheckFailed
		}
		fmt.Fprintf(r.out, "Selected Codex OAuth account(s) are already enrolled. Candidate contains %d of %d retiring Codex OAuth identities. Full activation preflight remains blocked until the inventory is complete.\n", len(inventory.candidateByEmail), len(inventory.retiringByEmail))
		return nil
	}

	if len(only) == 0 {
		fmt.Fprintf(r.out, "Found %d retiring Codex OAuth account(s); %d require isolated enrollment.\n", len(inventory.retiring), len(pending))
	} else {
		fmt.Fprintf(r.out, "Selected %d of %d retiring Codex OAuth account(s); %d require isolated enrollment.\n", len(targets), len(inventory.retiring), len(pending))
	}
	fmt.Fprintln(r.out, "Each login uses a temporary CODEX_HOME; local Codex auth and the retiring state tree will not be changed.")
	names := codexRecordNames(inventory.retiring)
	for index, target := range pending {
		name := names[target.Email]
		fmt.Fprintf(r.out, "\nSign in as %s (%d/%d).\n", name, index+1, len(pending))
		auth, email, err := r.isolatedCodexLogin(ctx, *deviceAuth, "")
		if err != nil {
			return fmt.Errorf("isolated login for %s: %w", name, err)
		}
		if err := verifyEnrollmentSourcesUnchanged(originalActive, retiringStore.Dir, retiringBefore); err != nil {
			return err
		}
		inventory, err = inspectCodexEnrollmentInventories(candidateStore, retiringStore)
		if err != nil {
			return err
		}
		if err := validateFreshEnrollmentAuth(auth, email, target, inventory); err != nil {
			return err
		}

		err = proxy.PublishAccountDiskMutation(ctx, candidateStore.StoreDir(), func() (bool, error) {
			if err := verifyEnrollmentSourcesUnchanged(originalActive, retiringStore.Dir, retiringBefore); err != nil {
				return false, err
			}
			latest, err := inspectCodexEnrollmentInventories(candidateStore, retiringStore)
			if err != nil {
				return false, err
			}
			selector := strings.ToLower(strings.TrimSpace(target.Email))
			if _, exists := latest.candidateByEmail[selector]; exists {
				return false, fmt.Errorf("candidate account %s changed during enrollment; rerun to resume", name)
			}
			if err := validateFreshEnrollmentAuth(auth, email, target, latest); err != nil {
				return false, err
			}
			enrolled := target
			enrolled.Auth = auth
			enrolled.Auth.RefreshFailure = nil
			enrolled.OAuthCredentialOrigin = accounts.CodexOAuthOriginIsolatedServerLogin
			enrolled.MigrationBatchID = ""
			enrolled.Breadcrumbs = nil
			if err := candidateStore.SaveStored(enrolled); err != nil {
				return false, err
			}
			return true, nil
		})
		if err != nil {
			return fmt.Errorf("publish isolated credential for %s: %w", name, err)
		}
		fmt.Fprintf(r.out, "Enrolled %s (%d remaining).\n", name, len(pending)-index-1)
	}

	if err := verifyEnrollmentSourcesUnchanged(originalActive, retiringStore.Dir, retiringBefore); err != nil {
		return err
	}
	inventory, err = inspectCodexEnrollmentInventories(candidateStore, retiringStore)
	if err != nil {
		return err
	}
	if !selectedCodexEnrollmentComplete(inventory, targets) {
		return fmt.Errorf("selected Codex isolation comparison failed: %w", errCodexIsolationCheckFailed)
	}
	if !codexEnrollmentComplete(inventory) {
		if len(only) == 0 {
			return fmt.Errorf("final Codex isolation comparison failed: %w", errCodexIsolationCheckFailed)
		}
		fmt.Fprintf(r.out, "\nEnrolled %d selected Codex OAuth account(s). Candidate contains %d of %d retiring Codex OAuth identities; local Codex auth and the retiring account store are unchanged. This partial candidate is suitable for offline or canary validation, but full activation preflight remains blocked until the inventory is complete.\n", len(pending), len(inventory.candidateByEmail), len(inventory.retiringByEmail))
		return nil
	}
	fmt.Fprintf(r.out, "\nEnrolled %d Codex OAuth account(s). Candidate and retiring Codex OAuth inventories match; local Codex auth and the retiring account store are unchanged.\n", len(pending))
	return nil
}

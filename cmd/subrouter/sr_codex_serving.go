package main

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// codexNotServing is one stored Codex record the daemon refuses, and why. A
// view names it by name, never by its stored key (Email, PATCHES §87).
type codexNotServing struct {
	accounts.StoredCodexAccount
	// name is what every view prints for it (codexRecordNames).
	name string
	// active is the account ~/.codex holds.
	active  bool
	refusal accounts.CodexServingRefusal
}

// pinEmail is the login email `codex add` pins for the record, "" when it
// has none that is an address.
func (account codexNotServing) pinEmail() string {
	return pinnableCodexEmail(account.LoginEmail())
}

// storeError is err, from the Codex store about this record, read with the
// record's name where the store quotes its stored key, as the store's errors
// do (%q): the store speaks in keys, a person reads names (PATCHES §87).
// errors.Is and errors.As still see err. nil stays nil.
func (account codexNotServing) storeError(err error) error {
	if err == nil {
		return nil
	}
	return codexNamedStoreError{err: err, key: account.Email, name: account.name}
}

type codexNamedStoreError struct {
	err       error
	key, name string
}

func (e codexNamedStoreError) Error() string {
	return strings.ReplaceAll(e.err.Error(), strconv.Quote(e.key), strconv.Quote(e.name))
}

func (e codexNamedStoreError) Unwrap() error { return e.err }

// codexServingReport is the daemon's answer for every Codex record in a
// store: refusals by stored key, "" for a record it serves, and the records
// it refuses, in store order.
type codexServingReport struct {
	refusals   map[string]accounts.CodexServingRefusal
	notServing []codexNotServing
}

// readCodexServing asks accounts.CodexServingCheck about every stored Codex
// record. It reads the Codex store and ~/.codex files and nothing else, so it
// works in a shell whose macOS login session has ended (PATCHES §47).
func readCodexServing(store accounts.CodexStore) (codexServingReport, error) {
	stored, err := store.ListStored()
	if err != nil {
		return codexServingReport{}, err
	}
	return codexServingAnswers(stored), nil
}

// codexServingAnswers is the daemon's answer for each Codex record of stored.
// It reads ~/.codex and nothing else, so a read-only inspection
// (isolation-check) can ask it of a list it read without a lock.
func codexServingAnswers(stored []accounts.StoredCodexAccount) codexServingReport {
	check := accounts.ReadCodexServingCheck()
	active := codexActiveRecord(stored)
	names := codexRecordNames(stored)
	report := codexServingReport{refusals: make(map[string]accounts.CodexServingRefusal, len(stored))}
	for _, account := range stored {
		if account.ProviderOrDefault() != accounts.ProviderCodex {
			continue
		}
		refusal := check.Refusal(account)
		report.refusals[account.Email] = refusal
		if refusal == "" {
			continue
		}
		report.notServing = append(report.notServing, codexNotServing{
			StoredCodexAccount: account,
			name:               names[account.Email],
			active:             account.Email == active,
			refusal:            refusal,
		})
	}
	return report
}

// codexActiveRecord is the stored key of the OAuth record of stored that
// ~/.codex holds: the table's active mark (CodexStore.DetectActiveAccount),
// read from a list instead of a locked store. An unreadable ~/.codex, or one
// that two records answer to, marks none.
func codexActiveRecord(stored []accounts.StoredCodexAccount) string {
	auth, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil || !ok || auth.Tokens == nil || auth.Tokens.IDToken == "" {
		return ""
	}
	if _, err := accounts.CodexOAuthIdentifier(auth); err != nil {
		return ""
	}
	match := ""
	for _, account := range stored {
		if account.ProviderOrDefault() != accounts.ProviderCodex || account.IsAPIKey() || !accounts.SameCodexOAuthIdentity(account.Auth, auth) {
			continue
		}
		if match != "" {
			return ""
		}
		match = account.Email
	}
	return match
}

// codexRecordLabel is the name the local table and `sr status --json` give
// a stored Codex OAuth record: its login email (PATCHES §87). It is not
// DisplayName, which prefers an explicit label and gives an owner-keyed
// record with no plan claim a "[workspace ...]" suffix the row does not show.
func codexRecordLabel(account accounts.StoredCodexAccount) string {
	return strings.TrimSpace(account.LoginEmail())
}

// codexRecordNames is, by stored key, the name a view that lists stored Codex
// records prints for each of records: its label (codexRecordLabel), with the
// workspace where two share it (accounts.CodexRecordNames).
func codexRecordNames(records []accounts.StoredCodexAccount) map[string]string {
	return accounts.CodexRecordNames(records, codexRecordLabel)
}

// pinnableCodexEmail is candidate when it is an address `codex add` can pin,
// else "". A view's name may carry a workspace after it ("alice@example.com
// (workspace 1a2b3c4d)", or in square brackets), and a stored key one behind a
// "#". Neither is part of the address.
func pinnableCodexEmail(candidate string) string {
	candidate = strings.TrimSpace(candidate)
	for _, suffix := range []string{" [", " (workspace ", "#"} {
		candidate, _, _ = strings.Cut(candidate, suffix)
	}
	if session.NormalizeUserEmail(candidate) == "" {
		return ""
	}
	return candidate
}

func codexAddCommand(program, email string) string {
	if email == "" {
		return program + " codex add"
	}
	return program + " codex add " + email
}

func codexNotServingReason(refusal accounts.CodexServingRefusal, active bool) string {
	switch refusal {
	case accounts.CodexRefusalPersonalLogin:
		// An interactive-import record is the account ~/.codex holds only
		// while it is the active one; after a later switch it is the login
		// ~/.codex once held, and "is" would claim what was not checked.
		if active {
			return "it is your own Codex login (~/.codex)"
		}
		return "it came from your own Codex login (~/.codex)"
	case accounts.CodexRefusalLegacy:
		return "it was stored before isolated logins"
	default:
		return "it holds the same login as your own Codex login (~/.codex)"
	}
}

// codexNotServingWords says why the pool does not use a Codex account, and the
// command that gives the pool a login of its own for it, run at place
// (serverRowRepairPlace).
func codexNotServingWords(program, name, email, reason, place string) string {
	return fmt.Sprintf("%s does not serve the pool: %s. Give the pool its own login%s: %s", name, reason, place, codexAddCommand(program, email))
}

func codexNotServingLine(program string, account codexNotServing) string {
	reason := codexNotServingReason(account.refusal, account.active)
	if account.refusal != accounts.CodexRefusalLegacy && accounts.IsJWTExpired(account.Auth.Tokens.AccessToken, 60*time.Second) {
		reason += ". Its usage is not read, since the copy here has run out and only Codex renews that login"
	}
	return codexNotServingWords(program, account.name, account.pinEmail(), reason, "")
}

// yourOwnCodexLogin reports a renewal that the Codex store refused because the
// login is the one of ~/.codex, or was (PATCHES §162.2).
func yourOwnCodexLogin(err error) bool {
	var refusal *accounts.CodexUnisolatedCredentialError
	return errors.As(err, &refusal)
}

func codexNotServingLines(program string, notServing []codexNotServing) []string {
	lines := make([]string, 0, len(notServing)+1)
	for _, account := range notServing {
		lines = append(lines, codexNotServingLine(program, account))
	}
	if len(notServing) >= 2 {
		lines = append(lines, "All at once: "+program+" codex migrate-isolation")
	}
	return lines
}

// printCodexTargetReasons lists records by label with reason, for a command
// whose own work is the remedy (migrate-isolation, attest-legacy).
func printCodexTargetReasons(out io.Writer, targets []codexNotServing) {
	for _, target := range targets {
		fmt.Fprintf(out, "  %s: %s\n", target.name, codexNotServingReason(target.refusal, target.active))
	}
}

func codexTargetLabels(targets []codexNotServing) string {
	labels := make([]string, len(targets))
	for i, target := range targets {
		labels[i] = target.name
	}
	return strings.Join(labels, ", ")
}

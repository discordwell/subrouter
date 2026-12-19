package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// What sr shows of the serving daemon's isolation gate (PATCHES §136): a local
// Codex record the daemon refuses reads "not serving" in its Status cell and
// in `sr list`, gets a line under the local table naming it, its reason and
// the command that fixes it, and carries serving/not_serving_reason in
// `sr status --json`. accounts.CodexServingCheck is the one predicate; the
// daemon's gate asks the same one.

// codexNotServing is one stored Codex record the daemon refuses, named as a
// view names it: by its label, never its stored key (PATCHES §87).
type codexNotServing struct {
	// key is the record's stored key, which a local row's email holds.
	key   string
	label string
	// email is the login email `codex add` pins, "" when the record has
	// none that is an address.
	email string
	// active is the account ~/.codex holds.
	active  bool
	refusal accounts.CodexServingRefusal
}

// codexServingReport is the daemon's answer for every Codex record in this
// machine's store.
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
	// An unreadable ~/.codex marks nothing active, as the table's own mark.
	active, _ := store.DetectActiveAccount()
	check := accounts.ReadCodexServingCheck()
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
			key:     account.Email,
			label:   account.DisplayName(),
			email:   pinnableCodexEmail(account.LoginEmail()),
			active:  account.Email == active,
			refusal: refusal,
		})
	}
	return report, nil
}

// mark gives each local Codex row the daemon's answer, matched by stored key.
func (report codexServingReport) mark(rows []srUsageRow) {
	for i := range rows {
		if usageProvider(rows[i]) != accounts.ProviderCodex {
			continue
		}
		if refusal, ok := report.refusals[rows[i].email]; ok {
			rows[i].servingChecked, rows[i].servingRefusal = true, refusal
		}
	}
}

// codexNotServingIn is the refused records that rows show.
func codexNotServingIn(rows []srUsageRow, notServing []codexNotServing) []codexNotServing {
	var shown []codexNotServing
	for _, account := range notServing {
		if slices.ContainsFunc(rows, func(row srUsageRow) bool { return row.servingChecked && row.email == account.key }) {
			shown = append(shown, account)
		}
	}
	return shown
}

// pinnableCodexEmail is candidate when it is an address `codex add` can pin,
// else "". A view's name may carry a workspace suffix ("alice@example.com
// [workspace 1a2b3c4d]"), which is not part of the address.
func pinnableCodexEmail(candidate string) string {
	candidate = strings.TrimSpace(candidate)
	if index := strings.Index(candidate, " ["); index > 0 {
		candidate = candidate[:index]
	}
	if session.NormalizeUserEmail(candidate) == "" {
		return ""
	}
	return candidate
}

// codexAddCommand is the isolated add that gives the pool its own login for
// email; with no address it is the add alone.
func codexAddCommand(program, email string) string {
	if email == "" {
		return program + " codex add"
	}
	return program + " codex add " + email
}

func codexNotServingReason(account codexNotServing) string {
	switch account.refusal {
	case accounts.CodexRefusalPersonalLogin:
		// An interactive-import record is the account ~/.codex holds only
		// while it is the active one; after a later switch it is the login
		// ~/.codex once held, and "is" would claim what was not checked.
		if account.active {
			return "it is your own Codex login (~/.codex)"
		}
		return "it came from your own Codex login (~/.codex)"
	case accounts.CodexRefusalLegacy:
		return "it was stored before isolated logins"
	default:
		return "it holds the same login as your own Codex login (~/.codex)"
	}
}

// codexNotServingLine names one refused record, why, and the command that
// gives the pool its own login for it.
func codexNotServingLine(program string, account codexNotServing) string {
	return fmt.Sprintf("%s does not serve the pool: %s. Give the pool its own login: %s",
		account.label, codexNotServingReason(account), codexAddCommand(program, account.email))
}

// printCodexNotServing follows the local table: one line per refused record
// and, for two or more, the command that re-logs them all.
func printCodexNotServing(out io.Writer, program string, notServing []codexNotServing) {
	if len(notServing) == 0 {
		return
	}
	for _, account := range notServing {
		fmt.Fprintln(out, "  "+codexNotServingLine(program, account))
	}
	if len(notServing) >= 2 {
		fmt.Fprintf(out, "  All at once: %s codex migrate-isolation\n", program)
	}
	fmt.Fprintln(out)
}

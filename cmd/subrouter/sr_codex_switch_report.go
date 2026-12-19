package main

import (
	"fmt"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A switch or an import says what it cost the pool (PATCHES §136). Under the
// isolated-Codex model (owner decision 1) exporting a pool account to ~/.codex
// takes it out of serving, the switch's pre-sync can overwrite a second pool
// record with ~/.codex's own login, and `sr import` makes or overwrites a
// record from that login; the daemon refuses all of them. The behaviour stays;
// these lines say it, one per record, with the add that gives the pool its own
// login again.

// codexServingBefore is the daemon's answer for each record of store, read
// before a command changes their provenance, from the serving report sr
// status reads (readCodexServing), and whether a line may say a record
// started or stopped serving: only when this machine's daemon serves store
// (readCodexDaemonStore) and the report could be read.
func codexServingBefore(store accounts.CodexStore) (codexServingReport, bool) {
	if !readCodexDaemonStore(store).servesWritten() {
		return codexServingReport{}, false
	}
	report, err := readCodexServing(store)
	if err != nil {
		return codexServingReport{}, false
	}
	return report, true
}

// served reports whether the daemon serves the record stored under key.
func (report codexServingReport) served(key string) bool {
	refusal, ok := report.refusals[key]
	return ok && refusal == ""
}

func codexStoredKey(account accounts.StoredCodexAccount) string {
	return strings.ToLower(strings.TrimSpace(account.Email))
}

// codexLeftServing is the line for a stored record that served before a
// command and does not now, naming it by its login email as an add does
// (codexAdded.label, §87). exported: ~/.codex now holds this record's login
// (the switch's target, or the record `sr import` copied ~/.codex into); not
// exported: the switch's pre-sync copied ~/.codex's login over it before
// ~/.codex took another one.
func (r srRunner) codexLeftServing(account accounts.StoredCodexAccount, exported bool) string {
	what := "is now your own Codex login (~/.codex)"
	if !exported {
		what = "now holds your own Codex login, copied from ~/.codex"
	}
	return fmt.Sprintf("%s %s, so the pool no longer serves it. To give the pool its own login for it: %s codex add %s",
		account.LoginEmail(), what, r.programOrSubrouter(), account.LoginEmail())
}

// printSwitchLeftServing says which records a switch took out of serving:
// activated, when the switch demoted it, and restamped, the record the
// pre-sync overwrote, when it did; each only if it served before (before,
// from codexServingBefore). A pre-sync of the switch's own target is said
// once, as the record ~/.codex now holds.
func (r srRunner) printSwitchLeftServing(
	before codexServingReport,
	activated accounts.StoredCodexAccount, demoted bool,
	restamped accounts.StoredCodexAccount, didRestamp bool,
) {
	restampedTarget := didRestamp && codexStoredKey(restamped) == codexStoredKey(activated)
	if (demoted || restampedTarget) && before.served(activated.Email) {
		fmt.Fprintln(r.out, r.codexLeftServing(activated, true))
	}
	if didRestamp && !restampedTarget && before.served(restamped.Email) {
		fmt.Fprintln(r.out, r.codexLeftServing(restamped, false))
	}
}

// printImportServing says what `sr import` made of the record it made or
// overwrote: your own login, which the pool does not serve, and "no longer"
// when the record it overwrote served before.
func (r srRunner) printImportServing(before codexServingReport, imported accounts.StoredCodexAccount) {
	if before.served(imported.Email) {
		fmt.Fprintln(r.out, r.codexLeftServing(imported, true))
		return
	}
	fmt.Fprintf(r.out, "%s is your own Codex login (~/.codex), so the pool does not serve it. To give the pool its own login for it: %s codex add %s\n",
		imported.LoginEmail(), r.programOrSubrouter(), imported.LoginEmail())
}

// codexSwitchRefusesProvider refuses to make another provider's API key the
// active Codex credential: ~/.codex, OpenCode and pi would each take it as an
// OpenAI key. The picker refuses such a row (ensureUsageRowSwitchable) and
// `sr switch <key>` refuses it the same way (PATCHES §136).
func codexSwitchRefusesProvider(program, name string, provider accounts.Provider) error {
	if provider == "" || provider == accounts.ProviderCodex {
		return nil
	}
	return fmt.Errorf("cannot switch to %s with %s; %s credentials are selected by provider routing", name, program, provider)
}

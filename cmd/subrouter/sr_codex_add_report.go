package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
)

// codexAdded is what a finished Codex add knows to be true (PATCHES §136):
// the login it stored or uploaded, the pool that now holds it, and what that
// changed. printCodexAdded and printCodexAddsDone are the one place a Codex
// add's result is worded, for this machine's pool, a server, team and hosted
// storage, and each account migrate-isolation signs in again. They replaced
// five copies of "Local Codex auth was left unchanged.", which named neither
// the pool nor the plan.
type codexAdded struct {
	// label is the login email (§87), never the stored key.
	label string
	// plan is the login's plan claim, "" when it carries none.
	plan string
	pool codexAddPool
	// server names the server of a codexAddToServer add.
	server string
	// again: the pool already stored this account, and the login replaced
	// its credential. This machine's pool, a server that lists its accounts
	// (serverHoldsCodexLogin) and a shared account's repair know it; a shared
	// pool does not say.
	again bool
	// revived: the record replaced was one the daemon refuses to serve,
	// judged by the serving report (readCodexServing) before the save.
	revived bool
	// daemon is which store this machine's daemon serves, as far as the CLI
	// can tell (readCodexDaemonStore).
	daemon codexDaemonStore
}

type codexAddPool int

const (
	codexAddToThisMachine codexAddPool = iota
	codexAddToServer
	codexAddToTeam
	codexAddToHosted
)

// newCodexAdded is the report of a login, with label and plan read from it.
func newCodexAdded(auth accounts.CodexAuthFile, email string, pool codexAddPool) codexAdded {
	return codexAdded{label: email, plan: accounts.ExtractChatGPTPlanType(auth), pool: pool}
}

// sharedCodexPool is the pool a team or hosted add uploads to.
func sharedCodexPool(client *broker.Client) codexAddPool {
	if client.Config.HostedReady() {
		return codexAddToHosted
	}
	return codexAddToTeam
}

func (a codexAdded) where() string {
	switch a.pool {
	case codexAddToServer:
		return "server " + a.server
	case codexAddToTeam:
		return "the shared team"
	case codexAddToHosted:
		return "hosted cmux"
	default:
		return "this machine's pool"
	}
}

// headline is the add's first line, with the plan its login says
// (codexClaimPlanLabel), left out when the login does not say.
func (a codexAdded) headline() string {
	account := a.label
	if plan := codexClaimPlanLabel(a.plan); plan != "" {
		account += " (" + plan + ")"
	}
	if a.again {
		return fmt.Sprintf("Signed in again as %s: %s has the new login.", account, a.where())
	}
	return fmt.Sprintf("Added Codex account %s to %s.", account, a.where())
}

// codexClaimPlanLabel names the plan a login token's chatgpt_plan_type claim
// says, by the status table's labels (planLabel), but never a tier the claim
// cannot tell. OpenAI documents none of these strings. The one recorded
// reading of the claim on a Pro account is "pro", on an account billed $200
// (PATCHES §113.2); "prolite" and "promax" were reported for the usage
// answer's plan_type. Nothing says a Pro 100 or Pro 500 login's claim is not
// also "pro", so "pro" prints "Pro" with no number, while a claim that names
// its tier prints it. "" and "unknown" print nothing.
func codexClaimPlanLabel(claim string) string {
	switch claim = strings.TrimSpace(claim); {
	case claim == "", strings.EqualFold(claim, "unknown"):
		return ""
	case strings.EqualFold(claim, "pro"):
		return "Pro"
	}
	return planLabel(accounts.ProviderCodex, claim)
}

// printCodexAdded prints the lines of one add that are about its account. A
// server add's first line is the upload's outcome, a green check as its
// failure is a red cross, right under the upload's progress line; every
// other add's first line is set off from the `codex login` output above it.
func (r srRunner) printCodexAdded(a codexAdded) {
	if a.pool == codexAddToServer {
		r.printUploadOutcome(true, a.headline())
	} else {
		fmt.Fprintf(r.out, "\n%s\n", a.headline())
	}
	switch {
	case a.daemon.elsewhere != "":
		fmt.Fprintf(r.out, "This machine's daemon serves another account store (%s, bound with %s daemon bind-state), so it does not serve this account.\n",
			a.daemon.elsewhere, r.programOrSubrouter())
	case a.revived && a.daemon.servesWritten():
		fmt.Fprintln(r.out, "It was not serving the pool before, and now it is.")
	}
	if a.pool == codexAddToServer {
		fmt.Fprintf(r.out, "The new %s refresh token is stored on %s, not kept as your local active login.\n", a.label, a.server)
	}
}

// printCodexAddsDone closes the report of one or more adds. Every Codex
// login runs in a throwaway CODEX_HOME (isolatedCodexLogin), so the person's
// own ~/.codex is never written.
func (r srRunner) printCodexAddsDone() {
	fmt.Fprintln(r.out, "Your own Codex login (~/.codex) was not touched.")
	fmt.Fprintf(r.out, "See it with: %s status\n", r.programOrSubrouter())
}

// reportCodexAdd is the whole report of a single add.
func (r srRunner) reportCodexAdd(a codexAdded) {
	r.printCodexAdded(a)
	r.printCodexAddsDone()
}

// codexDaemonRefuses reports whether the daemon refuses to serve the stored
// record account, by the serving report sr status reads (readCodexServing).
// A store it cannot read says no: the report claims only what it checked.
func codexDaemonRefuses(store accounts.CodexStore, account accounts.StoredCodexAccount) bool {
	report, err := readCodexServing(store)
	return err == nil && report.refusals[account.Email] != ""
}

// codexDaemonStore is which account store this machine's daemon serves, as
// far as the CLI can tell (PATCHES §136): the store a command writes, another
// store `sr daemon bind-state` bound it to (elsewhere), or unknown, when a
// binding is there and cannot be read. Only when it serves the written store
// may a line say a record of that store started or stopped serving: the add
// report, and the lines a switch and an import print, all ask it.
type codexDaemonStore struct {
	elsewhere string
	unknown   bool
}

func (d codexDaemonStore) servesWritten() bool { return !d.unknown && d.elsewhere == "" }

// readCodexDaemonStore reads the binding of the store a command writes. A
// binding to that same store (a supervised daemon on the default state) is
// no binding.
func readCodexDaemonStore(store accounts.CodexStore) codexDaemonStore {
	binding, found, err := readLocalServingStoreBinding(store)
	if err != nil {
		return codexDaemonStore{unknown: true}
	}
	if !found {
		return codexDaemonStore{}
	}
	written := store.Dir
	if resolved, err := filepath.EvalSymlinks(written); err == nil {
		written = resolved
	}
	if filepath.Clean(written) == filepath.Clean(binding.AccountsDir) {
		return codexDaemonStore{}
	}
	return codexDaemonStore{elsewhere: binding.AccountsDir}
}

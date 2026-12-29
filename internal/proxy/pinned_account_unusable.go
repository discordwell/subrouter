package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// A pinned account whose credential is dead (PATCHES section 28, from upstream
// #429 / 19bb33b).
//
// The caller's own X-Subrouter-Account-ID pin disarms every failover stage --
// peer, Fable/Bedrock, Opus substitution, Azure, usage and overload failover --
// and refreshSelectedAccount hands the pinned account's refresh error straight
// back instead of failing over. So a pin on an account whose refresh token is
// dead used to end in the handler's no-account 503. Claude Code reads a 503 as
// retryable and retried it ten times, each retry re-running the same doomed
// refresh against the token endpoint, and the user got a raw refresh error at
// the end with nothing saying the pin was the problem. The pin cannot be served
// until someone re-adds the account (or Anthropic lifts a hold), so the honest
// answer is final: 403 with x-should-retry: false, which the Anthropic and
// OpenAI SDKs both honour, in the provider's own error shape so the client
// prints the message.
//
// Three things differ from upstream, each load-bearing here:
//
//  1. pinnedAccountCannotRecover asks refreshFailureIsTransient FIRST, the order
//     refreshSelectedAccount keeps (PATCHES section 20). The pinned early return
//     there comes before its transient test, so a refresh that reached no
//     verdict -- the token endpoint's 429/5xx, a network failure, the client's
//     own cancel, a credential store that did not answer -- arrives here raw.
//     That must stay the retryable 503 it was: the next attempt may well
//     succeed. Upstream tests only the terminal list, so a 5xx whose body
//     echoes a terminal marker would be answered as final.
//  2. The gate is the caller's own selector (forcedAccountID), never the header's
//     mere presence nor forcedAccountSelection: a session lease installs
//     X-Subrouter-Account-ID itself and recovers from a dead account by
//     re-leasing, and a placement the router makes for a peer (a targeted
//     forward) must stay a 503 the deciding side reads as a decline and
//     recomputes around. Neither may be told "never retry". forcedAccountSelection
//     may grow to cover such placements; forcedAccountID is only ever the
//     caller's X-Subrouter-Account-ID.
//  3. The hint names commands this CLI has. There is no `sr codex proxy` here:
//     a Codex pin comes from SUBROUTER_CODEX_ACCOUNT_ID.

// accountOnHold reports Anthropic's account_on_hold refusal: the account is
// restricted by Anthropic, and no re-login fixes it. It is deliberately NOT on
// isTerminalCredentialError's list, so the credential failure cache and the
// long credential hold are unchanged by this port. An unpinned request fails
// over on it (refreshFailureCannotServe, PATCHES §35) with the short mark.
func accountOnHold(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "account_on_hold")
}

// claudeSetupTokenExpired reports the store's refusal of an expired one-year
// setup token (claude.longLivedCredentialError): the one Claude credential
// failure whose repair is a new setup token rather than a browser sign-in.
func claudeSetupTokenExpired(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "setup token expired")
}

// SignInHelps reports whether said, which is what a row says of an account's login, is a
// trouble that a new sign-in ends, or a new key. The table of `sr status` and the needs
// go by it. An account on hold, a file that may not be read and a renewal that the
// provider has not judged are none.
func SignInHelps(said string) bool {
	return !signInIsNoUse.MatchString(said) && (signInEnds.MatchString(said) || LoginEnded(said))
}

var (
	signInIsNoUse = regexp.MustCompile(`(?i)account_on_hold|permission denied`)
	signInEnds    = regexp.MustCompile(`(?i)(^|[\s(:"'])401\b|unauthorized|reauth|cannot be read from|refresh failed[: (]+40\d`)
)

// ClaudeRepair is how a Claude login is repaired that failed with cause, and the command,
// typed at the machine where the person sits. box holds the account, "" for that machine
// itself. Only a one-year setup token is minted anew. Every other login is signed in again
// in place (PATCHES §36), and goes to the box that has the name by itself (§109).
func ClaudeRepair(name, box string, cause error) (verb, command string) {
	switch {
	case !claudeSetupTokenExpired(cause):
		return "re-auth", "sr claude addr " + name
	case box != "":
		return "re-add", "sr claude add " + name + " && sr claude push " + name + " " + box
	}
	return "re-add", "sr claude add " + name
}

// CodexRepair is the same for a login of Codex. email is "" where none is known.
func CodexRepair(program, email, box string) string {
	command := strings.TrimSpace(program + " codex add " + email)
	if box != "" {
		command = "SUBROUTER_CODEX_SERVER=" + box + " " + command
	}
	return command
}

// loginRepairs are the commands that give an account a login or a key that works, by its provider.
var loginRepairs = map[accounts.Provider]struct {
	mode    accounts.AuthMode
	command func(a heldAccount) string
}{
	accounts.ProviderClaude: {accounts.AuthModeOAuth, func(a heldAccount) string {
		_, command := ClaudeRepair(a.ID, a.box, errors.New(cmp.Or(a.Error, a.LoginUnusable)))
		return command
	}},
	accounts.ProviderCodex: {accounts.AuthModeOAuth, func(a heldAccount) string { return CodexRepair("sr", a.address(), a.box) }},
	accounts.ProviderKimi: {accounts.AuthModeOAuth, func(a heldAccount) string {
		command := "sr add kimi " + strings.TrimPrefix(a.ID, "kimi-subscription:")
		if a.box != "" {
			command = "SUBROUTER_SERVER=" + a.box + " " + command
		}
		return command
	}},
	accounts.ProviderGrok:      {accounts.AuthModeOAuth, func(a heldAccount) string { return whereItIs(a.box, "sr add grok") }},
	accounts.ProviderQwenToken: {accounts.AuthModeAPIKey, func(a heldAccount) string { return whereItIs(a.box, "sr add-key --provider qwen-token") }},
}

// whereItIs is a command that acts on the machine where it is typed alone.
func whereItIs(box, command string) string {
	if box != "" {
		return "on " + box + ", " + command
	}
	return command
}

// CodexLoginEmail is the first of names that is an address `sr codex add` can pin, or
// "". A name may carry a workspace after it ("alice@example.com (workspace 1a2b3c4d)",
// or in square brackets), and a stored key one behind a "#". Neither is part of the
// address. A stored key may also be an opaque codex-owner-<hash>, which is none.
func CodexLoginEmail(names ...string) string {
	for _, name := range names {
		for _, suffix := range []string{" [", " (workspace ", "#"} {
			name, _, _ = strings.Cut(name, suffix)
		}
		if name = strings.TrimSpace(name); session.NormalizeUserEmail(name) != "" {
			return name
		}
	}
	return ""
}

// pinnedAccountCannotRecover reports whether a pinned account's failure is a
// verdict no retry can change: a dead credential or an Anthropic hold. A
// failure that reached no verdict is never one, whatever its text says.
func pinnedAccountCannotRecover(ctx context.Context, err error) bool {
	if err == nil || refreshFailureIsTransient(ctx, err) {
		return false
	}
	return accountOnHold(err) || isTerminalCredentialError(err)
}

// pinnedAccountHints returns how to revive the account and how to pin another
// one, in this fork's CLI. Providers without a single re-add or pin command get
// the plain instruction rather than a command that does not exist.
//
// A Claude pin names the account, so the command carries that name. It is run
// where the person sits, also when a server holds the account: the new login
// goes on to it (PATCHES §109). Which command depends on the login (§36): a dead
// OAuth refresh token is signed in again in place with `sr claude addr
// <name>`, and only an expired one-year setup token is re-minted with `sr
// claude add <name>`. This said `sr add claude` for both -- the setup-token
// verb, which turns an OAuth account into a setup token and refuses without a
// name.
func pinnedAccountHints(provider accounts.Provider, accountID string, cause error) (readd, repin string) {
	switch provider {
	case accounts.ProviderClaude:
		repin = "Pick another account (sr claude proxy --account) or launch pooled (sr claude proxy)."
		verb, command := ClaudeRepair(accountID, "", cause)
		return fmt.Sprintf("%s it with '%s'", verb, command), repin
	case accounts.ProviderCodex:
		return "re-add it with 'sr add codex'", "Set SUBROUTER_CODEX_ACCOUNT_ID to another account, or unset it to launch pooled."
	}
	readd = "re-add it"
	if repair, known := loginRepairs[schedulerAccountProvider(provider)]; known {
		readd += " with '" + repair.command(heldAccount{AccountUsageStatus: AccountUsageStatus{AccountStatus: AccountStatus{ID: accountID}}}) + "'"
	}
	return readd, "Pin another account or launch pooled."
}

// writePinnedAccountUnusable answers a pinned request whose account cannot
// serve with a non-retryable 403 in the provider's error shape.
func writePinnedAccountUnusable(w http.ResponseWriter, r *http.Request, provider accounts.Provider, accountID string, cause error) {
	progressOf(r.Context()).isLetDown() // by the provider, which takes that login no more
	readd, repin := pinnedAccountHints(provider, accountID, cause)
	reason := "its credential needs re-login (refresh token invalid or expired); " + readd
	if !refusedByProvider(cause) {
		reason = "its login " + failedHere(cause, readd)
	}
	if provider == accounts.ProviderClaude && claudeSetupTokenExpired(cause) {
		reason = "its one-year setup token has expired, and a setup token does not renew; " + readd
	}
	if accountOnHold(cause) {
		reason = "it is restricted by Anthropic (account_on_hold); re-login does not lift that"
	}
	message := fmt.Sprintf("subrouter: pinned account %q is unusable: %s. %s", accountID, reason, repin)
	var body []byte
	if provider == accounts.ProviderClaude {
		body, _ = json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]string{"type": "permission_error", "message": message},
		})
	} else {
		body, _ = json.Marshal(map[string]any{
			"error": map[string]string{"type": "invalid_request_error", "code": "account_unusable", "message": message},
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write(body)
}

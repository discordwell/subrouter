package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// serverAccountDeleteReply is what DELETE /_subrouter/accounts answers: the
// stores it removed from, and (since PATCHES §136) the removed Codex record's
// display name.
type serverAccountDeleteReply struct {
	RemovedFrom []string `json:"removed_from"`
	CodexLabel  string   `json:"codex_label"`
}

// deleteServerAccount removes one provider's account from a server, `sr claude
// remove <name> --server <server>` for Claude and `sr remove <account>` with a
// server selected for Codex, and says what the server says it removed
// (PATCHES §136).
//
// It sends only the DELETE: the account-import token may remove but cannot
// list, so the removal never needs a list. provider=<provider> scopes the
// server to that store and, for Codex, to the record the whole name finds. A
// build before §136 ignores the parameter, removes from both stores, and
// matches a Codex record by any unique part of its email. Its reply's
// removed_from still names what went, so a store this command did not ask for
// is said plainly, and a Codex removal it reports without codex_label is said
// to have been matched loosely.
func (r srRunner) deleteServerAccount(ctx context.Context, server srServerConfig, name string, provider accounts.Provider) error {
	query := url.Values{"account": {name}, "confirm": {name}, "provider": {string(provider)}}
	// Upstream's control-request transport policy (c96c072, f97faf2): the
	// base URL is verified (HTTPS, loopback, or a verified tailnet node) and
	// the client is pinned to it. When the private URL is out of reach, the
	// same DELETE goes to the box's public admin path, if the entry has one
	// (PATCHES §43.2). Errors carry the request URL, so they are redacted.
	res, via, err := r.doServerAdmin(ctx, server, serverAdminCall{
		method:  http.MethodDelete,
		path:    "/_subrouter/accounts?" + query.Encode(),
		timeout: 15 * time.Second,
		quiet:   true,
	})
	if err != nil {
		return fmt.Errorf("delete %s on %s: %w", name, server.Name, redactServerRequestError(err, server))
	}
	defer res.Body.Close()
	kind := providerDisplayName(provider)
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		if provider == accounts.ProviderCodex {
			return fmt.Errorf("server %s has no Codex account named %q; to remove one from this machine instead: SUBROUTER_CODEX_SERVER=local %s remove %s",
				server.Name, name, r.programOrSubrouter(), name)
		}
		return fmt.Errorf("server %s has no %s account named %q", server.Name, kind, name)
	case http.StatusConflict:
		return fmt.Errorf("server %s holds more than one %s account named %q; name one by the ID `%s list --ids` prints; nothing was removed",
			server.Name, kind, name, r.programOrSubrouter())
	default:
		return fmt.Errorf("delete %s on %s: HTTP %d", name, server.Name, res.StatusCode)
	}
	var reply serverAccountDeleteReply
	// A reply that cannot be read says nothing about where; the 200 still
	// says something went.
	_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&reply)
	where := "server " + server.Name
	if via == viaPublicAdmin {
		where += " (via public admin)"
	}
	if len(reply.RemovedFrom) == 0 {
		fmt.Fprintf(r.out, "Removed %q from %s.\n", name, where)
		return nil
	}
	removed := map[accounts.Provider]bool{}
	for _, store := range reply.RemovedFrom {
		removed[accounts.Provider(store)] = true
	}
	switch {
	case !removed[provider]:
	case provider == accounts.ProviderCodex && reply.CodexLabel == "":
		fmt.Fprintf(r.out, "Removed the Codex account matching %q from %s.\n", name, where)
		fmt.Fprintf(r.errOut, "Warning: server %s runs an older build, which matches a Codex account by any part of its email; "+
			"the server needs this build.\n", server.Name)
	case provider == accounts.ProviderCodex:
		fmt.Fprintf(r.out, "Removed Codex account %s from %s.\n", reply.CodexLabel, where)
	default:
		fmt.Fprintf(r.out, "Removed %s account %s from %s.\n", kind, name, where)
	}
	other, otherWhat := accounts.ProviderCodex, fmt.Sprintf("a Codex account matching %q", name)
	if provider == accounts.ProviderCodex {
		other, otherWhat = accounts.ProviderClaude, fmt.Sprintf("its Claude account named %q", name)
	}
	if !removed[other] {
		return nil
	}
	const olderBuild = "it runs an older build, which ignores the provider it is asked to remove from; the server needs this build"
	if removed[provider] {
		return fmt.Errorf("server %s also removed %s: %s", server.Name, otherWhat, olderBuild)
	}
	return fmt.Errorf("server %s has no %s account named %q, but it removed %s: %s", server.Name, kind, name, otherWhat, olderBuild)
}

// storedRemovalMiss is local `sr remove`'s answer when selector names no one
// record (PATCHES §136): a name two records share says so and points at the
// IDs; a fragment of a login email or label gets the accounts it is part of,
// as reset answers a near miss (PATCHES §46.7), and nothing is removed.
func (r srRunner) storedRemovalMiss(selector string, findErr error) error {
	if errors.Is(findErr, accounts.ErrAmbiguousStoredName) {
		return fmt.Errorf("%w; name one by the ID `%s list --ids` prints; nothing was removed", findErr, r.programOrSubrouter())
	}
	if findErr != nil {
		return findErr
	}
	all, err := r.store.ListStored()
	if err != nil {
		return err
	}
	fragment := strings.ToLower(selector)
	var near []string
	for _, account := range all {
		// The login email and an explicit label, not DisplayName: its
		// "[workspace ...]" suffix would make "wor" a fragment of every
		// owner-keyed record.
		if !strings.Contains(strings.ToLower(account.LoginEmail()), fragment) &&
			!strings.Contains(strings.ToLower(account.Label), fragment) {
			continue
		}
		if name := r.storedRemovalName(account); !slices.Contains(near, name) {
			near = append(near, name)
		}
	}
	if len(near) == 0 {
		return fmt.Errorf("no account found matching %q", selector)
	}
	slices.Sort(near)
	if len(near) > 3 {
		near = near[:3]
	}
	return fmt.Errorf("no account is named %q; did you mean %s? nothing was removed", selector, strings.Join(near, " or "))
}

// storedRemovalName is the name to suggest for account: the shortest one that
// `sr remove` resolves to it alone. That is an API key's label, else its login
// email (PATCHES §87), else, when two workspaces share that email, its stored
// key, which is what `sr list --ids` prints.
func (r srRunner) storedRemovalName(account accounts.StoredCodexAccount) string {
	candidates := []string{account.LoginEmail()}
	if account.IsAPIKey() {
		candidates = []string{account.APIKeyLabel(), account.LoginEmail()}
	}
	for _, name := range candidates {
		if found, ok, err := r.store.FindStoredByName(name); err == nil && ok && found.Email == account.Email {
			return name
		}
	}
	return account.Email
}

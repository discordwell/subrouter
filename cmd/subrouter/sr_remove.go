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
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// serverAccountDelete is a server's answer to DELETE /_subrouter/accounts:
// its status, the body of a refusal, and on a 200 the stores it removed from
// and (since PATCHES §136) the removed Codex record's display name.
type serverAccountDelete struct {
	status      int
	via         serverAdminVia
	refusal     string
	RemovedFrom []string `json:"removed_from"`
	CodexLabel  string   `json:"codex_label"`
}

// fromOlderBuild reports the refusal a build before PATCHES §136 gives a
// provider-scoped request: it checks confirm against the bare account name
// before it touches any store, so "<provider>:<name>" is refused there and
// nowhere else.
func (d serverAccountDelete) fromOlderBuild() bool {
	return d.status == http.StatusBadRequest && strings.Contains(d.refusal, "confirm must repeat the account id")
}

// deleteServerAccount removes one provider's account from a server, `sr claude
// remove <name> --server <server>` for Claude and `sr remove <account>` with a
// server selected for Codex, and says what the server says it removed
// (PATCHES §136).
//
// It sends only the DELETE: the account-import token may remove but cannot
// list, so the removal never needs a list. provider=<provider> scopes the
// server to that store and, for Codex, to the record the whole name finds, and
// confirm repeats the name as "<provider>:<name>". A build before §136
// ignores provider, removes from both stores and matches a Codex record by any
// unique part of its email; it refuses that confirm before it touches a store,
// so it never acts on this request. A Codex removal stops there, and nothing
// is removed. A Claude removal, which that route served before §136, is sent
// again as the route knows it, and anything it removed besides the Claude
// account is said plainly.
func (r srRunner) deleteServerAccount(ctx context.Context, server srServerConfig, name string, provider accounts.Provider) error {
	kind := providerDisplayName(provider)
	answer, err := r.sendServerAccountDelete(ctx, server, name, string(provider)+":"+name, provider)
	if err != nil {
		return err
	}
	older := answer.fromOlderBuild()
	if older && provider == accounts.ProviderCodex {
		return fmt.Errorf("server %s runs an older build, which removes a Codex account by any part of its email and a Claude account of the same name; nothing was removed. The server needs this build",
			server.Name)
	}
	if older {
		if answer, err = r.sendServerAccountDelete(ctx, server, name, name, provider); err != nil {
			return err
		}
	}
	switch answer.status {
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
	case http.StatusInternalServerError:
		if older {
			return fmt.Errorf("server %s runs an older build, which failed the removal of %q with HTTP 500, as it does when more than one of its Codex accounts' emails contain the name. The server needs this build",
				server.Name, name)
		}
		return fmt.Errorf("delete %s on %s: HTTP 500", name, server.Name)
	default:
		return fmt.Errorf("delete %s on %s: HTTP %d", name, server.Name, answer.status)
	}
	where := "server " + server.Name
	if answer.via == viaPublicAdmin {
		where += " (via public admin)"
	}
	removedCodex := slices.Contains(answer.RemovedFrom, string(accounts.ProviderCodex))
	removedAsked := slices.Contains(answer.RemovedFrom, string(provider))
	if removedAsked {
		label := name
		if provider == accounts.ProviderCodex && answer.CodexLabel != "" {
			// The name views print for the record (PATCHES §87), so one named
			// by its stored key is not reported by the key.
			label = answer.CodexLabel
		}
		fmt.Fprintf(r.out, "Removed %s account %s from %s.\n", kind, label, where)
	}
	const olderBuild = "it runs an older build, which ignores the provider it is asked to remove from; the server needs this build"
	switch {
	case older && removedCodex && removedAsked:
		return fmt.Errorf("server %s also removed a Codex account matching %q: %s", server.Name, name, olderBuild)
	case older && removedCodex:
		return fmt.Errorf("server %s has no %s account named %q, but it removed a Codex account matching %q: %s", server.Name, kind, name, name, olderBuild)
	case !removedAsked:
		return fmt.Errorf("server %s answered the removal of %q without saying it removed a %s account", server.Name, name, kind)
	}
	return nil
}

// sendServerAccountDelete sends the one DELETE and reads its answer. Upstream's
// control-request transport policy (c96c072, f97faf2): the base URL is
// verified (HTTPS, loopback, or a verified tailnet node) and the client is
// pinned to it. When the private URL is out of reach, the same DELETE goes to
// the box's public admin path, if the entry has one (PATCHES §43.2). Errors
// carry the request URL, so they are redacted.
func (r srRunner) sendServerAccountDelete(ctx context.Context, server srServerConfig, name, confirm string, provider accounts.Provider) (serverAccountDelete, error) {
	query := url.Values{"account": {name}, "confirm": {confirm}, "provider": {string(provider)}}
	res, via, err := r.doServerAdmin(ctx, server, serverAdminCall{
		method:  http.MethodDelete,
		path:    "/_subrouter/accounts?" + query.Encode(),
		timeout: 15 * time.Second,
		quiet:   true,
	})
	if err != nil {
		return serverAccountDelete{}, fmt.Errorf("delete %s on %s: %w", name, server.Name, redactServerRequestError(err, server))
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	answer := serverAccountDelete{status: res.StatusCode, via: via}
	if res.StatusCode != http.StatusOK {
		answer.refusal = string(body)
		return answer, nil
	}
	// A reply that cannot be read names no store, which is said as such.
	_ = json.Unmarshal(body, &answer)
	return answer, nil
}

// removeTarget is the one account `remove` names (PATCHES §136): a single
// positional that is neither blank nor a flag. Anything else is a usage error
// before any store or server is read, so `remove --help` or `remove ""` never
// reaches a server as a name, and a blank name never stands for every account.
func removeTarget(program string, args []string) (string, error) {
	if len(args) == 2 {
		if name := strings.TrimSpace(args[1]); name != "" && !strings.HasPrefix(name, "-") {
			return name, nil
		}
	}
	return "", fmt.Errorf("usage: %s remove <account>", program)
}

// storedRemovalMiss is local `sr remove`'s answer when selector names no one
// record (PATCHES §136): a name two records share says so and points at the
// IDs; a fragment of a login email or label gets the accounts it is part of,
// as reset answers a near miss (PATCHES §46.7), and nothing is removed. Both
// name accounts by their labels, never their stored keys (PATCHES §87).
func (r srRunner) storedRemovalMiss(selector string, findErr error) error {
	if errors.Is(findErr, accounts.ErrAmbiguousStoredName) {
		return fmt.Errorf("more than one account is named %q; name one by the ID `%s list --ids` prints; nothing was removed",
			selector, r.programOrSubrouter())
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

// storedRemovalName is the name to suggest for account: an API key's label
// when `sr remove` resolves it to that key alone, else its login email
// (PATCHES §87). An email two workspaces share is suggested once; removing it
// then answers with the pointer to the IDs.
func (r srRunner) storedRemovalName(account accounts.StoredCodexAccount) string {
	if account.IsAPIKey() {
		label := account.APIKeyLabel()
		if found, ok, err := r.store.FindStoredByName(label); err == nil && ok && found.Email == account.Email {
			return label
		}
	}
	return account.LoginEmail()
}

// wholeNameClaudeProfile is the profile local `sr claude remove` names
// (PATCHES §136): the one named exactly selector, else the one whose name
// differs from it only in case. Two such profiles name neither.
func wholeNameClaudeProfile(profiles []agentclaude.Profile, selector string) (string, bool) {
	var folded []string
	for _, profile := range profiles {
		if profile.Name == selector {
			return profile.Name, true
		}
		if strings.EqualFold(profile.Name, selector) {
			folded = append(folded, profile.Name)
		}
	}
	if len(folded) == 1 {
		return folded[0], true
	}
	return "", false
}

// claudeRemovalMiss answers a name no one profile has: the profiles it is part
// of, as `sr remove` answers a fragment (storedRemovalMiss), and nothing is
// removed.
func claudeRemovalMiss(profiles []agentclaude.Profile, selector string) error {
	fragment := strings.ToLower(selector)
	var near []string
	for _, profile := range profiles {
		if strings.Contains(strings.ToLower(profile.Name), fragment) {
			near = append(near, profile.Name)
		}
	}
	if len(near) == 0 {
		return fmt.Errorf("profile %q not found", selector)
	}
	slices.Sort(near)
	if len(near) > 3 {
		near = near[:3]
	}
	return fmt.Errorf("no Claude profile is named %q; did you mean %s? nothing was removed", selector, strings.Join(near, " or "))
}

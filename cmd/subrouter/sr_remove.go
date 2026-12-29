package main

import (
	"cmp"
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
	"github.com/discordwell/subrouter/internal/proxy"
)

// serverAccountDelete is a server's answer to DELETE /_subrouter/accounts:
// its status, the body of a refusal, and on a 200 the stores it removed from
// and (since PATCHES §136) the removed Codex record's display name.
type serverAccountDelete struct {
	status      int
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
// remove <name> --server <box>` for Claude and `sr remove <account>` for a box
// that the environment names for Codex, and says what the server says it removed.
//
// It sends only the DELETE: the account-import token may remove but cannot
// list, so the removal never needs a list. provider=<provider> scopes the
// server to that store and, for Codex, to the record the whole name finds, and
// confirm repeats the name as "<provider>:<name>". A build before §136
// ignores provider, removes from both stores and matches a Codex record by any
// unique part of its email; it refuses that confirm before it touches a store,
// so it never acts on this request. The removal stops there, for either
// provider, and nothing is removed: the request that build knows can take a
// Codex account whose email contains a Claude name, and the client knows the
// server is older before it would send it.
func (r srRunner) deleteServerAccount(ctx context.Context, server srServerConfig, name string, provider accounts.Provider) error {
	kind := providerDisplayName(provider)
	if server.TenantKey != "" {
		return r.removeFromPlace(ctx, server, name, provider)
	}
	answer, err := r.sendServerAccountDelete(ctx, server, name, string(provider)+":"+name, provider)
	if err != nil {
		return err
	}
	if answer.fromOlderBuild() {
		return fmt.Errorf("server %s runs an older build, which removes a Codex account by any part of its email and a Claude account of the same name; nothing was removed. Update server %s to this build, then run this command again",
			server.Name, server.Name)
	}
	switch answer.status {
	case http.StatusOK:
	case http.StatusNotFound:
		if provider == accounts.ProviderCodex {
			return r.serverCodexRemovalMiss(server, name, answer.refusal)
		}
		return fmt.Errorf("server %s has no %s account named %q", server.Name, kind, name)
	case http.StatusConflict:
		return fmt.Errorf("server %s holds more than one %s account named %q; name one by the ID `%s list --ids` prints; nothing was removed",
			server.Name, kind, name, r.programOrSubrouter())
	default:
		return fmt.Errorf("delete %s on %s: HTTP %d", name, server.Name, answer.status)
	}
	where := "server " + server.Name
	if !slices.Contains(answer.RemovedFrom, string(provider)) {
		return fmt.Errorf("server %s answered the removal of %q without saying it removed a %s account", server.Name, name, kind)
	}
	label := name
	if provider == accounts.ProviderCodex && answer.CodexLabel != "" {
		// The name views print for the record (PATCHES §87), so one named by
		// its stored key is not reported by the key.
		label = answer.CodexLabel
	}
	fmt.Fprintf(r.out, "Removed %s account %s from %s.\n", kind, label, where)
	return nil
}

// removeFromPlace removes an account from a tenant's place. A tenant's key names one by its id alone, and may list them.
func (r srRunner) removeFromPlace(ctx context.Context, server srServerConfig, name string, provider accounts.Provider) error {
	kind := providerDisplayName(provider)
	held, err := r.fetchServerAccounts(ctx, server)
	if err != nil {
		return err
	}
	held = slices.DeleteFunc(held, func(a proxy.AccountStatus) bool {
		shown := remoteAccountDisplayName(a.ID, a.Label, a.Email, a.AuthMode)
		return cmp.Or(a.Provider, accounts.ProviderCodex) != provider || !strings.EqualFold(a.ID, name) && !strings.EqualFold(a.Email, name) && !strings.EqualFold(shown, name)
	})
	switch len(held) {
	case 0:
		return fmt.Errorf("server %s has no %s account named %q", server.Name, kind, name)
	case 1:
	default:
		return fmt.Errorf("server %s holds more than one %s account named %q; name one by the ID `%s list --ids` prints; nothing was removed", server.Name, kind, name, r.programOrSubrouter())
	}
	res, err := r.doServerAdmin(ctx, server, serverAdminCall{method: http.MethodDelete, path: "/_subrouter/accounts/" + url.PathEscape(held[0].ID), timeout: 15 * time.Second})
	if err != nil {
		return fmt.Errorf("delete %s on %s: %w", name, server.Name, redactServerRequestError(err, server))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("delete %s on %s: HTTP %d", name, server.Name, res.StatusCode)
	}
	fmt.Fprintf(r.out, "Removed %s account %s from server %s.\n", kind, name, server.Name)
	return nil
}

// serverCodexRemovalMiss answers a Codex removal the server found no Codex
// account for: what the server says it holds under the name instead (the
// 404's held_as), with the command that removes a Claude account or the plain
// fact that this command does not remove another provider's key from a
// server. It never suggests a removal from this machine.
func (r srRunner) serverCodexRemovalMiss(server srServerConfig, name, refusal string) error {
	var reply struct {
		HeldAs []string `json:"held_as"`
	}
	_ = json.Unmarshal([]byte(refusal), &reply)
	program := r.programOrSubrouter()
	var held, remedies []string
	for _, kind := range reply.HeldAs {
		if kind == string(accounts.ProviderClaude) {
			held = append(held, "a Claude account")
			remedies = append(remedies, fmt.Sprintf("To remove it: %s claude remove %s --server %s", program, name, server.Name))
			continue
		}
		held = append(held, "a "+kind+" API key")
		remedies = append(remedies, fmt.Sprintf("%s remove does not remove a %s key from a server", program, kind))
	}
	if len(held) == 0 {
		return fmt.Errorf("server %s has no Codex account named %q", server.Name, name)
	}
	return fmt.Errorf("server %s holds %q as %s, not a Codex account; nothing was removed. %s",
		server.Name, name, strings.Join(held, " and as "), strings.Join(remedies, ". "))
}

// sendServerAccountDelete sends the one DELETE and reads its answer. Errors
// carry the request URL, so they are redacted.
func (r srRunner) sendServerAccountDelete(ctx context.Context, server srServerConfig, name, confirm string, provider accounts.Provider) (serverAccountDelete, error) {
	query := url.Values{"account": {name}, "confirm": {confirm}, "provider": {string(provider)}}
	res, err := r.doServerAdmin(ctx, server, serverAdminCall{
		method:  http.MethodDelete,
		path:    "/_subrouter/accounts?" + query.Encode(),
		timeout: 15 * time.Second,
	})
	if err != nil {
		return serverAccountDelete{}, fmt.Errorf("delete %s on %s: %w", name, server.Name, redactServerRequestError(err, server))
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	answer := serverAccountDelete{status: res.StatusCode}
	if res.StatusCode != http.StatusOK {
		answer.refusal = string(body)
		return answer, nil
	}
	// A reply that cannot be read names no store, which is said as such.
	_ = json.Unmarshal(body, &answer)
	return answer, nil
}

// removeTarget is the one account that a removal names: a single word that is neither blank nor an option. Anything else is refused
// before a store or a box is read, so a blank name (an unset shell variable) never stands for every account.
func (r srRunner) removeTarget(args []string) (string, error) {
	if len(args) == 1 {
		if name := strings.TrimSpace(args[0]); name != "" && !strings.HasPrefix(name, "-") {
			return name, nil
		}
	}
	return "", r.usageError("remove")
}

// onABox ends the answer to a name that nothing here has: a box may have it, and a command without a box's name acts here.
func onABox(provider accounts.Provider, name string) string {
	if !knowsABox() {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), completionDaemonBudget)
	defer cancel()
	for _, account := range peerAccountNames(ctx) {
		if account.Provider == provider && strings.EqualFold(account.Name, name) {
			return "; the box " + account.Peer + " has one of that name"
		}
	}
	return ""
}

// storedRemovalMiss is local `sr remove`'s answer when selector names no one
// record: a name two records share says so and points at the IDs; a fragment
// of a login email or label gets the accounts it is part of, as reset answers
// a near miss (PATCHES §46.7), and nothing is removed. Both name accounts by
// their labels, never their stored keys (PATCHES §87).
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
		return fmt.Errorf("no account found matching %q%s", selector, onABox(accounts.ProviderCodex, selector))
	}
	slices.Sort(near)
	if len(near) > 3 {
		near = near[:3]
	}
	return fmt.Errorf("no account is named %q%s; did you mean %s? nothing was removed", selector, onABox(accounts.ProviderCodex, selector), strings.Join(near, " or "))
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

// wholeNameClaudeProfile is the profile local `sr claude remove` names: the
// one named exactly selector, else the one whose name differs from it only in
// case. Two such profiles name neither.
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
		return fmt.Errorf("profile %q not found%s", selector, onABox(accounts.ProviderClaude, selector))
	}
	slices.Sort(near)
	if len(near) > 3 {
		near = near[:3]
	}
	return fmt.Errorf("no Claude profile is named %q%s; did you mean %s? nothing was removed", selector, onABox(accounts.ProviderClaude, selector), strings.Join(near, " or "))
}

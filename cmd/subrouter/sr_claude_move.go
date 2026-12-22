package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/proxy"
)

// publishClaudeInventoryChange runs one local Claude profile-registry change
// under upstream's account-disk publication (7dbc4b1 and follow-ups): the
// generation marker advances under the same cross-process lock a running
// worker reloads behind, so the daemon stops serving a moved or renamed
// profile at once rather than whenever it next reloads for another reason.
// Upstream wraps every mutation site it owns; this is for the fork-only one
// (rename). claudeRunner.mutateProfileInventory is the one wrapper for a
// mutation that needs no lock of its own. The move's removal holds the
// profile's refresh lock, which must come after the account transaction, so
// it takes the transaction itself (moveClaudeProfileTo).
func publishClaudeInventoryChange(ctx context.Context, store agentclaude.Store, mutate func() (bool, error)) error {
	_, err := claudeRunner{store: store}.mutateProfileInventory(ctx, mutate)
	return err
}

// verifyServerHoldsAccount reports whether a server has a WORKING copy of one
// account.
//
// Deliberately strict: the account must appear in the server's usage-status and
// read auth_valid. Registry presence is not enough -- /_subrouter/accounts keeps
// listing accounts the server can no longer meter, and on 2026-08-28 the box
// listed seven-alpha and ten-alpha in its registry while omitting both from
// usage-status for a full day. A registry check would have green-lit deleting
// the last working copy of each.
//
// The asymmetry decides the strictness: a false negative leaves a duplicate,
// which is annoying. A false positive destroys a credential.
//
// Only a Claude row counts. The move is Claude-only, and usage-status lists
// Codex records too: a legacy Codex record is keyed by email, and `sr claude
// addr` names a profile by its email, so a usable Codex row with the same ID
// must not vouch for a Claude copy the server cannot use.
func (r srRunner) verifyServerHoldsAccount(ctx context.Context, server srServerConfig, name string) error {
	statuses, ok, err := r.fetchServerUsageStatuses(ctx, server)
	if err != nil {
		return fmt.Errorf("read %s usage-status: %w", server.Name, err)
	}
	if !ok {
		return fmt.Errorf("%s did not return a usage-status", server.Name)
	}
	for _, status := range statuses {
		if status.ID != name || status.Provider != accounts.ProviderClaude {
			continue
		}
		if !status.AuthValid {
			return fmt.Errorf("%s holds %q but it is not usable (auth_valid=false%s)",
				server.Name, name, errorSuffix(status.Error))
		}
		return nil
	}
	return fmt.Errorf("%s does not report %q in usage-status", server.Name, name)
}

func errorSuffix(msg string) string {
	if strings.TrimSpace(msg) == "" {
		return ""
	}
	return ": " + msg
}

// resolveServer picks the named server. A blank name is refused, not read as
// the default: `--server ""` is what an unset shell variable gives. A push or
// move with no server named goes through claudeUploadTarget instead.
func (r srRunner) resolveServer(name string) (srServerConfig, error) {
	// selectedRemoteServer is gated and this was not: on a keyless machine that
	// still had a servers.json, a remove aimed at a server sent an
	// authenticated DELETE to the box. A server does not exist there
	// (PATCHES 17), so it is refused as an unknown flag, naming nothing.
	if !remoteUnlocked() {
		return srServerConfig{}, errors.New("unknown flag: --server")
	}
	if strings.TrimSpace(name) == "" {
		return srServerConfig{}, errors.New("--server needs a server name")
	}
	// A named server heals as the default one does (selectedRemoteServer,
	// namedRemoteServer): an entry recorded with a Tailscale node ID is
	// re-resolved when its stored URL went stale. Without a node ID the heal
	// is a no-op, so nothing here probes Tailscale by default.
	store := defaultSRServerStore(r.store)
	server, ok, err := store.find(name)
	if err != nil {
		return srServerConfig{}, err
	}
	if !ok {
		return srServerConfig{}, fmt.Errorf("no server named %q (see `sr remote -v`)", name)
	}
	// Every caller is an admin command (a remove, a move's import, a reset),
	// whose requests can fall back to the public admin path, so a heal that
	// fails off the tailnet does not stop an entry that has one (§43.2).
	return r.healAdminServer(context.Background(), store, server)
}

// claudeUploadTarget is where `sr claude push` and `sr claude move` send a
// profile: the server named; else the selected one (SUBROUTER_SERVER or the
// default); else the only configured server, healed as a named one is. With
// several and no default it guesses nothing: before any credential is read it
// names each server in the command to rerun with it. A SUBROUTER_SERVER that
// names this machine is a choice too, so the only server does not override it.
// flags are the typed flags the rerun must keep: dropping `--copy` would turn
// a refused copy into a move.
//
// 2026-11-26, the owner: "I should be able to push to a target remote!"
func (r srRunner) claudeUploadTarget(named, verb, profile string, flags ...string) (srServerConfig, error) {
	if strings.TrimSpace(named) != "" {
		return r.resolveServer(named)
	}
	server, ok, err := r.selectedRemoteServer()
	if err != nil || ok {
		return server, err
	}
	servers, err := r.configuredRemoteServers()
	if err != nil {
		return srServerConfig{}, err
	}
	pinnedLocal := explicitLocalServerTarget()
	if len(servers) == 1 && !pinnedLocal {
		return r.resolveServer(servers[0].Name)
	}
	command := fmt.Sprintf("%s claude %s %s", r.programOrSubrouter(), verb, profile)
	if len(servers) == 0 {
		return srServerConfig{}, fmt.Errorf("no server is configured on this machine, so `%s` has nowhere to send it", command)
	}
	why := "no server is named and no default is set"
	if pinnedLocal {
		why = "no server is named, and SUBROUTER_SERVER or SUBROUTER_CODEX_SERVER selects this machine"
	}
	var refusal strings.Builder
	fmt.Fprintf(&refusal, "%s; nothing was sent. Name a server:", why)
	for _, server := range servers {
		refusal.WriteString("\n  " + strings.Join(append([]string{command, server.Name}, flags...), " "))
	}
	return srServerConfig{}, errors.New(refusal.String())
}

// moveClaudeProfile is `sr claude move <name> [<server>]`.
func (r srRunner) moveClaudeProfile(ctx context.Context, name, serverName string) error {
	server, err := r.claudeUploadTarget(serverName, "move", name)
	if err != nil {
		return err
	}
	return r.moveClaudeProfileTo(ctx, name, server)
}

// cancelClaudeMove is `sr claude move <name> --cancel [--force]`: it takes a
// move's mark off a profile, so it serves and refreshes here again (§123).
// That is safe only while the server it was moving to does not hold this very
// login, so the two are compared first, and the mark stays when it does or
// when that cannot be told. --force skips the comparison, for a server that is
// gone for good: if it refreshed the login before it went, the copy here is
// spent.
//
// It never tells a person to remove the server's copy: when that is this
// login, the server may have renewed it, and then it is the only live one.
func (r srRunner) cancelClaudeMove(ctx context.Context, name string, force bool) error {
	store := agentclaude.DefaultStore()
	profile, ok := store.FindProfile(name)
	if !ok {
		return fmt.Errorf("no local Claude profile named %q", name)
	}
	if profile.MovingTo == "" {
		fmt.Fprintf(r.out, "%s is not moving; nothing to cancel.\n", name)
		return nil
	}
	program := r.programOrSubrouter()
	forceHint := fmt.Sprintf("if %s is gone for good, `%s claude move %s --cancel --force` keeps the copy here, which is spent if %s refreshed it", profile.MovingTo, program, name, profile.MovingTo)
	if !force {
		server, err := r.resolveServer(profile.MovingTo)
		if err != nil {
			return fmt.Errorf("%s is moving to %s, which cannot be found (%v); %s", name, profile.MovingTo, err, forceHint)
		}
		r.credentialUploadPublicOnly = unpinnedPlaintextServer(server)
		here, err := store.ReadCredential(ctx, store.ClaudeConfigDir(name))
		if err != nil {
			return fmt.Errorf("read %s's copy here: %w", name, err)
		}
		switch there, _, why := r.loginOnServer(ctx, server, name, here); there {
		case loginSame:
			return fmt.Errorf("%s holds this login of %s and may have renewed it, so the move is not cancelled; finish it with `%s claude move %s %s`",
				server.Name, name, program, name, server.Name)
		case loginNewer, loginUndated, loginUnclear:
			return fmt.Errorf("%w, so the move is not cancelled and nothing was removed; %s; %s", why, r.stillMarked(name, server), forceHint)
		}
	}
	err := proxy.WithAccountDiskMutationPublication(ctx, store.Dir, func(publish func() error) error {
		return store.HoldProfileRefresh(ctx, name, func() error {
			if err := publish(); err != nil {
				return err
			}
			return store.ClearProfileMoving(name)
		})
	})
	if err != nil {
		return fmt.Errorf("cancel the move of %s: %w", name, err)
	}
	fmt.Fprintf(r.out, "%s is no longer moving to %s; it serves here again.\n", name, profile.MovingTo)
	return nil
}

// settleClaudeOAuthAdd is claudeRunner.settleOAuthAdd. A server whose account
// died says `re-auth on that server with: sr claude addr <name>`, and run here
// that login lands here. So when exactly one configured server already holds a
// Claude account of the profile's name, the new login goes there by `sr claude
// move <name> <server>`, and moved reports that it left this machine. With
// several holders it sends nothing and names a move to each. With none it
// stays here, as before. A server that cannot be read blocks nothing.
//
// 2026-11-27, the owner: "when I have an existing token name that's on a remote, doing claude addr without params should automatically put it onto that remote."
func (r srRunner) settleClaudeOAuthAdd(ctx context.Context, name string) (bool, error) {
	holders, unread, err := r.claudeServersHolding(ctx, name)
	if err != nil {
		fmt.Fprintf(r.errOut, "Warning: could not read the server list, so no server was checked for an account named %q: %v\n", name, err)
	}
	for _, server := range unread {
		fmt.Fprintf(r.errOut, "Warning: could not read %s, so it was not checked for an account named %q.\n", server, name)
	}
	program := r.programOrSubrouter()
	if len(holders) > 0 {
		// For a move that somebody has to run after this one.
		if err := agentclaude.DefaultStore().MarkProfileSupersedes(name, holders...); err != nil {
			fmt.Fprintf(r.errOut, "Warning: could not note that this login of %q is newer than the servers': %v\n", name, err)
		}
	}
	switch len(holders) {
	case 0:
		fmt.Fprintf(r.out, "Kept on this machine only (it holds a refresh token). To move it to a server: sr claude move %s\n", name)
		return false, nil
	case 1:
		server := holders[0]
		fmt.Fprintf(r.out, "%s already holds an account named %q, so this login moves there.\n", server, name)
		r.signedInNow = true
		if err := r.moveClaudeProfile(ctx, name, server); err != nil {
			fmt.Fprintf(r.out, "The move to %s did not finish. To retry it: %s claude move %s %s\n", server, program, name, server)
			return false, err
		}
		return true, nil
	}
	fmt.Fprintf(r.out, "Several servers hold an account named %q, so nothing was sent and this login stays here. Move it to one:\n", name)
	for _, server := range holders {
		fmt.Fprintf(r.out, "  %s claude move %s %s\n", program, name, server)
	}
	return false, nil
}

// claudeHolderReadTimeout bounds one server's answer to claudeServersHolding.
// It is the admin call's own 15 s, not the 5 s `sr` status gives a section:
// on 2026-11-27 the two boxes took 0.4 to 3.6 s to answer usage-status on a
// quiet laptop, and a read cut short leaves the login here, for the move by
// hand this lookup exists to spare. A variable so a test can shorten it.
var claudeHolderReadTimeout = 15 * time.Second

// claudeServersHolding reads every configured server for a Claude account
// named name. holders are the servers that list one, usable or not: a dead
// copy is the usual reason to sign in again. unread are the servers that did
// not answer. The reads run at once, each within claudeHolderReadTimeout, so
// a dead tailnet costs one timeout. A keyless machine lists no servers
// (PATCHES 17), so it reads nothing.
//
// Only a Claude row counts, as in verifyServerHoldsAccount, and the name must
// match exactly, as that check does. A server's import matches a name without
// case, so a login sent under another case would land there and then fail
// the check, with the chain in both places.
func (r srRunner) claudeServersHolding(ctx context.Context, name string) (holders, unread []string, err error) {
	held, unread, err := r.claudeServerAccounts(ctx, claudeHolderReadTimeout)
	if err != nil {
		return nil, nil, err
	}
	for _, server := range held {
		if slices.Contains(server.names, name) {
			holders = append(holders, server.server)
		}
	}
	return holders, unread, nil
}

// serverClaudeNames is the IDs of one server's Claude accounts.
type serverClaudeNames struct {
	server string
	names  []string
}

// claudeServerAccounts reads every configured server's Claude accounts, at
// once, each within bound: held for the servers that answered, by server
// name as servers.json loads, unread for those that did not.
func (r srRunner) claudeServerAccounts(ctx context.Context, bound time.Duration) (held []serverClaudeNames, unread []string, err error) {
	servers, err := r.configuredRemoteServers()
	if err != nil {
		return nil, nil, err
	}
	answered := make([]bool, len(servers))
	names := make([][]string, len(servers))
	var wg sync.WaitGroup
	for i, server := range servers {
		wg.Go(func() {
			readCtx, cancel := context.WithTimeout(ctx, bound)
			defer cancel()
			// quiet: the reads share one output, and which of a server's
			// paths answered does not matter here.
			statuses, ok, _, err := r.fetchServerUsageStatusesAt(readCtx, server, usageStatusRoute, true)
			answered[i] = ok && err == nil
			for _, status := range statuses {
				if status.Provider == accounts.ProviderClaude {
					names[i] = append(names[i], status.ID)
				}
			}
		})
	}
	wg.Wait()
	for i, server := range servers {
		if !answered[i] {
			unread = append(unread, server.Name)
			continue
		}
		held = append(held, serverClaudeNames{server: server.Name, names: names[i]})
	}
	return held, unread, nil
}

// moveClaudeProfileTo MOVES a profile to a server the caller already resolved:
// upload, confirm the server can actually use it, then remove the local copy so
// exactly one holder of its credential remains. It is the only way a
// refresh-token profile leaves this machine (`sr claude move`, and `sr claude
// push` on a refresh-token profile).
//
// The confirmation is not ceremony. The uploader returning nil is the
// uploader's account of itself; deleting the only other copy of a credential on
// that basis is how you lose one. Every failure path below keeps the local
// profile and says so.
//
// The chain must not rotate between the read that feeds the upload and the
// removal. It used to: a refresh that finished in between was saved here and
// then removed, and one still in flight when the removal committed dropped its
// rotation as "no longer current". Either way the server was left holding a
// spent refresh token, and the move printed success. So the whole move runs
// under the profile's refresh lock (HoldProfileRefresh), which every refresh on
// this machine holds from its read to its write, and the removal goes ahead
// only while the profile still serves exactly what was uploaded
// (RemoveProfileIfCredentialContext). A credential replaced anyway -- Claude
// Code refreshing the keychain item itself, or a new login -- is kept here,
// and the server's copy is deleted (dropReplacedServerCopy).
//
// Lock order: the account-disk transaction, then the refresh lock. `sr` status
// refreshes in that order, so taking the transaction only at the removal, under
// the refresh lock, could deadlock the two. The removal is published under that
// transaction, so the local daemon drops the profile at once.
//
// This was `sr shove` (and before that `sr export`, which never dispatched).
// The 2026-09 grammar pass re-homed it provider-first.
//
// A move cut short anywhere -- killed, its connection lost, the server gone
// mid-upload -- must not leave two holders that both refresh (§123). So before
// anything is sent the profile is marked as moving to the server, in a
// transaction of its own that publishes at once: from then on this machine
// neither serves nor refreshes it, and the server is the only place the chain
// can rotate. A failure below leaves the mark unless the upload certainly did
// not land, and running the move again finishes it (moveHeldClaudeProfile).
func (r srRunner) moveClaudeProfileTo(ctx context.Context, name string, server srServerConfig) error {
	store := agentclaude.DefaultStore()
	profile, ok := store.FindProfile(name)
	if !ok {
		return fmt.Errorf("no local Claude profile named %q", name)
	}
	program := r.programOrSubrouter()
	if profile.MovingTo != "" && profile.MovingTo != server.Name {
		return fmt.Errorf("%s is already moving to %s (since %s); finish that move first: %s claude move %s %s",
			name, profile.MovingTo, profile.MovingSince, program, name, profile.MovingTo)
	}
	// An unpinned plaintext entry hears the whole move over its public admin
	// path only, the check below that decides the local copy's fate included
	// (PATCHES §51). r is this call's copy.
	r.credentialUploadPublicOnly = unpinnedPlaintextServer(server)
	resuming := profile.MovingTo != ""
	if !resuming {
		// What can refuse the move without a credential leaving runs before
		// the mark, so a refusal leaves the profile as it was.
		if _, publicOK, publicErr := publicAdminFor(server); r.credentialUploadPublicOnly && !publicOK {
			return fmt.Errorf("move %s -- local copy KEPT: %w", name, r.refusedUnpinnedUpload(server, publicErr))
		}
		if err := r.ensureServerAccountImportAvailable(ctx, server); err != nil {
			return fmt.Errorf("move %s: nothing was uploaded -- local copy KEPT and untouched: %w", name, err)
		}
		landed, err := r.compareFirstMove(ctx, store, profile, server)
		if err != nil {
			return fmt.Errorf("move %s: nothing was sent and nothing was removed: %w", name, err)
		}
		marked := false
		err = proxy.WithAccountDiskMutationPublication(ctx, store.Dir, func(publish func() error) error {
			return store.HoldProfileRefresh(ctx, name, func() error {
				if err := publish(); err != nil {
					return err
				}
				if err := store.MarkProfileMoving(name, server.Name); err != nil {
					return err
				}
				marked = true
				return nil
			})
		})
		if !marked {
			return fmt.Errorf("move %s: nothing was uploaded and the local copy is untouched: %w", name, err)
		}
		if err != nil {
			return fmt.Errorf("move %s: nothing was uploaded; it is marked as moving to %s, so run the move again: %w", name, server.Name, err)
		}
		resuming = landed
	}
	err := proxy.WithAccountDiskMutationPublication(ctx, store.Dir, func(publish func() error) error {
		return store.HoldProfileRefresh(ctx, name, func() error {
			return r.moveHeldClaudeProfile(ctx, store, name, server, publish, resuming)
		})
	})
	if errors.Is(err, agentclaude.ErrProfileCredentialReplaced) {
		return r.dropReplacedServerCopy(ctx, name, server, err)
	}
	return err
}

// stillMarked is how every failure of a marked move ends: why the copy here is
// not used, and what to run. Both commands are safe whatever the server holds:
// the move compares the two logins first (loginOnServer), and a sign-in ends
// the move it finds.
func (r srRunner) stillMarked(name string, server srServerConfig) string {
	program := r.programOrSubrouter()
	return fmt.Sprintf("%s stays marked here as moving to %s and is not used here; run the move again to finish: %s claude move %s %s; if that ends here too, sign in again: %s claude addr %s",
		name, server.Name, program, name, server.Name, program, name)
}

// loginThere is the login a server holds under a profile's name, compared with
// the login here.
type loginThere int

const (
	loginUnclear loginThere = iota // cannot be told; the error says why
	loginNone                      // the server lists no account of the name
	loginOlder                     // another login, from an earlier sign-in
	loginNewer                     // another login, which ends later; the error says so
	loginUndated                   // another login, unless the server keeps no dates; the error says so
	loginSame                      // the login here, renewed there or not
)

// loginOnServer tells the logins apart by their end dates. Claude Code sets a
// login's date at the sign-in, to the millisecond, and nothing changes it: not
// a renewal, not the move (PATCHES §159). The name proves nothing, since a
// move usually replaces an older login of the same name (§161). row is what the
// server says of its login, empty when it says nothing.
func (r srRunner) loginOnServer(ctx context.Context, server srServerConfig, name string, here *agentclaude.CredentialInfo) (there loginThere, row remoteServerUsageStatus, why error) {
	listed, err := r.serverListsClaudeAccount(ctx, server, name)
	if err != nil {
		return loginUnclear, row, fmt.Errorf("could not read %s's accounts: %w", server.Name, err)
	}
	if !listed {
		return loginNone, row, nil
	}
	statuses, _, err := r.fetchServerUsageStatuses(ctx, server)
	if err != nil {
		return loginUnclear, row, fmt.Errorf("read %s usage-status: %w", server.Name, err)
	}
	at := slices.IndexFunc(statuses, func(status remoteServerUsageStatus) bool {
		return status.Provider == accounts.ProviderClaude && strings.EqualFold(status.ID, name)
	})
	if at < 0 {
		return loginUnclear, row, fmt.Errorf("%s lists %q, but its usage-status does not report it", server.Name, name)
	}
	row = statuses[at]
	switch endsHere, endsThere := here.LoginEndsAt(), row.LoginEndsAt; {
	case endsHere.IsZero():
		return loginUnclear, row, fmt.Errorf("%s holds a login named %q, and the one here has no end date to compare it by", server.Name, name)
	case endsThere.Equal(endsHere):
		return loginSame, row, nil
	case endsThere.IsZero() && row.AuthChecked:
		return loginUndated, row, fmt.Errorf("%s holds a login named %q that has no end date to compare", server.Name, name)
	case endsThere.IsZero():
		return loginUnclear, row, fmt.Errorf("%s holds a login named %q and has not checked it%s", server.Name, name, errorSuffix(row.Error))
	case endsThere.Before(endsHere):
		return loginOlder, row, nil
	}
	return loginNewer, row, fmt.Errorf("%s holds a login named %q that ends later than the one here, so it may be a newer sign-in", server.Name, name)
}

// compareFirstMove looks at both logins before a first move, so that a move
// never replaces a login by a worse one (PATCHES §162). An error is a refusal.
// landed is a server that holds this very login already.
func (r srRunner) compareFirstMove(ctx context.Context, store agentclaude.Store, profile agentclaude.Profile, server srServerConfig) (landed bool, err error) {
	name, program := profile.Name, r.programOrSubrouter()
	here, err := store.ReadCredential(ctx, store.ClaudeConfigDir(name))
	if err != nil {
		return false, fmt.Errorf("read %s's copy here: %w", name, err)
	}
	if err := r.refusedLogin(server, name, here); err != nil {
		return false, err
	}
	if r.signedInNow {
		return false, nil
	}
	there, row, why := r.loginOnServer(ctx, server, name, here)
	endedThere := !row.RevokedSince.IsZero() || row.AuthChecked && !row.AuthValid && proxy.LoginEnded(row.Error)
	switch {
	case there == loginNone, there == loginOlder, endedThere:
		return false, nil
	case there == loginNewer:
		return false, fmt.Errorf("%s has a newer login of %s: there the %s, here the %s; drop the older copy here: `%s claude remove %s`; or sign in anew: `%s`",
			server.Name, name, agentclaude.LoginEndWords(row.LoginEndsAt), agentclaude.LoginEndWords(here.LoginEndsAt()), program, name, r.signInCommand(name, here))
	case slices.Contains(profile.Supersedes, server.Name):
		return false, nil
	case there == loginSame && row.AuthValid:
		return true, nil
	case there == loginSame:
		why = fmt.Errorf("%s holds this very login of %s and cannot use it now%s", server.Name, name, errorSuffix(row.Error))
	}
	again := ""
	if !row.AuthChecked {
		again = fmt.Sprintf("run the move again in a few minutes: `%s claude move %s %s`; or ", program, name, server.Name)
	}
	// Removing the server's login first is how a person says that the one here
	// goes there whatever the two are.
	return false, fmt.Errorf("it cannot be told which login is the better one: %w; %ssign in anew: `%s`; or, if you know that the one here is better, remove the one on %s and run the move again: `%s claude remove %s --server %s`",
		why, again, r.signInCommand(name, here), server.Name, program, name, server.Name)
}

// refusedLogin refuses to send a login that the provider has refused: it is of
// no use anywhere, and it would replace one that may be.
func (r srRunner) refusedLogin(server srServerConfig, name string, login *agentclaude.CredentialInfo) error {
	how := proxy.ClaudeLoginRefused(r.store, agentclaude.DefaultStore(), name, login)
	if how == "" {
		return nil
	}
	return fmt.Errorf("the provider has refused the login of %s that is here (%s), so it does not go to %s; sign in anew: `%s`; or, if %s has one that works, drop the copy here: `%s claude remove %s`",
		name, how, server.Name, r.signInCommand(name, login), server.Name, r.programOrSubrouter(), name)
}

// signInCommand is what gives a profile a new login of the kind it has.
func (r srRunner) signInCommand(name string, login *agentclaude.CredentialInfo) string {
	verb := "addr"
	if login.LongLived() {
		verb = "add"
	}
	return fmt.Sprintf("%s claude %s %s", r.programOrSubrouter(), verb, name)
}

// moveHeldClaudeProfile is the move itself, run while the account transaction
// and the profile's refresh lock are held, on a profile marked as moving to
// server.
//
// resuming is a profile an earlier move marked and did not finish. If that
// upload landed, the server may have renewed the login since, which spends the
// copy here. So the server's login decides (loginOnServer): the same login
// finishes the move by removing the copy here, another one means the upload
// did not land and it is sent, and when that cannot be told both stay.
func (r srRunner) moveHeldClaudeProfile(ctx context.Context, store agentclaude.Store, name string, server srServerConfig, publish func() error, resuming bool) error {
	if resuming {
		here, err := store.ReadCredential(ctx, store.ClaudeConfigDir(name))
		if err != nil || here == nil {
			return fmt.Errorf("read %s's copy here: %v; %s", name, err, r.stillMarked(name, server))
		}
		there, _, err := r.loginOnServer(ctx, server, name, here)
		switch there {
		case loginNewer, loginUnclear:
			return fmt.Errorf("nothing was sent and nothing was removed: %w; %s", err, r.stillMarked(name, server))
		case loginSame:
			if err := r.verifyServerHoldsAccount(ctx, server, name); err != nil {
				return fmt.Errorf("%s holds %s but cannot vouch for it: %w; %s", server.Name, name, err, r.stillMarked(name, server))
			}
			fmt.Fprintf(r.out, "%s already holds this login for %q from an earlier move that did not finish.\n", server.Name, name)
			return r.removeMovedProfile(ctx, store, name, server, *here, publish)
		case loginOlder, loginUndated:
			// A server that keeps no dates refuses a login that has one and
			// installs nothing. Its undated login may be this one, renewed.
			r.credentialUploadDated = true
		}
	}
	// The RESOLVED server, not a second resolution inside the uploader. When the
	// upload re-resolved its own default, `--server box2` sent the credential to
	// box1 and then verified box2.
	uploaded, err := r.pushClaudeProfileTo(ctx, name, server, claudeUploadForMove)
	if err != nil {
		notSent, _ := requestDidNothing(err)
		return r.failedMarkedMove(ctx, store, name, server, publish, notSent, fmt.Sprintf("upload %s to %s failed", name, server.Name), err)
	}
	if err := r.verifyServerHoldsAccount(ctx, server, name); err != nil {
		return r.failedMarkedMove(ctx, store, name, server, publish, false,
			fmt.Sprintf("%s was uploaded but %s cannot use it", name, server.Name), err)
	}
	return r.removeMovedProfile(ctx, store, name, server, uploaded, publish)
}

// failedMarkedMove ends a move whose upload or check failed. The mark comes
// off, and the copy here serves again, when the upload certainly never left
// this machine (notSent) or the server's registry lists no account of the
// name. Otherwise it may have landed and the server may refresh it, so the
// copy here stays marked.
func (r srRunner) failedMarkedMove(ctx context.Context, store agentclaude.Store, name string, server srServerConfig, publish func() error, notSent bool, what string, cause error) error {
	why := "nothing was sent"
	if !notSent {
		listed, readErr := r.serverListsClaudeAccount(ctx, server, name)
		if readErr != nil || listed {
			return fmt.Errorf("%s -- local copy KEPT: %w; %s", what, cause, r.stillMarked(name, server))
		}
		why = server.Name + " does not hold it"
	}
	err := publish()
	if err == nil {
		err = store.ClearProfileMoving(name)
	}
	if err != nil && !errors.Is(err, agentclaude.ErrProfileRegistryWriteCommitted) {
		return fmt.Errorf("%s -- local copy KEPT: %w; its mark could not be cleared (%v), so %s", what, cause, err, r.stillMarked(name, server))
	}
	return fmt.Errorf("%s -- local copy KEPT: %w; %s, so it serves here again", what, cause, why)
}

// serverListsClaudeAccount reports whether a server's registry lists a Claude
// account of this name, matched without case as the server's import matches
// it. The registry, not usage-status: usage-status can omit an account the
// server still holds and refreshes (verifyServerHoldsAccount), and sending a
// marked copy over that account would replace a live chain with a spent one.
func (r srRunner) serverListsClaudeAccount(ctx context.Context, server srServerConfig, name string) (bool, error) {
	res, _, err := r.doServerAdmin(ctx, server, serverAdminCall{
		method:     http.MethodGet,
		path:       "/_subrouter/accounts",
		timeout:    15 * time.Second,
		quiet:      true,
		publicOnly: r.credentialUploadPublicOnly,
	})
	if err != nil {
		return false, redactServerRequestError(err, server)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	var listed []remoteServerAccount
	if err := json.NewDecoder(res.Body).Decode(&listed); err != nil {
		return false, err
	}
	return slices.ContainsFunc(listed, func(account remoteServerAccount) bool {
		return account.Provider == accounts.ProviderClaude && strings.EqualFold(account.ID, name)
	}), nil
}

// removeMovedProfile removes the copy here once the server holds the account
// and can use it.
func (r srRunner) removeMovedProfile(ctx context.Context, store agentclaude.Store, name string, server srServerConfig, uploaded agentclaude.CredentialInfo, publish func() error) error {
	// The `removed` bool is load-bearing. RemoveProfile returns (false, nil) for
	// a name that is no longer in the registry, so throwing it away would print
	// "is now its only owner" in precisely the case where both copies were
	// still live.
	//
	// The removal runs on its own clock: the server already holds a verified
	// copy, so a Ctrl-C here must not leave two live holders of one refresh
	// token (PATCHES 18's rule that a caller's cancellation never aborts a
	// rotation).
	removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claudeProfileReconcileTimeout)
	defer cancel()
	removed := false
	err := publish()
	if err == nil {
		removed, err = store.RemoveProfileIfCredentialContext(removeCtx, name, uploaded)
		// As publishAccountDiskMutation reads it: a registry rename that is
		// visible but not yet durable is a removal.
		if removed && errors.Is(err, agentclaude.ErrProfileRegistryWriteCommitted) {
			err = nil
		}
	}
	if errors.Is(err, agentclaude.ErrProfileCredentialReplaced) {
		return err
	}
	if err != nil {
		// The copy here keeps its mark, so it cannot refresh: the two copies do
		// not race, and running the move again removes this one.
		return fmt.Errorf("%s is on %s but the local copy could not be removed: %w; %s",
			name, server.Name, err, r.stillMarked(name, server))
	}
	if !removed {
		return fmt.Errorf("%s is on %s but no local profile named %q was there to remove; "+
			"if a copy still exists under another name it is now racing the server "+
			"for the same refresh token", name, server.Name, name)
	}
	fmt.Fprintf(r.out, "Moved %q to %s. %s is now its only owner.\n", name, server.Name, server.Name)
	return nil
}

// dropReplacedServerCopy finishes a move whose local credential was replaced
// after the upload read it. The local profile was kept: it holds the newer
// credential. The server's copy is what the upload sent, and it is deleted,
// because either its refresh token is spent (Claude Code rotated the chain
// here) or it is a second chain the move never meant to leave behind (a new
// login). A spent token left there would be presented at the server's next
// refresh. The delete runs on its own clock, for the reason the removal does.
//
// The mark comes off whether or not the delete worked, so the next move is a
// first one and sends the credential here. Left on, a rotation of the same
// login would read as landed (loginOnServer), and the only live copy, the one
// here, would be removed (§161).
func (r srRunner) dropReplacedServerCopy(ctx context.Context, name string, server srServerConfig, cause error) error {
	dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	said := fmt.Sprintf("%s's local credential was replaced while it was being moved, so the local copy was KEPT", name)
	var superseded []string
	if err := r.deleteServerClaudeCopy(dropCtx, server, name); err != nil {
		superseded = []string{server.Name}
		said += fmt.Sprintf(", but %s still holds the copy it was sent, whose refresh token may be spent (not deleted: %v)", server.Name, err)
	} else {
		said += fmt.Sprintf(", and the copy %s was sent was deleted from it", server.Name)
	}
	store := agentclaude.DefaultStore()
	if err := proxy.WithAccountDiskMutationPublication(dropCtx, store.Dir, func(publish func() error) error {
		if err := publish(); err != nil {
			return err
		}
		if err := store.MarkProfileSupersedes(name, superseded...); err != nil {
			return err
		}
		return store.ClearProfileMoving(name)
	}); err != nil {
		return fmt.Errorf("%s; the move's mark could not be cleared (%v), so sign in again: %s claude addr %s: %w",
			said, err, r.programOrSubrouter(), name, cause)
	}
	return fmt.Errorf("%s; run the move again now, which sends the copy here: %s claude move %s %s: %w",
		said, r.programOrSubrouter(), name, server.Name, cause)
}

// deleteServerClaudeCopy deletes the server's Claude account named name, and
// only that. The server's DELETE /_subrouter/accounts also removes a stored
// Codex account its selector matches, and that match is loose (an exact key,
// "apikey:"+name, a display name, or a unique substring of an email), so the
// delete is refused when any non-Claude account the server lists names this
// one in its ID, email or label, or when the list cannot be read.
func (r srRunner) deleteServerClaudeCopy(ctx context.Context, server srServerConfig, name string) error {
	res, _, err := r.doServerAdmin(ctx, server, serverAdminCall{
		method:     http.MethodGet,
		path:       "/_subrouter/accounts",
		timeout:    15 * time.Second,
		quiet:      true,
		publicOnly: r.credentialUploadPublicOnly,
	})
	if err != nil {
		return fmt.Errorf("list %s's accounts before the delete: %w", server.Name, redactServerRequestError(err, server))
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		res.Body.Close()
		return fmt.Errorf("list %s's accounts before the delete: HTTP %d", server.Name, res.StatusCode)
	}
	var listed []remoteServerAccount
	err = json.NewDecoder(res.Body).Decode(&listed)
	res.Body.Close()
	if err != nil {
		return fmt.Errorf("list %s's accounts before the delete: %w", server.Name, err)
	}
	needle := strings.ToLower(name)
	for _, account := range listed {
		if account.Provider == accounts.ProviderClaude {
			continue
		}
		for _, field := range []string{account.ID, account.Email, account.Label} {
			if strings.Contains(strings.ToLower(field), needle) {
				return fmt.Errorf("%s's account delete would also match its %s account %q", server.Name, account.Provider, account.ID)
			}
		}
	}
	res, _, err = r.doServerAdmin(ctx, server, serverAdminCall{
		method:     http.MethodDelete,
		path:       fmt.Sprintf("/_subrouter/accounts?account=%s&confirm=%s", url.QueryEscape(name), url.QueryEscape(name)),
		timeout:    15 * time.Second,
		quiet:      true,
		publicOnly: r.credentialUploadPublicOnly,
	})
	if err != nil {
		return fmt.Errorf("delete %s on %s: %w", name, server.Name, redactServerRequestError(err, server))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("delete %s on %s: HTTP %d", name, server.Name, res.StatusCode)
	}
	return nil
}

// renameClaudeProfile is `sr claude rename <old> <new>`: it re-labels a local
// profile and CHECKS every configured server.
//
// It does not rename on a server, because a server cannot: its admin surface
// is account-import, account-status, accounts (GET/DELETE) and the migration
// trio, with no rename route and no route that returns a credential. A
// server-only account therefore cannot be re-labelled from here at all.
//
// The two failure modes are treated asymmetrically on purpose. A server that
// already holds the NEW name is a refusal: two different accounts answering to
// one label across one pool is the confusion this verb exists to remove. A
// server that cannot be reached is a warning and the local rename proceeds --
// the tailnet drops often enough that blocking a local relabel on it would make
// the verb useless exactly when someone is cleaning up after an outage. A
// keyless machine lists no servers (PATCHES 17), so it renames locally and
// asks nobody.
func (r srRunner) renameClaudeProfile(ctx context.Context, oldName, newName string) error {
	store := agentclaude.DefaultStore()
	profile, ok := store.FindProfile(oldName)
	if !ok {
		return fmt.Errorf("no local Claude profile named %q", oldName)
	}
	if profile.MovingTo != "" {
		program := r.programOrSubrouter()
		return fmt.Errorf("%s is moving to %s, which may hold its login by that name already, so it is not renamed; finish the move with `%s claude move %s %s`, or end it with `%s claude move %s --cancel`, and rename it then",
			oldName, profile.MovingTo, program, oldName, profile.MovingTo, program, oldName)
	}
	for _, server := range r.renameCheckTargets() {
		statuses, ok, err := r.fetchServerUsageStatuses(ctx, server)
		if err != nil || !ok {
			fmt.Fprintf(r.errOut, "Warning: could not read %s, so this rename was not "+
				"checked against it.\n", server.Name)
			continue
		}
		for _, status := range statuses {
			if status.ID == newName {
				return fmt.Errorf("%s already holds an account named %q; renaming this one "+
					"would put two different accounts behind one label", server.Name, newName)
			}
		}
		for _, status := range statuses {
			if status.ID == oldName {
				fmt.Fprintf(r.out, "Note: %s also holds %q and keeps that name -- a server "+
					"cannot rename it.\n", server.Name, oldName)
			}
		}
	}
	if err := publishClaudeInventoryChange(ctx, store, func() (bool, error) {
		if err := store.RenameProfile(oldName, newName); err != nil {
			return false, err
		}
		return true, nil
	}); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Renamed %q to %q.\n", oldName, newName)
	return nil
}

// renameCheckTargets is every configured server. A locked machine has none,
// so the check is skipped without ever naming a remote.
func (r srRunner) renameCheckTargets() []srServerConfig {
	servers, err := r.configuredRemoteServers()
	if err != nil {
		return nil
	}
	return servers
}

// deleteRemoteAccount is `sr claude remove <name> --server <server>`: it removes
// the server's Claude account of that name, and no Codex account, and leaves
// this machine's profile alone (deleteServerAccount).
func (r srRunner) deleteRemoteAccount(ctx context.Context, name, serverName string) error {
	server, err := r.resolveServer(serverName)
	if err != nil {
		return err
	}
	return r.deleteServerAccount(ctx, server, name, accounts.ProviderClaude)
}

// takeServerFlag pulls `--server <name>` out of an argument list, matching how
// every `sr tenant` subcommand scopes itself to a remote. Returns the remaining
// args and the server name ("" when absent).
func takeServerFlag(args []string) ([]string, string) {
	rest := make([]string, 0, len(args))
	server := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--server" && i+1 < len(args) {
			server = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(args[i], "--server=") {
			server = strings.TrimPrefix(args[i], "--server=")
			continue
		}
		rest = append(rest, args[i])
	}
	return rest, server
}

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/discordwell/subrouter/internal/agents/claude"
)

// heldClaude is a Claude account that the pool has under a name.
type heldClaude struct {
	name, server string // server is "" for this machine
	owner        claude.LoginOwner
}

func (h heldClaude) String() string { return h.name + " on " + cmp.Or(h.server, "this machine") }

// confirmSameAccount runs when a browser sign-in has ended, before anything is stored. A browser that is signed in to one account takes
// that one without a word, whatever name was typed. So a name that is taken gets no login of another account, and where it cannot be
// told, or where the pool has the account under another name already, somebody at a terminal is asked. Anywhere else it is only said.
//
// 2026-12-31, the owner: "if there's a matching account I'd like it to reject if the account I'm adding isn't the same email (or at the
// very least it should make me press a Y/N key)"
func (r claudeRunner) confirmSameAccount(ctx context.Context, name string, signedIn claude.LoginOwner) error {
	if r.ephemeral {
		return nil
	}
	var pool []heldClaude
	for _, profile := range r.store.ListProfiles() {
		pool = append(pool, heldClaude{name: profile.Name, owner: profile.Owner})
	}
	if r.serverClaudeNames != nil {
		for _, server := range r.serverClaudeNames(ctx, claudeHolderReadTimeout) {
			for _, held := range server.names {
				pool = append(pool, heldClaude{name: held, server: server.server, owner: server.owners[held]})
			}
		}
	}
	who := "You signed in as " + signedIn.Email
	if signedIn.Email == "" {
		who = "You signed in, and Claude Code does not say as whom"
	}
	var also, other, unknown *heldClaude // the account under another name, another one under this name, one that nobody knows
	proven := false
	for i, held := range pool {
		same, known := held.owner.SameAs(signedIn)
		switch {
		case held.name != name && same:
			also = cmp.Or(also, &pool[i])
		case held.name != name:
		case same:
			proven = true
		case known:
			other = cmp.Or(other, &pool[i])
		default:
			unknown = cmp.Or(unknown, &pool[i])
		}
	}
	if also != nil {
		who += fmt.Sprintf(", the account that is here as %s", also)
	}
	switch {
	case other != nil:
		return fmt.Errorf("%s, but %s is %s. Nothing was changed.\n"+
			"Sign in again as that one: open the address in a private window, or sign out in the browser first.\n"+
			"If you want this account under that name: %s, and then sign in again",
			who, other, cmp.Or(other.owner.Email, "another account"), other.remove())
	case unknown != nil && !proven:
		return r.confirmSignIn(fmt.Sprintf("%s. Whose account %s is, is not known yet.", who, unknown), "Is it the same one?")
	case also != nil && !proven:
		return r.confirmSignIn(who+".", fmt.Sprintf("Add it a second time, as %s?", name))
	}
	return nil
}

func (h heldClaude) remove() string {
	if h.server == "" {
		return "sr claude remove " + h.name
	}
	return "sr claude remove " + h.name + " --server " + h.server
}

func (r claudeRunner) confirmSignIn(said, question string) error {
	fmt.Fprintln(r.out, said)
	if !readerIsTerminal(r.in) {
		return nil
	}
	fmt.Fprintf(r.out, "%s [y/N] ", question)
	answer, ended, err := readAnswerLine(r.in)
	if ended {
		fmt.Fprintln(r.out)
	}
	if err != nil {
		return err
	}
	if answer = strings.ToLower(strings.TrimSpace(answer)); answer != "y" && answer != "yes" {
		return errors.New("nothing was changed")
	}
	return nil
}

// notItsAccount refuses a move of profile's login over one of another account under the same name.
func notItsAccount(profile claude.Profile, there heldClaude) error {
	if same, known := profile.Owner.SameAs(there.owner); same || !known {
		return nil
	}
	return fmt.Errorf("%s is another account than the one of that name here (there %s, here %s), so nothing was sent. To put the one here in its place, take that one out first: %s",
		there, cmp.Or(there.owner.Email, "an address nobody knows"), cmp.Or(profile.Owner.Email, "an address nobody knows"), there.remove())
}

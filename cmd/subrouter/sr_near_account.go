package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
)

// A new account one character from an existing one asks first (PATCHES §136).
// On 2026-12-19 the owner signed a Claude account in under a name one dropped
// letter from the name a server held. `sr claude addr` moves a login to a
// server only when the name matches exactly (PATCHES §109), so the typo made a
// second profile of the same account, and both daemons served it.

// claudeNearNameReadTimeout bounds the read of every server's Claude names
// before a login. The read fails open: a server that does not answer is not
// checked, and the add goes on. A variable so a test can shorten it.
var claudeNearNameReadTimeout = 5 * time.Second

// nearName is an existing account a new name is near, and where it is held:
// "on this machine" or "on server <name>". caseOnly says the two differ only
// in letter case; otherwise they are one character apart.
type nearName struct {
	name     string
	where    string
	caseOnly bool
}

// nearness says how typed is near n, for the question and the refusal.
func (n nearName) nearness(typed string) string {
	if n.caseOnly {
		return fmt.Sprintf("%q differs only in letter case from %q", typed, n.name)
	}
	return fmt.Sprintf("%q is one character from %q", typed, n.name)
}

// oneCharacterFrom is the first of existing, in the order given, that typed is
// one character from: one insert, delete, substitution or swap, compared
// without regard to case. Two names that differ only in their digits (seat3
// and seat4, box2 and box12) are numbered siblings, not a typo.
func oneCharacterFrom(typed string, existing []string) (string, bool) {
	var candidates []string
	for _, name := range existing {
		if !numberedSiblings(typed, name) {
			candidates = append(candidates, name)
		}
	}
	closest := closestNames(typed, candidates, func(distance, _ int) bool { return distance == 1 })
	if len(closest) == 0 {
		return "", false
	}
	return closest[0], true
}

// numberedSiblings reports two names that are the same once their digits are
// taken out.
func numberedSiblings(a, b string) bool {
	strip := func(name string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsDigit(r) {
				return -1
			}
			return r
		}, strings.ToLower(strings.TrimSpace(name)))
	}
	return strip(a) == strip(b)
}

// askDidYouMean asks whether typed was meant to be near, an existing account
// of provider, and reads the answer: yes for y, Y or Enter, no for n or N.
// answered is false at the end of input or for any other answer.
func askDidYouMean(in io.Reader, out io.Writer, provider, typed string, near nearName) (yes, answered bool, err error) {
	fmt.Fprintf(out, "%s, a %s account %s.\n", near.nearness(typed), provider, near.where)
	fmt.Fprintf(out, "Did you mean %q? [Y/n] ", near.name)
	line, ended, err := readAnswerLine(in)
	if err != nil {
		return false, false, err
	}
	if ended && line == "" {
		fmt.Fprintln(out)
		return false, false, nil
	}
	switch strings.TrimSpace(line) {
	case "", "y", "Y":
		return true, true, nil
	case "n", "N":
		return false, true, nil
	}
	return false, false, nil
}

// readAnswerLine reads one line from in a byte at a time, so a later reader of
// in (the token prompt, the browser login) loses nothing to a buffer. ended
// reports the end of input before a newline.
func readAnswerLine(in io.Reader) (line string, ended bool, err error) {
	var b strings.Builder
	one := make([]byte, 1)
	for {
		n, readErr := in.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				return strings.TrimSuffix(b.String(), "\r"), false, nil
			}
			b.WriteByte(one[0])
		}
		if errors.Is(readErr, io.EOF) {
			return b.String(), true, nil
		}
		if readErr != nil {
			return "", false, readErr
		}
	}
}

// claudeNamesOnServers is the Claude account names of every configured server,
// read before a login within claudeNearNameReadTimeout. A server that does not
// answer is left out, and a keyless machine reads none (PATCHES 17).
func (r srRunner) claudeNamesOnServers(ctx context.Context) []serverClaudeNames {
	held, _, err := r.claudeServerAccounts(ctx, claudeNearNameReadTimeout)
	if err != nil {
		return nil
	}
	return held
}

// confirmNewProfileName runs before a Claude add creates anything: before the
// browser opens and before a token is read. A name that would make a NEW
// profile and is one character from an existing Claude account, this
// machine's or a configured server's, or a server's in another letter case,
// is asked about on a terminal and refused anywhere else; --new skips the
// question. --new on a name that exists is refused: this machine's in any
// case, or, for a browser login, which §109 moves to a server holding its
// name, a server's exact name.
//
// 2026-12-19: the owner asked that making a new account whose name is one character from an existing one warns first.
func (r claudeRunner) confirmNewProfileName(ctx context.Context, options claudeAddOptions) (claudeAddOptions, error) {
	typed := strings.TrimSpace(options.name)
	if typed == "" || r.ephemeral {
		return options, nil
	}
	if existing, ok := existingClaudeProfile(r.store, typed); ok {
		if options.isNew {
			return options, fmt.Errorf("--new: a Claude profile named %q already exists on this machine; without --new the add signs it in again", existing)
		}
		return options, nil
	}
	if claude.ValidateProfileNameAllowEmail(typed) != nil {
		return options, nil
	}
	if options.isNew {
		if options.oauth {
			return options, r.refuseNewOnAServersName(ctx, typed)
		}
		return options, nil
	}
	near, ok := r.nearClaudeName(ctx, typed)
	if !ok {
		return options, nil
	}
	// --token - reads the token from stdin, so stdin cannot answer.
	if !inputIsInteractive(r.in) || options.tokenFromStdin {
		return options, fmt.Errorf("%s, a Claude account %s; nothing was created. If it is a new account, add --new.",
			near.nearness(typed), near.where)
	}
	yes, answered, err := askDidYouMean(r.in, r.out, "Claude", typed, near)
	if err != nil {
		return options, err
	}
	switch {
	case !answered:
		return options, fmt.Errorf("nothing was created (answer y to add %q, or n to create a new profile %q)", near.name, typed)
	case yes:
		options.name = near.name
	default:
		fmt.Fprintf(r.out, "Creating a new profile %q.\n", typed)
	}
	return options, nil
}

// refuseNewOnAServersName refuses --new on a browser login whose name a
// configured server holds exactly: §109 would move the new login over that
// server's account, which --new says this is not (PATCHES §136).
func (r claudeRunner) refuseNewOnAServersName(ctx context.Context, typed string) error {
	if r.serverClaudeNames == nil {
		return nil
	}
	var holders []string
	for _, server := range r.serverClaudeNames(ctx) {
		if slices.Contains(server.names, typed) {
			holders = append(holders, server.server)
		}
	}
	switch len(holders) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("--new: server %s already has a Claude account named %q; nothing was created. "+
			"The same command without --new signs that account in again there.", holders[0], typed)
	}
	return fmt.Errorf("--new: servers %s already have a Claude account named %q; nothing was created.",
		strings.Join(holders, ", "), typed)
}

// nearClaudeName is the existing Claude account nearest typed: a server's
// account in another letter case (a case-only match here is this machine's
// profile, which the add signs in again), else one character away, this
// machine's profiles first, then each server's accounts, servers by name. A
// server that holds typed itself makes the add the §109 path, not a new
// profile, and nothing is asked.
func (r claudeRunner) nearClaudeName(ctx context.Context, typed string) (nearName, bool) {
	// By server name: servers.json loads sorted by name.
	var servers []serverClaudeNames
	if r.serverClaudeNames != nil {
		servers = r.serverClaudeNames(ctx)
	}
	for _, server := range servers {
		if slices.Contains(server.names, typed) {
			return nearName{}, false
		}
	}
	for _, server := range servers {
		for _, name := range server.names {
			if strings.EqualFold(name, typed) {
				return nearName{name: name, where: "on server " + server.server, caseOnly: true}, true
			}
		}
	}
	var local []string
	for _, profile := range r.store.ListProfiles() {
		local = append(local, profile.Name)
	}
	slices.Sort(local)
	if name, ok := oneCharacterFrom(typed, local); ok {
		return nearName{name: name, where: "on this machine"}, true
	}
	for _, server := range servers {
		names := slices.Clone(server.names)
		slices.Sort(names)
		if name, ok := oneCharacterFrom(typed, names); ok {
			return nearName{name: name, where: "on server " + server.server}, true
		}
	}
	return nearName{}, false
}

// confirmNearCodexPin runs before a pinned Codex login. The pin is checked
// against the signed-in identity after the login, so a typo cannot add an
// account; asking first only saves a wasted browser round trip. A pin that is
// no stored account's login email but one character from one (held, the
// login emails of the pool the add targets) is asked about on a terminal: yes
// pins that email, no keeps the typed one. Anywhere else one warning line goes
// to stderr and the typed pin stands.
func (r srRunner) confirmNearCodexPin(pin string, held []string, where string) (string, error) {
	if pin == "" || slices.ContainsFunc(held, func(email string) bool { return strings.EqualFold(email, pin) }) {
		return pin, nil
	}
	sorted := slices.Clone(held)
	slices.Sort(sorted)
	name, ok := oneCharacterFrom(pin, sorted)
	if !ok {
		return pin, nil
	}
	near := nearName{name: name, where: where}
	if !inputIsInteractive(r.in) {
		fmt.Fprintf(r.errOut, "warning: %s, a Codex account %s; the login must sign in as %q, as typed.\n",
			near.nearness(pin), near.where, pin)
		return pin, nil
	}
	yes, answered, err := askDidYouMean(r.in, r.out, "Codex", pin, near)
	switch {
	case err != nil:
		return "", err
	case !answered:
		return "", fmt.Errorf("nothing was added (answer y to sign in as %q, or n to keep %q)", near.name, pin)
	case yes:
		return near.name, nil
	}
	return pin, nil
}

// localCodexLoginEmails is the login email of every Codex OAuth account this
// machine's pool stores.
func (r srRunner) localCodexLoginEmails() []string {
	stored, err := r.store.ListStored()
	if err != nil {
		return nil
	}
	var emails []string
	for _, account := range stored {
		if !account.IsAPIKey() && account.ProviderOrDefault() == accounts.ProviderCodex {
			emails = append(emails, account.LoginEmail())
		}
	}
	return emails
}

// serverCodexLoginEmails is the login email of every Codex OAuth account
// server lists, or none when it does not answer.
func (r srRunner) serverCodexLoginEmails(ctx context.Context, server srServerConfig) []string {
	held, ok := r.serverAccountList(ctx, server)
	if !ok {
		return nil
	}
	var emails []string
	for _, account := range held {
		if account.Provider != accounts.ProviderCodex || account.AuthMode != accounts.AuthModeOAuth {
			continue
		}
		// An owner-keyed record with no email names no login (PATCHES §87).
		if email := strings.TrimSpace(account.Email); email != "" {
			emails = append(emails, email)
		} else if strings.Contains(account.ID, "@") {
			emails = append(emails, account.ID)
		}
	}
	return emails
}

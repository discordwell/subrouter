package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr claude first <name>` and `sr codex first <name>`: new chats go to that
// account before all others, until its week rolls, until a time, until it is empty,
// or until somebody takes it back. The daemon that has the account keeps the wish,
// and it is found as for a reset by hand.

func (r srRunner) claudeFirst(ctx context.Context, args []string) error {
	return r.first(ctx, accounts.ProviderClaude, args)
}

func (r srRunner) codexFirst(ctx context.Context, args []string) error {
	return r.first(ctx, accounts.ProviderCodex, args)
}

func (r srRunner) first(ctx context.Context, provider accounts.Provider, args []string) error {
	command := "sr " + string(provider) + " first"
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	untilWords := flags.String("until", "roll", "when it ends: roll (of its week), empty, 18:00, 3h, or \"2006-01-02 15:04\"")
	off := flags.Bool("off", false, "take it back")
	asJSON := flags.Bool("json", false, "print the account as JSON")
	server := new(string)
	if remoteUnlocked() {
		server = flags.String("server", "", "the server that has it, where two have the name")
	}
	names, err := parseFlagsAnywhere(flags, args)
	if err != nil {
		return askedWrongly(err)
	}
	until, empty, err := firstUntil(*untilWords, time.Now())
	if err != nil || len(names) > 1 || len(names) == 0 && *off {
		return askedWrongly(errors.Join(err, fmt.Errorf("usage: %s [<name|email>] [--until roll|empty|TIME] [--off] [--json]", command)))
	}
	if len(names) == 0 {
		return r.printFirsts(ctx, provider, *asJSON)
	}
	holder, err := r.findResetHolder(ctx, providerResetOptions{provider: provider, account: names[0], server: *server, hasServer: *server != "", command: command})
	if err != nil {
		return err
	}
	by := srClientName()
	if chat := cmp.Or(os.Getenv("CODEX_THREAD_ID"), os.Getenv("CLAUDE_CODE_SESSION_ID")); chat != "" {
		by += ", chat " + chat[:min(len(chat), 8)]
	}
	account, err := r.postFirst(ctx, holder, proxy.FirstRequest{Provider: provider, Account: strings.TrimSpace(holder.row.ID), Until: until, Empty: empty, Off: *off, By: by})
	switch {
	case err != nil:
		return err
	case *asJSON:
		if err := json.NewEncoder(r.out).Encode(account); err != nil {
			return err
		}
	case *off:
		fmt.Fprintf(r.out, "%s (%s) is one of the pool again. %d chats run there.\n", holder.name(), holder.label, account.Sessions)
		return nil
	default:
		fmt.Fprintln(r.out, firstWords(holder.name(), provider, account.First, time.Now()))
		if account.TakesChats {
			fmt.Fprintf(r.out, "%d chats run there, and it takes up to %d now. Running chats stay where they are.\n", account.Sessions, account.Most)
		} else {
			fmt.Fprintln(r.out, "New chats go elsewhere for now: "+account.Why)
		}
	}
	if !*off && !account.TakesChats {
		return errTakesNoChats
	}
	return nil
}

// firstUntil reads --until. A clock time is the next one. Zero is the roll of the
// account's week.
func firstUntil(words string, now time.Time) (until time.Time, empty bool, err error) {
	switch words {
	case "roll":
		return until, false, nil
	case "empty":
		return until, true, nil
	}
	if span, err := time.ParseDuration(words); err == nil && span > 0 {
		return now.Add(span), false, nil
	}
	if at, err := time.Parse("15:04", words); err == nil {
		until = time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, now.Location())
		if !until.After(now) {
			until = until.AddDate(0, 0, 1)
		}
		return until, false, nil
	}
	if until, err = time.ParseInLocation("2006-01-02 15:04", words, now.Location()); err != nil {
		return until, false, fmt.Errorf("--until %q is no time", words)
	}
	return until, false, nil
}

func (r srRunner) postFirst(ctx context.Context, holder resetHolder, request proxy.FirstRequest) (account proxy.BudgetedEntry, err error) {
	body, err := json.Marshal(request)
	if err != nil {
		return account, err
	}
	res, _, err := r.doServerAdmin(ctx, holder.server, serverAdminCall{method: http.MethodPost, path: proxy.FirstPath, body: body,
		header: http.Header{"Content-Type": {"application/json"}}, timeout: usagePageBudget, clientTimeout: usagePageBudget, quiet: true})
	if err != nil {
		return account, fmt.Errorf("%s (%s) is as it was: %w", request.Account, holder.label, redactServerRequestError(err, holder.server))
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	said := strings.TrimSpace(string(raw))
	switch {
	case res.StatusCode == http.StatusConflict:
		return account, askedWrongly(fmt.Errorf("%s (%s) is as it was: %s", request.Account, holder.label, said))
	case res.StatusCode == http.StatusNotFound:
		return account, fmt.Errorf("%s has no %s yet; deploy this build there first", holder.where, proxy.FirstPath)
	case res.StatusCode != http.StatusOK:
		return account, fmt.Errorf("%s (%s) is as it was: %s %s", request.Account, holder.label, res.Status, said)
	}
	return account, json.Unmarshal(raw, &account)
}

func firstWords(name string, provider accounts.Provider, wish *proxy.First, now time.Time) string {
	if wish == nil {
		return name + " is empty, so nothing goes there first."
	}
	until := clockWords(wish.Until, now)
	if wish.Empty {
		until += " or until it is empty"
	}
	return fmt.Sprintf("%s comes first for new %s chats until %s. Asked by %s. To take it back: sr %s first %s --off",
		name, providerWord(string(provider)), until, cmp.Or(wish.By, "somebody"), provider, name)
}

// printFirsts is what is on, on any machine of the pool.
func (r srRunner) printFirsts(ctx context.Context, provider accounts.Provider, asJSON bool) error {
	report, available, err := fetchBudget(r, ctx)
	if err != nil || !available || !report.Judged {
		return r.noDaemonPage(err)
	}
	on := []proxy.BudgetedEntry{}
	for _, entry := range report.Accounts {
		if entry.Provider == provider && entry.First != nil {
			on = append(on, entry)
		}
	}
	if asJSON {
		return json.NewEncoder(r.out).Encode(on)
	}
	for _, entry := range on {
		fmt.Fprintln(r.out, firstWords(bareName(cmp.Or(entry.Label, entry.ID)), provider, entry.First, time.Now()))
	}
	if len(on) == 0 {
		fmt.Fprintf(r.out, "No %s account is put first.\n", providerWord(string(provider)))
	}
	return nil
}

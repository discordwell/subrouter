package main

// `sr claude reset <name|email>` and `sr codex reset <name|email>`: the daemon that holds the named account claims (Codex: redeems)
// one of its saved resets, in one call. The command asks y/N first only when the reset would be partly wasted: the week has more
// than 10% left, or rolls on its own within a day (the owner's rule, 2026-10-01). --yes answers the question. --dry-run is for
// testing and is never shown to a user. The account is named exactly, by its profile name, its email or the name a list shows, and
// never by a part of one.
//
// The daemon that holds the account is this machine's, else the one box that has it. An account that this machine knows only
// through its daemon's link to a box is claimed there: the link takes turns and shows how accounts stand, and is no way for
// commands.
//
// `sr reset` (verb first) lists the saved resets, and with an account, --all or --gto it is the older Codex command, which redeems only
// at the weekly limit. `sr reset claude|codex` is folded into this one.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/selectacct"
)

// providerResetAskHeadroom is the weekly headroom, in percent, above which a
// reset asks first: the week still has that much left to spend.
const providerResetAskHeadroom = 10.0

// claudeResetCLITimeout is how long the CLI waits for the holding daemon's
// answer to a claim: longer than the daemon's own budget, which includes
// waiting out Anthropic's 429s, so the answer is never cut off here.
const claudeResetCLITimeout = proxy.ClaudeResetBudget + time.Minute

type providerResetOptions struct {
	provider  accounts.Provider
	account   string
	server    string
	hasServer bool
	// dryRun prints what the daemon would go by: nothing is claimed or redeemed. A testing flag, never
	// named in help or in an error.
	dryRun bool
	// yes answers the y/N a partly wasted reset asks.
	yes bool
	// expiring refuses to use a reset that does not end within a day. The lines that
	// tell of one that does carry it, since they stand for a while after it is used or
	// lost, and the next one may be good for weeks.
	expiring bool
}

func providerResetCommand(provider accounts.Provider) string {
	if provider == accounts.ProviderClaude {
		return "sr claude reset"
	}
	return "sr codex reset"
}

func providerResetUsage(provider accounts.Provider) string {
	flags := " [--expiring] [--yes]"
	if knowsABox() {
		flags = " [--server <name>]" + flags
	}
	return "usage: " + providerResetCommand(provider) + " <name|email>" + flags
}

// parseProviderResetArgs reads the verb's arguments. Every refusal here
// happens before any request is made.
func parseProviderResetArgs(provider accounts.Provider, args []string) (providerResetOptions, error) {
	opts := providerResetOptions{provider: provider}
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help" || arg == "help":
			return opts, flagHelpError(providerResetUsage(provider))
		case arg == "--server":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") || strings.TrimSpace(args[i+1]) == "" {
				return opts, fmt.Errorf("--server needs a value\n%s", providerResetUsage(provider))
			}
			i++
			opts.server, opts.hasServer = strings.TrimSpace(args[i]), true
		case strings.HasPrefix(arg, "--server="):
			opts.server, opts.hasServer = strings.TrimSpace(strings.TrimPrefix(arg, "--server=")), true
			if opts.server == "" {
				return opts, fmt.Errorf("--server needs a value\n%s", providerResetUsage(provider))
			}
		case arg == "--dry-run":
			opts.dryRun = true
		case arg == "--yes", arg == "-y":
			opts.yes = true
		case arg == "--expiring":
			opts.expiring = true
		case arg == "--all" || arg == "--gto" || arg == "--best":
			return opts, fmt.Errorf("%s resets one named account; %s is not taken here (the older `sr reset` has it for Codex)", providerResetCommand(provider), arg)
		case strings.HasPrefix(arg, "-"):
			return opts, fmt.Errorf("unknown option %q\n%s", arg, providerResetUsage(provider))
		default:
			positional = append(positional, strings.TrimSpace(arg))
		}
	}
	if len(positional) != 1 || positional[0] == "" {
		return opts, errors.New(providerResetUsage(provider))
	}
	opts.account = positional[0]
	return opts, nil
}

// flagHelpError carries a usage text that is printed as help, not failure.
type flagHelpError string

func (e flagHelpError) Error() string { return string(e) }

// resetHolder is the daemon that holds the account, and its row there.
// where names it in full; label is the short form an answer line carries
// ("local", "server home").
type resetHolder struct {
	server srServerConfig
	where  string
	label  string
	row    proxy.AccountUsageStatus
}

// name is what the answer calls the account: its id, or for a Codex account with
// an opaque one the name that lists show.
func (h resetHolder) name() string {
	id := strings.TrimSpace(h.row.ID)
	if strings.HasPrefix(id, "codex-owner-") {
		return orPlaceholder(serverUsageDisplayAccount(h.row), id)
	}
	return id
}

// seen is what the person who asks saw of the account, for the daemon to hold
// against what it finds when his turn comes. While the daemon's mark of a refusal
// stands among the meters, what counts is the meters as they were read.
func (h resetHolder) seen() *proxy.SeenReset {
	seen := &proxy.SeenReset{Windows: h.row.Windows}
	if h.row.MeasuredWindows != nil {
		seen.Windows = h.row.MeasuredWindows
	}
	if reset := h.row.ComplimentaryReset; reset != nil && reset.Known {
		seen.Left = reset.Remaining
	}
	return seen
}

func localResetServer() srServerConfig {
	return localDaemon()
}

// findResetHolder finds the one daemon a claim may be sent to: --server when
// given, else this machine's daemon when it holds the account and no other
// reachable daemon holds one of the same name, else the one box that
// holds it. It never falls through past a local daemon that did
// not answer: names are unique only within one store, so the box's account
// of the same name may be a different login. It says exactly why when there
// is no holder.
func (r srRunner) findResetHolder(ctx context.Context, opts providerResetOptions) (resetHolder, error) {
	kind := "Claude"
	if opts.provider != accounts.ProviderClaude {
		kind = "Codex"
	}
	if opts.hasServer {
		server := localResetServer()
		where, label := "this machine's daemon", "local"
		if !isLocalServerName(opts.server) {
			resolved, err := r.resolveServer(opts.server)
			if err != nil {
				return resetHolder{}, err
			}
			server = resolved
			where = fmt.Sprintf("server %s (%s)", server.Name, redactedServerURL(server.URL))
			label = "server " + server.Name
		}
		statuses, available, err := r.fetchServerUsageStatuses(ctx, server)
		if err != nil {
			return resetHolder{}, fmt.Errorf("%s could not be read: %w", where, err)
		}
		if !available {
			return resetHolder{}, fmt.Errorf("%s does not report usage; upgrade it", where)
		}
		row, found, err := matchResetRow(statuses, opts.provider, opts.account)
		if err != nil {
			return resetHolder{}, fmt.Errorf("%s: %w", where, err)
		}
		if !found {
			return resetHolder{}, fmt.Errorf("%s holds no %s account %q%s", where, kind, opts.account,
				resetNameHint(resetRowNames(statuses, opts.provider), opts.account))
		}
		return resetHolder{server: server, where: where, label: label, row: row}, nil
	}

	pickServer, retryLocal := "--server <name>", " (or pass --server local)"
	if !knowsABox() {
		pickServer, retryLocal = "the command on the machine that holds it", ""
	}
	var notes, known []string
	var localHolder *resetHolder
	local := localResetServer()
	if loopbackEndpoint(local.URL) {
		statuses, available, err := r.fetchServerUsageStatuses(ctx, local)
		switch {
		case err != nil:
			return resetHolder{}, fmt.Errorf("this machine's daemon did not answer (%v), and it may hold %s account %q; nothing was sent. "+
				"Retry once it is back%s, or use %s for a box", err, kind, opts.account, retryLocal, pickServer)
		case !available:
			return resetHolder{}, fmt.Errorf("this machine's daemon does not report usage, so it cannot be ruled out as the holder of %s account %q; "+
				"nothing was sent. Upgrade it, or use %s", kind, opts.account, pickServer)
		}
		row, found, matchErr := matchResetRow(statuses, opts.provider, opts.account)
		if matchErr != nil {
			return resetHolder{}, fmt.Errorf("this machine's daemon: %w", matchErr)
		}
		if found {
			localHolder = &resetHolder{server: local, where: "this machine's daemon", label: "local", row: row}
		}
		known = append(known, resetRowNames(statuses, opts.provider)...)
	}

	var servers []srServerConfig
	if filepath.Clean(daemonFolder()) == filepath.Clean(storepath.StateDir()) { // else it is a service's, as on a box, where a claim (sudo sr) is meant for that box
		var err error
		if servers, err = r.boxes(ctx); err != nil {
			notes = append(notes, err.Error())
		}
	}
	var holders []resetHolder
	for _, server := range servers {
		statuses, available, err := r.fetchServerUsageStatuses(ctx, server)
		where := fmt.Sprintf("server %s (%s)", server.Name, redactedServerURL(server.URL))
		switch {
		case err != nil:
			notes = append(notes, where+" could not be read: "+err.Error())
			continue
		case !available:
			notes = append(notes, where+" does not report usage")
			continue
		}
		known = append(known, resetRowNames(statuses, opts.provider)...)
		row, found, matchErr := matchResetRow(statuses, opts.provider, opts.account)
		if matchErr != nil {
			if localHolder != nil {
				holders = append(holders, resetHolder{server: server, where: where})
				continue
			}
			return resetHolder{}, fmt.Errorf("%s: %w", where, matchErr)
		}
		if found {
			holders = append(holders, resetHolder{server: server, where: where, label: "server " + server.Name, row: row})
		}
	}
	if localHolder != nil {
		// The name is unique only within one store: an account of the same
		// name elsewhere may be another login, so nothing is guessed.
		var elsewhere []string
		for _, holder := range holders {
			elsewhere = append(elsewhere, holder.server.Name)
		}
		if len(elsewhere) > 0 {
			return resetHolder{}, fmt.Errorf("%s account %q is on this machine's daemon and also on %s (names are unique only within one daemon); "+
				"nothing was sent. Name the daemon with --server local or --server <name>", kind, opts.account, strings.Join(elsewhere, ", "))
		}
		return *localHolder, nil
	}
	switch len(holders) {
	case 1:
		return holders[0], nil
	case 0:
	default:
		names := make([]string, 0, len(holders))
		for _, holder := range holders {
			names = append(names, holder.server.Name)
		}
		return resetHolder{}, fmt.Errorf("%s account %q is on %d servers (%s); nothing was sent. Pick one with --server <name>", kind, opts.account, len(holders), strings.Join(names, ", "))
	}

	message := fmt.Sprintf("no daemon this machine can reach holds a %s account %q", kind, opts.account)
	if len(notes) > 0 {
		message += " (" + strings.Join(notes, "; ") + ")"
	}
	return resetHolder{}, errors.New(message + resetNameHint(known, opts.account))
}

// resetRowNames are the names an account can be claimed by on these rows.
func resetRowNames(statuses []proxy.AccountUsageStatus, provider accounts.Provider) []string {
	var names []string
	for _, status := range statuses {
		if resetRowClaimable(status, provider) {
			names = append(append(names, strings.TrimSpace(status.ID)), otherRowNames(status)...)
		}
	}
	return names
}

// otherRowNames are the names of a row's account but its id: the one that lists
// show for it and those that a setting may use.
func otherRowNames(status proxy.AccountUsageStatus) []string {
	return append(selectacct.OtherNames(status.ID, status.Email, status.Label), serverUsageDisplayAccount(status))
}

// resetNameHint is "; did you mean "chip-a"? nothing was sent" when
// account is a near miss (a transposed, dropped or wrong letter or two) of
// names, else "". Only a pointer: nothing is ever claimed from it.
func resetNameHint(names []string, account string) string {
	closest := closestNames(account, names, func(distance, letters int) bool {
		return distance <= 2 && 3*distance <= letters
	})
	if len(closest) == 0 {
		return ""
	}
	sort.Strings(closest)
	if len(closest) > 3 {
		closest = closest[:3]
	}
	quoted := make([]string, len(closest))
	for i, name := range closest {
		quoted[i] = strconvQuote(name)
	}
	return "; did you mean " + strings.Join(quoted, " or ") + "? nothing was sent"
}

// matchResetRow finds the account's row: by its id (the profile name) first,
// then by any name that a list shows for it (otherRowNames) ignoring case, when
// exactly one row answers to it. Always the WHOLE name: a fragment or prefix never
// matches, so a typo cannot land on another account. Rows without an id are never
// matched.
func matchResetRow(statuses []proxy.AccountUsageStatus, provider accounts.Provider, account string) (proxy.AccountUsageStatus, bool, error) {
	want := strings.TrimSpace(account)
	var candidates []proxy.AccountUsageStatus
	for _, status := range statuses {
		if !resetRowClaimable(status, provider) {
			continue
		}
		if status.ID == want {
			return status, true, nil
		}
		candidates = append(candidates, status)
	}
	var matches []proxy.AccountUsageStatus
	for _, status := range candidates {
		if slices.ContainsFunc(append(otherRowNames(status), strings.TrimSpace(status.ID)), func(name string) bool { return name != "" && strings.EqualFold(name, want) }) {
			matches = append(matches, status)
		}
	}
	switch len(matches) {
	case 0:
		return proxy.AccountUsageStatus{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		ids := make([]string, 0, len(matches))
		for _, status := range matches {
			ids = append(ids, status.ID)
		}
		sort.Strings(ids)
		return proxy.AccountUsageStatus{}, false, fmt.Errorf("%q names %d accounts (%s); use the account id", account, len(matches), strings.Join(ids, ", "))
	}
}

// resetRowClaimable reports a row a reset can be sent for: an OAuth account
// of the provider, with an id. A row without an id cannot be named in a
// claim: sent on, an empty id reads as "pick one for me" on the Codex route.
func resetRowClaimable(status proxy.AccountUsageStatus, provider accounts.Provider) bool {
	return status.AuthMode == accounts.AuthModeOAuth && resetRowProvider(status.Provider, provider) && strings.TrimSpace(status.ID) != ""
}

func resetRowProvider(got, want accounts.Provider) bool {
	if want == accounts.ProviderCodex {
		return got == accounts.ProviderCodex || got == ""
	}
	return got == want
}

func (r srRunner) providerReset(ctx context.Context, provider accounts.Provider, args []string) error {
	opts, err := parseProviderResetArgs(provider, args)
	if err != nil {
		var help flagHelpError
		if errors.As(err, &help) {
			fmt.Fprintln(r.out, string(help))
			return nil
		}
		return err
	}
	holder, err := r.findResetHolder(ctx, opts)
	if err != nil {
		return err
	}
	if opts.expiring {
		reset, hindered := proxy.NextReset(provider, holder.row.Resets, holder.row.ComplimentaryReset, holder.row.ResetsFromClaim)
		if ends, dated := reset.Expires(); hindered == "" && (!dated || time.Until(ends) > proxy.ResetByHand) {
			hindered = "none of its saved resets ends within a day"
		}
		if hindered != "" {
			return fmt.Errorf("%s (%s): nothing was used: %s", holder.name(), holder.label, hindered)
		}
	}
	if !opts.dryRun && !opts.yes {
		if err := r.confirmPartlyWastedReset(provider, holder); err != nil {
			return err
		}
	}
	if provider == accounts.ProviderClaude {
		return r.claudeResetAt(ctx, opts, holder)
	}
	return r.codexResetAt(ctx, opts, holder)
}

// lastDayHere is last_day in this machine's config.json.
func lastDayHere() time.Duration {
	settings, _, _, err := config.Load(daemonFolder())
	if err != nil {
		settings = config.Default()
	}
	return settings.LastDay.Duration
}

// resetWasteReasons says why a reset of this row now would be partly wasted
// (the owner's rule, 2026-10-01, §46.11): its week has more than
// providerResetAskHeadroom left, or rolls on its own within
// last_day of config.json (inside which no automatic claim is made either,
// §103). An unread weekly meter is a reason too: nothing
// says the reset is needed. Empty means just do it.
func resetWasteReasons(provider accounts.Provider, windows []accounts.UsageWindow) []string {
	var week *accounts.UsageWindow
	for i := range windows {
		weekly := isClaudeWeeklyWindow(windows[i])
		if provider != accounts.ProviderClaude {
			// A usage-based seat's 30-day spend cap is long but no week, and
			// a reset credit cannot lift it (§42): such a seat has no week.
			weekly = isLongQuotaWindow(windows[i]) && !isModelScopedWindow(windows[i]) && !accounts.IsSpendWindow(windows[i])
		}
		if weekly {
			week = &windows[i]
			break
		}
	}
	if week == nil {
		return []string{"its weekly meter has not been read"}
	}
	var reasons []string
	if left := 100 - week.UsedPercent; left > providerResetAskHeadroom {
		reasons = append(reasons, fmt.Sprintf("its week is %g%% used (%g%% left)", week.UsedPercent, left))
	}
	if roll := time.Duration(week.ResetAfterSeconds) * time.Second; roll > 0 && roll < lastDayHere() {
		reasons = append(reasons, "its week rolls on its own in "+formatDuration(week.ResetAfterSeconds))
	}
	return reasons
}

// confirmPartlyWastedReset asks y/N before a reset resetWasteReasons calls
// partly wasted, as `sr reset --all` asks before it spends: without a
// terminal it refuses, so a script has to pass --yes.
func (r srRunner) confirmPartlyWastedReset(provider accounts.Provider, holder resetHolder) error {
	reasons := resetWasteReasons(provider, holder.row.Windows)
	if len(reasons) == 0 {
		return nil
	}
	who := holder.name() + " (" + holder.label + ")"
	why := strings.Join(reasons, ", and ")
	if !inputIsInteractive(r.in) {
		return fmt.Errorf("%s: not reset: %s; re-run with --yes to reset it anyway", who, why)
	}
	answer, err := promptLine(r.out, bufio.NewReader(r.in), fmt.Sprintf("%s: %s. Reset it now? [y/N]: ", who, why))
	if err != nil {
		return err
	}
	if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
		return errors.New("aborted; nothing was reset")
	}
	return nil
}

// claudeReset is `sr claude reset`.
func (r srRunner) claudeReset(ctx context.Context, args []string) error {
	return r.providerReset(ctx, accounts.ProviderClaude, args)
}

// codexReset is `sr codex reset`.
func (r srRunner) codexReset(ctx context.Context, args []string) error {
	return r.providerReset(ctx, accounts.ProviderCodex, args)
}

// claudeResetAt claims the account's saved reset through the holding daemon
// in one call, or with --dry-run shows what that call would go by. It prints
// one line on a claim and returns an error (a non-zero exit) whenever nothing
// was claimed, or the answer was lost and it may have landed.
func (r srRunner) claudeResetAt(ctx context.Context, opts providerResetOptions, holder resetHolder) error {
	account := strings.TrimSpace(holder.row.ID)
	if account == "" {
		return errors.New("not claimed: the holding daemon's row has no account id")
	}
	if opts.dryRun {
		dryRun := true
		preview, err := r.postClaudeReset(ctx, holder.server, proxy.ClaudeResetRequest{Account: account, DryRun: &dryRun})
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(r.out)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(preview); err != nil {
			return err
		}
		if preview.Error != "" {
			return fmt.Errorf("could not read the reset: %s", preview.Error)
		}
		return nil
	}
	claim := false
	result, err := r.postClaudeReset(ctx, holder.server, proxy.ClaudeResetRequest{
		Account: account, DryRun: &claim, ConfirmAccount: account, Seen: holder.seen(),
	})
	who := account + " (" + holder.label + ")"
	if err != nil {
		var lost *resetAnswerLostError
		if errors.As(err, &lost) {
			return answerLost(fmt.Errorf("%s: may have landed: the claim's answer was lost (%v); %s",
				who, lost.err, resetLandedCheck))
		}
		return fmt.Errorf("%s: not claimed: %v", who, err)
	}
	line, claimed := claudeResetOutcome(result, account, holder.label, opts, time.Now())
	if !claimed && result.Lost != nil {
		return answerLost(errors.New(line))
	}
	if !claimed {
		return errors.New(line)
	}
	fmt.Fprintln(r.out, line)
	return nil
}

// resetAnswerLostError is a claim or redeem whose answer never came back
// after the request may have gone out: it may have landed.
type resetAnswerLostError struct{ err error }

func (e *resetAnswerLostError) Error() string { return e.err.Error() }
func (e *resetAnswerLostError) Unwrap() error { return e.err }

// resetRequestNeverSent reports a transport error that happened before the
// request could reach the daemon (no connection, no name, a refused
// certificate), so nothing was claimed. Anything else may have been sent.
// An admin request (doServerAdmin) knows whether it ever connected, and
// whether the public listener's gate refused it (PATCHES §43.2).
func resetRequestNeverSent(err error) bool {
	if nothing, known := requestDidNothing(err); known {
		return nothing
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var certErr *tls.CertificateVerificationError
	return errors.As(err, &certErr)
}

// postClaudeReset sends one request to the holding daemon's claim route.
func (r srRunner) postClaudeReset(ctx context.Context, server srServerConfig, request proxy.ClaudeResetRequest) (proxy.ClaudeResetResponse, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return proxy.ClaudeResetResponse{}, err
	}
	claim := request.DryRun != nil && !*request.DryRun
	// sr's runner client carries its own timeout (120 s); the daemon may wait
	// out 429s for minutes, so this call waits claudeResetCLITimeout whatever
	// it says. A claim for a box goes through this machine's daemon, which
	// sends it once (2026-09-30: "make them work over public admin").
	res, err := r.doServerAdmin(ctx, server, serverAdminCall{
		method:        http.MethodPost,
		path:          proxy.ClaudeResetPath,
		body:          body,
		header:        http.Header{"Content-Type": {"application/json"}},
		timeout:       claudeResetCLITimeout,
		clientTimeout: claudeResetCLITimeout,
	})
	if err != nil {
		if claim && !resetRequestNeverSent(err) {
			return proxy.ClaudeResetResponse{}, &resetAnswerLostError{err: err}
		}
		return proxy.ClaudeResetResponse{}, err
	}
	defer res.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode == http.StatusNotFound && !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return proxy.ClaudeResetResponse{}, fmt.Errorf("%s does not have %s yet; deploy this build there first", server.Name, proxy.ClaudeResetPath)
	}
	var response proxy.ClaudeResetResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		switch {
		case claim && (readErr != nil || res.StatusCode >= 500 || (res.StatusCode >= 200 && res.StatusCode < 300)):
			// The daemon took the request and its answer did not arrive whole.
			return proxy.ClaudeResetResponse{}, &resetAnswerLostError{err: fmt.Errorf("%s: %s", res.Status, orPlaceholder(strings.TrimSpace(string(raw)), "unreadable body"))}
		case res.StatusCode < 200 || res.StatusCode >= 300:
			return proxy.ClaudeResetResponse{}, fmt.Errorf("the daemon refused the request: %s %s", res.Status, strings.TrimSpace(string(raw)))
		}
		return proxy.ClaudeResetResponse{}, fmt.Errorf("decode claude reset response: %w", err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return response, errors.New(orPlaceholder(response.Error, res.Status))
	}
	return response, nil
}

// resetLandedCheck is where a user sees whether a reset whose answer was lost
// landed: the Resets column (the 1x reset column before PATCHES §113).
const resetLandedCheck = "`sr status` shows whether it landed (the Resets column)"

// resetAskAgain is what the same command does after a claim whose answer got lost,
// on a daemon that says which claim that is (proxy.LostClaim).
const resetAskAgain = "Run the same command again in a few minutes: it finds out, and uses this same reset or none"

// lostClaimLine is what is known of a claim of what ("week reset") whose answer got
// lost: that page shows its reset used, or nothing yet, and why.
func lostClaimLine(lost proxy.LostClaim, found bool, what, page, why string) string {
	when := ""
	if lost.Before {
		when = " at " + lost.At.Local().Format("Mon Jan 2 15:04 MST")
		if lost.Automatic {
			when = " by the daemon itself" + when
		}
	}
	switch {
	case found && lost.Before:
		return what + " claimed" + when + " — its answer got lost, but " + page + " shows it used; no other reset was used"
	case found:
		return what + " claimed — the answer got lost, but " + page + " shows it used"
	case lost.Before:
		return "still not known whether the " + what + " claimed" + when + " was used: " + why + ". No other reset was used. " + resetAskAgain
	}
	return "not known whether the " + what + " was used: " + why + ". " + resetAskAgain
}

// usageWindowPercent is the named window's used percent.
func usageWindowPercent(windows []accounts.UsageWindow, name string) (float64, bool) {
	for _, window := range windows {
		if window.Name == name {
			return window.UsedPercent, true
		}
	}
	return 0, false
}

// claudeResetBeforeAfter is "7d 100% -> 0% used, 5h 0%, Fable 116% -> 0%":
// each meter after the claim, with where it stood before when that differs.
func claudeResetBeforeAfter(before, after []accounts.UsageWindow) string {
	var parts []string
	meters := []struct{ name, label string }{{"7d", "7d"}, {"5h", "5h"}}
	for _, family := range models.Families() {
		meters = append(meters, struct{ name, label string }{family.Window, family.Title})
	}
	for _, meter := range meters {
		now, ok := usageWindowPercent(after, meter.name)
		if !ok {
			continue
		}
		part := fmt.Sprintf("%s %g%%", meter.label, now)
		if was, ok := usageWindowPercent(before, meter.name); ok && was != now {
			part = fmt.Sprintf("%s %g%% -> %g%%", meter.label, was, now)
		}
		if len(parts) == 0 {
			part += " used"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

// claudeResetWeeklyAt is when the weekly window rolls on its own, in local
// time: the claim answer's weekly_resets_at, else the block's, else the 7d
// meter's own clock.
func claudeResetWeeklyAt(result proxy.ClaudeResetResponse, now time.Time) string {
	for _, value := range []string{result.WeeklyResetsAt, statusWeeklyResetsAt(result.Status)} {
		if at, ok := agentclaude.ParseResetTime(value); ok {
			return at.Local().Format("Mon Jan 2 15:04 MST")
		}
	}
	for _, window := range append(append([]accounts.UsageWindow(nil), result.WindowsAfter...), result.Windows...) {
		if window.Name == "7d" && window.ResetAfterSeconds > 0 {
			return now.Add(time.Duration(window.ResetAfterSeconds) * time.Second).Local().Format("Mon Jan 2 15:04 MST")
		}
	}
	return ""
}

func statusWeeklyResetsAt(status *agentclaude.ResetStatus) string {
	if status == nil {
		return ""
	}
	return status.WeeklyResetsAt
}

// atLeastAMinute rounds a short wait or age up to a minute, the smallest
// unit formatDuration prints.
func atLeastAMinute(seconds int64) int64 {
	if seconds < 60 {
		return 60
	}
	return seconds
}

func resetsLeftText(left int) string {
	if left == 1 {
		return "1 reset left"
	}
	return fmt.Sprintf("%d resets left", left)
}

// claudeResetOutcome is the one line a claim prints, and whether a reset was
// claimed. Anthropic's result and reason are quoted verbatim; "may have
// landed" is said only when the answer leaves that open.
func claudeResetOutcome(result proxy.ClaudeResetResponse, account, label string, opts providerResetOptions, now time.Time) (string, bool) {
	who := orPlaceholder(strings.TrimSpace(result.Account), account) + " (" + label + ")"
	waited := ""
	if result.RateLimitWaitSeconds > 0 {
		waited = " (waited " + formatDuration(atLeastAMinute(result.RateLimitWaitSeconds)) + " on Anthropic's rate limit)"
	}
	reason := ""
	if result.Reason != "" {
		reason = " (" + result.Reason + ")"
	}
	check := "; " + resetLandedCheck // from a daemon that names no lost claim (before PATCHES §170.5)
	if lost := result.Lost; lost != nil {
		what, why := "reset", orPlaceholder(lost.Why, orPlaceholder(result.Refusal, orPlaceholder(result.Error, "Anthropic answered "+result.Result+reason)))
		switch agentclaude.ResetKind(lost.Kind) {
		case agentclaude.ResetKindWeek:
			what = "week reset"
		case agentclaude.ResetKindFable:
			what = "Fable reset"
		}
		if !result.FoundUsed {
			return who + ": " + lostClaimLine(*lost, false, what, "", why) + waited, false
		}
		line := who + ": " + lostClaimLine(*lost, true, what, "Anthropic's usage page", "")
		if meters := claudeResetBeforeAfter(result.Windows, result.WindowsAfter); meters != "" {
			line += "; " + meters
		}
		if result.ResetsLeftAfter != nil {
			line += "; " + resetsLeftText(*result.ResetsLeftAfter)
		}
		return line + waited, true
	}
	switch result.Result {
	case agentclaude.ResetResultReset:
		// The "before" meters and the early-use note are as of the block the
		// claim went by: the daemon's cached read, when it used one.
		asOf := ""
		if result.StatusSource == "cache" {
			asOf = "the daemon's read " + formatDuration(atLeastAMinute(result.StatusAgeSeconds)) + " ago"
		}
		var parts []string
		if len(result.Cleared) > 0 {
			parts = append(parts, "cleared "+strings.Join(result.Cleared, ", "))
		}
		if meters := claudeResetBeforeAfter(result.Windows, result.WindowsAfter); meters != "" {
			if asOf != "" && strings.Contains(meters, "->") {
				meters += " (before: " + asOf + ")"
			}
			parts = append(parts, meters)
		}
		if weekly := claudeResetWeeklyAt(result, now); weekly != "" {
			parts = append(parts, "weekly reset still "+weekly)
		}
		if result.ResetsLeftAfter != nil {
			parts = append(parts, resetsLeftText(*result.ResetsLeftAfter))
		}
		line := who + ": " + claudeResetKindLabel(result.Grant) + " claimed"
		if len(parts) > 0 {
			line += " — " + strings.Join(parts, "; ")
		}
		if result.EarlyUse {
			exhausted := "none"
			if result.Status != nil && len(result.Status.Exhausted) > 0 {
				exhausted = strings.Join(result.Status.Exhausted, ", ")
			}
			note := "; note: it was not at a limit this reset clears"
			if asOf != "" {
				note = "; note: as of that read it was not at a limit this reset clears"
				if !strings.Contains(line, asOf) {
					note = "; note: as of " + asOf + " it was not at a limit this reset clears"
				}
			}
			line += note + " (exhausted: " + exhausted + ")"
		}
		return line + waited, true
	case agentclaude.ResetResultUnavailable:
		answered := ""
		if result.AnsweredResult != "" {
			answered = ", result " + strconvQuote(result.AnsweredResult)
		}
		return who + ": may have landed — Anthropic answered unavailable" + reason + answered + check + waited, false
	case agentclaude.ResetResultError:
		detail := orPlaceholder(result.Error, "no detail")
		if result.HTTPStatus >= 400 && result.HTTPStatus < 500 {
			// Anthropic read the claim and turned it down. Claude Code still
			// files it under "could not confirm".
			return who + ": most likely not claimed: " + detail + check + waited, false
		}
		return who + ": may have landed — no definite answer: " + detail + check + waited, false
	case agentclaude.ResetResultAuthError:
		status := ""
		if result.HTTPStatus != 0 {
			status = fmt.Sprintf(" (HTTP %d)", result.HTTPStatus)
		}
		return who + ": not claimed: Anthropic refused the account's token" + status + "; not refreshed or retried, check it in `sr status`" + waited, false
	case agentclaude.ResetResultRateLimited:
		return who + ": not claimed: Anthropic still rate-limited the claim (HTTP 429)" + waited + "; nothing was used, try again in a few minutes", false
	case agentclaude.ResetResultIneligible:
		line := who + ": not claimed: Anthropic answered ineligible" + reason
		switch result.Reason {
		case "surface":
			line += "; it did not take the claim from a Claude Code CLI client, and the reset is still saved (claude.ai can claim it)"
		case "cli_version":
			line += fmt.Sprintf("; the daemon presents %s: set %s to the current Claude Code version on the holding daemon and restart it",
				agentclaude.ResetClientUserAgent, agentclaude.ClaudeCodeVersionEnv)
		}
		return line + waited, false
	case agentclaude.ResetResultCooldown:
		until := ""
		if result.CooldownUntil != "" {
			until = " until " + result.CooldownUntil
		}
		return who + ": not claimed: Anthropic answered cooldown" + reason + until + waited, false
	case "":
		why := orPlaceholder(result.Refusal, orPlaceholder(result.Error, "the daemon sent nothing"))
		if result.StatusSource == "cache" && result.Refusal != "" {
			why += fmt.Sprintf(" (the daemon's read %s ago)", formatDuration(atLeastAMinute(result.StatusAgeSeconds)))
		}
		return who + ": not claimed: " + why + waited, false
	default:
		// already_used, not_limited, and anything newer: verbatim.
		return who + ": not claimed: Anthropic answered " + result.Result + reason + waited, false
	}
}

// claudeResetKindLabel names what the claimed grant gives back (PATCHES
// §64): a week reset refills the general week, a Fable reset only the Fable
// limit and the part of the week Fable usage spent.
func claudeResetKindLabel(grant *agentclaude.ResetGrant) string {
	if grant == nil {
		return "reset"
	}
	switch grant.Kind() {
	case agentclaude.ResetKindWeek:
		return "week reset"
	case agentclaude.ResetKindFable:
		return "Fable reset"
	}
	return "reset"
}

func strconvQuote(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

// codexResetAt is `sr codex reset` against the holding daemon, on the same
// /_subrouter/rate-limit-reset route `sr reset <email>` uses: one redeem of
// that one account in one call, or with --dry-run the route's dry run.
func (r srRunner) codexResetAt(ctx context.Context, opts providerResetOptions, holder resetHolder) error {
	// A redeem names its account, or an older daemon could take one of its own
	// choice.
	account := strings.TrimSpace(holder.row.ID)
	if account == "" {
		return errors.New("not redeemed: the holding daemon's row has no account id")
	}
	// anytime: the explicit one-account verb redeems whether or not the
	// account is at its weekly limit (the owner's decision, PATCHES §46.8).
	// `sr reset` and the auto-reset never send it.
	payload, err := r.postReset(ctx, holder.server, resetQuery{email: account, dryRun: opts.dryRun, anytime: true, seen: holder.seen()})
	who := holder.name() + " (" + holder.label + ")"
	if err != nil {
		var lost *resetAnswerLostError
		if !opts.dryRun && errors.As(err, &lost) {
			return answerLost(fmt.Errorf("%s: may have landed: the redeem's answer was lost (%v); %s", who, lost.err, resetLandedCheck))
		}
		if opts.dryRun {
			return err
		}
		return fmt.Errorf("%s: not redeemed: %v", who, err)
	}
	var result proxy.RateLimitResetResult
	if len(payload.Results) > 0 {
		result = payload.Results[0]
	}
	before := result.WindowsBefore
	if len(before) == 0 {
		before = holder.row.Windows
	}
	if opts.dryRun {
		line := who + ": "
		if result.Eligible && result.Error == "" {
			line += "would redeem one reset credit"
			if result.EarlyUse {
				line += " (not at its weekly limit)"
			}
		} else {
			line += "nothing to redeem: " + orPlaceholder(result.Error, "the server found nothing to redeem")
		}
		fmt.Fprintf(r.out, "%s — 7d %s (dry run; nothing was redeemed)\n", line, longUsageSummary(before))
		return nil
	}
	if result.Lost != nil && !result.FoundUsed {
		return answerLost(errors.New(who + ": " + lostClaimLine(*result.Lost, false, "reset credit", "", orPlaceholder(result.Lost.Why, result.Error))))
	}
	if !result.Reset || payload.Reset == 0 {
		return fmt.Errorf("%s: not redeemed: %s", who, orPlaceholder(result.Error, "the daemon redeemed nothing"))
	}
	line := who + ": reset credit redeemed"
	if result.Lost != nil {
		line = who + ": " + lostClaimLine(*result.Lost, true, "reset credit", "the account's list of credits", "")
	}
	if was, ok := codexWeeklyPercent(before); ok {
		meters := fmt.Sprintf("7d %g%%", was)
		if now, ok := codexWeeklyPercent(result.WindowsAfter); ok && now != was {
			meters += fmt.Sprintf(" -> %g%%", now)
		}
		line += " — " + meters + " used"
	}
	if result.EarlyUse {
		line += "; note: it was not at its weekly limit"
	}
	fmt.Fprintln(r.out, line)
	return nil
}

// codexWeeklyPercent is the used percent of a Codex account's weekly window.
func codexWeeklyPercent(windows []accounts.UsageWindow) (float64, bool) {
	for _, window := range windows {
		if isLongQuotaWindow(window) {
			return window.UsedPercent, true
		}
	}
	return 0, false
}

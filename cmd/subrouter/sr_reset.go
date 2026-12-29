package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// reset implements `sr reset`: it uses a saved Codex reset on an account whose week is spent. server is the daemon that holds the
// accounts, and the daemon alone redeems: it knows which claim is under way, keeps a record of each, and serves the account again
// at once.
func (r srRunner) reset(ctx context.Context, args []string, server srServerConfig) error {
	flags := flag.NewFlagSet("reset", flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	flags.Usage = func() {
		fmt.Fprintf(r.errOut, "usage: %s reset [email] [--all [--yes]] [--gto [-n N]] [--candidates] [--min-wait D] [--local]\n", r.programOrSubrouter())
		fmt.Fprintln(r.errOut, "  Redeem a ChatGPT Pro rate-limit reset credit.")
		fmt.Fprintln(r.errOut, "  No args: reset the best cooked account with a credit available.")
		fmt.Fprintln(r.errOut, "  <email>: reset a specific account.")
		fmt.Fprintln(r.errOut, "  --all: reset every cooked account that has a credit. Shows the list and")
		fmt.Fprintln(r.errOut, "         asks first; --yes skips the question.")
		fmt.Fprintln(r.errOut, "  --candidates: list cooked accounts with a credit, by weekly wait and")
		fmt.Fprintln(r.errOut, "         credit expiry (no redeem).")
		fmt.Fprintln(r.errOut, "  --min-wait D: with no args, --all, or --candidates, skip accounts whose")
		fmt.Fprintln(r.errOut, "         weekly window resets on its own within D (e.g. 1d, 12h).")
		fmt.Fprintln(r.errOut, "  --gto: reset weekly-cooked account(s), ranked by the weekly wait a credit")
		fmt.Fprintln(r.errOut, "         skips (longest first). Accounts blocked only by the 5h window never qualify.")
		fmt.Fprintln(r.errOut, "  -n N:  with --gto, redeem the top N ranked accounts (default 1).")
		fmt.Fprintln(r.errOut, "  --list: show every account's available reset credits with expiry (no redeem).")
		fmt.Fprintln(r.errOut, "  --local: this machine's accounts, also when the environment names a box.")
	}
	all := flags.Bool("all", false, "reset every cooked account that has an available credit")
	gto := flags.Bool("gto", false, "reset weekly-cooked account(s) ranked by the weekly wait a credit skips; never 5h-only cooks")
	count := flags.Int("n", 1, "with --gto, how many top-ranked accounts to redeem")
	list := flags.Bool("list", false, "list every account's available reset credits with expiry (no redeem)")
	dryRun := flags.Bool("dry-run", false, "list eligible accounts without redeeming a credit")
	yes := flags.Bool("yes", false, "with --all, redeem without asking for confirmation")
	listCandidates := flags.Bool("candidates", false, "list reset candidates by weekly wait and credit expiry (no redeem)")
	minWaitRaw := flags.String("min-wait", "", "skip accounts whose weekly window resets on its own within this long, e.g. 1d or 12h")
	local := flags.Bool("local", false, "this machine's accounts, also when the environment names a box")
	positional, err := parseFlagsAnywhere(flags, args)
	if err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if len(positional) > 1 {
		return fmt.Errorf("reset takes at most one account, got %d: %s", len(positional), strings.Join(positional, " "))
	}
	email := ""
	if len(positional) > 0 {
		email = strings.TrimSpace(positional[0])
	}
	if email != "" && *all {
		return fmt.Errorf("pass either an email or --all, not both")
	}
	if *list && (email != "" || *all || *gto) {
		return fmt.Errorf("--list only reports credits; do not combine it with an email, --all, or --gto")
	}
	if *gto && (email != "" || *all) {
		return fmt.Errorf("--gto selects candidates itself; do not combine it with an email or --all")
	}
	minWait, err := parseWaitDuration(*minWaitRaw)
	if err != nil {
		return fmt.Errorf("--min-wait: %w", err)
	}
	if *listCandidates && (email != "" || *all || *gto || *list) {
		return fmt.Errorf("--candidates lists accounts itself; do not combine it with an email, --all, --gto, or --list")
	}
	if minWait > 0 && (email != "" || *gto || *list) {
		return fmt.Errorf("--min-wait applies to the default pick, --all, and --candidates")
	}
	if !*gto && *count != 1 {
		return fmt.Errorf("-n only applies with --gto")
	}
	if *gto && *count < 1 {
		return fmt.Errorf("-n must be at least 1")
	}
	if *local {
		server = localDaemon()
	}

	switch {
	case *list:
		return r.resetList(ctx, server)
	case *gto:
		return r.resetGTO(ctx, server, *count, *dryRun)
	case *listCandidates, *all && !*dryRun:
		return r.resetAll(ctx, server, minWait, *listCandidates, *yes)
	}
	answer, err := r.askReset(ctx, server, resetQuery{email: email, all: *all, dryRun: *dryRun, minWait: minWait})
	if err != nil {
		return err
	}
	if len(answer.Results) == 0 && !*dryRun {
		if minWait > 0 {
			return fmt.Errorf("no cooked account with a reset credit waits at least %s", formatDuration(minWait))
		}
		return errors.New("no cooked account has a rate-limit reset credit available")
	}
	printResetResults(r.out, answer.DryRun, answer.Reset, answer.Results)
	return resetFailuresError(answer.Results)
}

// parseWaitDuration parses a --min-wait value. It accepts Go durations plus
// a "d" suffix for days (1d, 1d12h), and returns whole seconds.
func parseWaitDuration(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	var days int64
	if i := strings.Index(raw, "d"); i >= 0 {
		n, err := strconv.ParseInt(raw[:i], 10, 64)
		if err != nil || n < 0 || n > 365 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		days = n
		raw = raw[i+1:]
	}
	var rest time.Duration
	if raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		rest = d
	}
	return days*24*60*60 + int64(rest/time.Second), nil
}

// inputIsInteractive reports whether in can answer a prompt: a terminal,
// or a non-file reader supplied by a caller (tests). A pipe or /dev/null
// cannot, so scripts must pass --yes.
func inputIsInteractive(in io.Reader) bool {
	if in == nil {
		return false
	}
	if f, ok := in.(*os.File); ok {
		return term.IsTerminal(int(f.Fd()))
	}
	return true
}

// resetAll shows what the daemon would redeem, and redeems exactly the accounts that it showed, one at a time, once somebody has said
// yes. A script says it with --yes.
func (r srRunner) resetAll(ctx context.Context, server srServerConfig, minWait int64, listOnly, yes bool) error {
	preview, err := r.askReset(ctx, server, resetQuery{all: true, dryRun: true, minWait: minWait})
	if err != nil {
		return err
	}
	printResetCandidates(r.out, time.Now(), preview.Results)
	targets := slices.DeleteFunc(preview.Results, func(res proxy.RateLimitResetResult) bool { return !res.Eligible || res.Error != "" })
	if listOnly || len(targets) == 0 {
		return nil
	}
	if !yes {
		if !inputIsInteractive(r.in) {
			return fmt.Errorf("--all would redeem %d reset credit(s); re-run with --yes to confirm", len(targets))
		}
		answer, err := promptLine(r.out, bufio.NewReader(r.in), fmt.Sprintf("Redeem %d reset credit(s)? [y/N]: ", len(targets)))
		if err != nil {
			return err
		}
		if a := strings.ToLower(answer); a != "y" && a != "yes" {
			return errors.New("aborted; no credits redeemed")
		}
	}
	ids, names := make([]string, len(targets)), make([]string, len(targets))
	for i, target := range targets {
		ids[i], names[i] = target.Email, resetName(target)
	}
	return r.resetEach(ctx, server, ids, names)
}

// resetEach redeems the accounts one after the other and prints them by their names.
func (r srRunner) resetEach(ctx context.Context, server srServerConfig, ids, names []string) error {
	var results []proxy.RateLimitResetResult
	reset := 0
	for i, id := range ids {
		answer, err := r.askReset(ctx, server, resetQuery{email: id})
		if err != nil {
			answer.Results = []proxy.RateLimitResetResult{{Error: err.Error()}}
		}
		for _, result := range answer.Results {
			result.Name = names[i]
			results = append(results, result)
		}
		reset += answer.Reset
	}
	printResetResults(r.out, false, reset, results)
	return resetFailuresError(results)
}

// printResetCandidates prints sweep candidates longest wait first with their
// soonest credit expiry, followed by any accounts the sweep could not read.
func printResetCandidates(out io.Writer, now time.Time, results []proxy.RateLimitResetResult) {
	var eligible, failed []proxy.RateLimitResetResult
	for _, res := range results {
		if res.Eligible && res.Error == "" {
			eligible = append(eligible, res)
		} else if res.Error != "" {
			failed = append(failed, res)
		}
	}
	if len(eligible) == 0 {
		fmt.Fprintln(out, "No accounts are eligible for a rate-limit reset.")
	} else {
		fmt.Fprintf(out, "%d account(s) eligible for a reset:\n", len(eligible))
		for _, res := range eligible {
			wait := "wait unknown"
			if res.WeeklyWaitSeconds > 0 {
				wait = "waits " + formatDuration(res.WeeklyWaitSeconds)
			}
			expiry := "no credit expiry reported"
			if t, err := time.Parse(time.RFC3339, res.CreditExpiresAt); err == nil {
				expiry = "credit " + formatExpiryFromNow(t, now)
			}
			fmt.Fprintf(out, "  %-32s %-14s %s\n", resetName(res), wait, expiry)
		}
	}
	for _, res := range failed {
		fmt.Fprintf(out, "  %-32s error: %s\n", resetName(res), res.Error)
	}
}

// resetName is whose result it is, for a person. An account that the daemon did not find has only what was asked for.
func resetName(res proxy.RateLimitResetResult) string { return cmp.Or(res.Name, res.Email) }

// resetAnswer is a daemon's answer to a resetQuery.
type resetAnswer struct {
	Reset   int                          `json:"reset"`
	DryRun  bool                         `json:"dry_run"`
	Results []proxy.RateLimitResetResult `json:"results"`
}

// resetQuery is one rate-limit-reset request: one account (email),
// every cooked one (all), or with neither the daemon's own pick.
type resetQuery struct {
	email   string
	all     bool
	dryRun  bool
	minWait int64
	// anytime redeems the named account whether or not it is at its weekly
	// limit. Only `sr codex reset <name|email>` sets it; the
	// daemon refuses it beside all or its own pick.
	anytime bool
	// seen is the row that the command goes by.
	seen *proxy.SeenReset
}

// askReset is postReset for `sr reset`, with what a person can do when no answer came.
func (r srRunner) askReset(ctx context.Context, server srServerConfig, query resetQuery) (resetAnswer, error) {
	answer, err := r.postReset(ctx, server, query)
	var lost *resetAnswerLostError
	switch {
	case errors.As(err, &lost):
		err = answerLost(fmt.Errorf("may have landed: the redeem's answer was lost (%w); %s", lost, resetLandedCheck))
	case err != nil:
		err = r.silentHere(server, err)
	}
	return answer, err
}

// silentHere is err, or what to do when it is that no daemon answers on this machine.
func (r srRunner) silentHere(server srServerConfig, err error) error {
	if server.box != nil || server.TenantKey != "" || !nothingListens(err) {
		return err
	}
	if _, denied := findControlSock(); denied != nil {
		err = denied
	}
	return r.noDaemonPage(err)
}

func (r srRunner) postReset(ctx context.Context, server srServerConfig, query resetQuery) (resetAnswer, error) {
	q := url.Values{}
	if query.all {
		q.Set("all", "true")
	}
	if query.email != "" {
		q.Set("email", query.email)
	}
	if query.email == "" && !query.all {
		q.Set("best", "true")
	}
	if query.dryRun {
		q.Set("dry_run", "true")
	}
	if query.minWait > 0 {
		q.Set("min_wait_seconds", strconv.FormatInt(query.minWait, 10))
	}
	if query.anytime && query.email != "" && !query.all {
		q.Set("anytime", "true")
	}
	call := serverAdminCall{
		method:  http.MethodPost,
		path:    "/_subrouter/rate-limit-reset?" + q.Encode(),
		timeout: 60 * time.Second,
	}
	if query.email != "" && !query.dryRun {
		// The daemon may wait out OpenAI's 429s.
		call.timeout = proxy.CodexRedeemBudget + time.Minute
		call.clientTimeout = call.timeout
	}
	if query.seen != nil {
		call.body, _ = json.Marshal(map[string]any{"seen": query.seen})
		call.header = http.Header{"Content-Type": {"application/json"}}
	}
	res, err := r.doServerAdmin(ctx, server, call)
	if err != nil {
		if !query.dryRun && !resetRequestNeverSent(err) {
			// Same message; the type says that it may have landed.
			return resetAnswer{}, &resetAnswerLostError{err: err}
		}
		return resetAnswer{}, err
	}
	defer res.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if len(body) == 0 {
			return resetAnswer{}, fmt.Errorf("rate-limit reset failed: %s", res.Status)
		}
		return resetAnswer{}, fmt.Errorf("rate-limit reset failed: %s\n%s", res.Status, bytes.TrimSpace(body))
	}
	var answer resetAnswer
	if err := cmp.Or(readErr, json.Unmarshal(body, &answer)); err != nil {
		err = fmt.Errorf("decode reset response: %w", err)
		if !query.dryRun { // it was answered with success, and then cut
			err = &resetAnswerLostError{err: err}
		}
		return resetAnswer{}, err
	}
	return answer, nil
}

// resetFailuresError turns per-account redemption failures into a non-zero
// exit. The results are already printed; this only reports how many failed.
func resetFailuresError(results []proxy.RateLimitResetResult) error {
	failed := 0
	for _, res := range results {
		if res.Error != "" {
			failed++
		}
	}
	if failed == 0 {
		return nil
	}
	return fmt.Errorf("%d of %d rate-limit reset(s) failed", failed, len(results))
}

func printResetResults(out io.Writer, dryRun bool, resetCount int, results []proxy.RateLimitResetResult) {
	if len(results) == 0 {
		fmt.Fprintln(out, "No accounts are eligible for a rate-limit reset.")
		return
	}
	verb := "Reset"
	if dryRun {
		verb = "Would reset"
	}
	fmt.Fprintf(out, "%s %d/%d accounts:\n", verb, resetCount, len(results))
	for _, res := range results {
		fmt.Fprintln(out, resetResultLine(res))
	}
}

func resetResultLine(res proxy.RateLimitResetResult) string {
	var b strings.Builder
	b.WriteString("  " + resetName(res))
	switch {
	case res.Lost != nil && !res.FoundUsed:
		b.WriteString(": " + lostClaimLine(*res.Lost, false, "reset credit", "", orPlaceholder(res.Lost.Why, res.Error)))
	case res.Error != "":
		b.WriteString(": ")
		b.WriteString(res.Error)
	case res.Reset:
		before := longUsageSummary(res.WindowsBefore)
		after := longUsageSummary(res.WindowsAfter)
		if before != "" || after != "" {
			fmt.Fprintf(&b, ": 7d %s -> %s", before, after)
		} else {
			b.WriteString(": reset")
		}
		if res.Credit != nil && res.Credit.Status != "" {
			fmt.Fprintf(&b, " (credit %s)", res.Credit.Status)
		}
	case res.DryRun:
		b.WriteString(": eligible ")
		b.WriteString(longUsageSummary(res.WindowsBefore))
	default:
		b.WriteString(": no action")
	}
	return b.String()
}

// longUsageSummary renders the 7d (secondary) window as "used%/resets-in".
func longUsageSummary(windows []accounts.UsageWindow) string {
	for _, w := range windows {
		if !isLongQuotaWindow(w) {
			continue
		}
		if w.ResetAfterSeconds > 0 {
			return fmt.Sprintf("%g%%/%s", w.UsedPercent, formatDuration(w.ResetAfterSeconds))
		}
		return fmt.Sprintf("%g%%", w.UsedPercent)
	}
	return "?"
}

// formatExpiryFromNow renders how long until expiry relative to now.
func formatExpiryFromNow(expiry, now time.Time) string {
	d := expiry.Sub(now)
	if d <= 0 {
		return "expired"
	}
	return "expires in " + formatDuration(int64(d/time.Second))
}

// resetList is every account's saved resets with the soonest end, as the daemon reads them at OpenAI.
func (r srRunner) resetList(ctx context.Context, server srServerConfig) error {
	res, err := r.doServerAdmin(ctx, server, serverAdminCall{
		method:  http.MethodGet,
		path:    "/_subrouter/reset-credits",
		timeout: 60 * time.Second,
	})
	if err != nil {
		return r.silentHere(server, err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("reset-credits failed: %s", res.Status)
	}
	var page struct {
		Accounts []proxy.ResetCreditsAccount `json:"accounts"`
	}
	if err := json.NewDecoder(res.Body).Decode(&page); err != nil {
		return fmt.Errorf("decode reset-credits response: %w", err)
	}
	now, total, withCredits := time.Now(), 0, 0
	for _, account := range page.Accounts {
		total += account.Count
		switch soonest := soonestCreditExpiry(account.Credits); {
		case account.Error != "":
			fmt.Fprintf(r.out, "  %-28s error: %s\n", account.Email, account.Error)
			continue
		case account.Count == 0:
			continue
		case soonest.IsZero():
			fmt.Fprintf(r.out, "  %-28s %d credit(s), no expiry reported\n", account.Email, account.Count)
		default:
			fmt.Fprintf(r.out, "  %-28s %d credit(s), soonest %s\n", account.Email, account.Count, formatExpiryFromNow(soonest, now))
		}
		withCredits++
	}
	fmt.Fprintf(r.out, "%d reset credit(s) across %d account(s).\n", total, withCredits)
	return nil
}

// soonestCreditExpiry is the earliest end of some credits, zero when none says one.
func soonestCreditExpiry(credits []accounts.RateLimitResetCredit) (soonest time.Time) {
	for _, credit := range credits {
		if at, err := time.Parse(time.RFC3339, credit.ExpiresAt); err == nil && (soonest.IsZero() || at.Before(soonest)) {
			soonest = at
		}
	}
	return soonest
}

// A redeemed credit restarts the account's weekly window, so every later
// reset arrives sooner by the wait it skips: a credit is worth
// weeklyWait/7d of a window. It does nothing for a short (5h) window, and
// spending it on an account whose weekly window is not full throws away
// what is left of that window.
const (
	gtoWeekSeconds int64 = 7 * 24 * 60 * 60
	// gtoResetLowValueWait: below it a credit buys under 4% of a window.
	gtoResetLowValueWait int64 = 6 * 60 * 60
	// gtoResetGoodWait: the account cooked early in its window, the most a
	// credit is usually worth.
	gtoResetGoodWait int64 = 4 * 24 * 60 * 60
)

// gtoResetCandidate is one weekly-cooked account that still holds a credit.
type gtoResetCandidate struct {
	// id selects the account; name names it for people.
	id, name          string
	weeklyWaitSeconds int64
	creditsRemaining  int
}

// percent is the share of a weekly window that the credit buys.
func (c gtoResetCandidate) percent() int {
	return int(100*float64(min(c.weeklyWaitSeconds, gtoWeekSeconds))/float64(gtoWeekSeconds) + 0.5)
}

// complimentaryResetRemaining reports how many reset credits an account holds,
// treating an available-but-uncounted credit as one.
func complimentaryResetRemaining(info *accounts.ComplimentaryResetInfo) int {
	if info == nil || !info.Available {
		return 0
	}
	if info.Remaining != nil {
		return *info.Remaining
	}
	return 1
}

// gtoResetCandidates ranks weekly-cooked, credit-holding Codex accounts by
// what a credit is worth on each (the longest weekly wait first) and reports
// how many Codex accounts are usable now. Accounts blocked only by the 5h
// window are neither: a credit would restart their weekly window and waste
// what is left of it. It also names the credit-holding accounts it passed
// over because they are cooked on a spend cap, so the caller can say why.
func gtoResetCandidates(rows []srUsageRow) (usableNow int, candidates []gtoResetCandidate, spendCapped []string) {
	for _, row := range rows {
		if row.err != nil || usageProvider(row) != accounts.ProviderCodex || row.authMode != accounts.AuthModeOAuth {
			continue
		}
		if !row.cooked {
			if !row.tempCooked {
				usableNow++
			}
			continue
		}
		credits := complimentaryResetRemaining(row.complimentaryReset)
		if credits <= 0 {
			continue
		}
		// A usage-based seat cooked on its spend cap is not a candidate: the
		// credit resets rate limits, and the seat has none.
		if window, cooked := accounts.WeeklyCookedWindow(row.windows); cooked && accounts.IsSpendWindow(window) {
			spendCapped = append(spendCapped, displayUsageAccountName(row))
			continue
		}
		candidates = append(candidates, gtoResetCandidate{
			id:                row.email,
			name:              displayUsageAccountName(row),
			weeklyWaitSeconds: accounts.WeeklyResetWait(row.windows),
			creditsRemaining:  credits,
		})
	}
	slices.SortStableFunc(candidates, func(a, b gtoResetCandidate) int {
		return cmp.Or(cmp.Compare(b.weeklyWaitSeconds, a.weeklyWaitSeconds), cmp.Compare(a.id, b.id))
	})
	return usableNow, candidates, spendCapped
}

// gtoVerdict turns the best candidate's weekly wait into one line. It never blocks the reset.
func gtoVerdict(usableNow int, candidates []gtoResetCandidate) string {
	if len(candidates) == 0 {
		return "No weekly-cooked Codex account holds a reset credit that can un-cook it."
	}
	usable := ""
	if usableNow > 0 {
		usable = fmt.Sprintf(" %d Codex account(s) are still usable.", usableNow)
	}
	wait, percent := candidates[0].weeklyWaitSeconds, candidates[0].percent()
	switch {
	case wait <= 0:
		return "UNKNOWN VALUE: the best candidate reports no weekly reset time." + usable
	case wait < gtoResetLowValueWait:
		return fmt.Sprintf("LOW VALUE: the best candidate's weekly window resets on its own in %s; a credit buys %d%% of a window.%s", formatDuration(wait), percent, usable)
	case wait < gtoResetGoodWait:
		return fmt.Sprintf("FAIR VALUE: a credit buys %d%% of a window (weekly resets in %s).%s", percent, formatDuration(wait), usable)
	}
	return fmt.Sprintf("GOOD VALUE: a credit buys %d%% of a window (weekly resets in %s).%s", percent, formatDuration(wait), usable)
}

// resetGTO redeems the n accounts on which a credit is worth the most, after a line that says how much that is.
func (r srRunner) resetGTO(ctx context.Context, server srServerConfig, n int, dryRun bool) error {
	statuses, available, err := r.fetchServerUsageStatuses(ctx, server)
	if err != nil {
		return r.silentHere(server, err)
	}
	if !available {
		return fmt.Errorf("server %s does not expose usage-status; cannot compute --gto selection", server.Name)
	}
	usableNow, candidates, spendCapped := gtoResetCandidates(usageRowsFromServerUsageStatuses(statuses))
	for _, name := range spendCapped {
		fmt.Fprintf(r.out, "Skipped %s: cooked on its spend cap, which a rate-limit reset credit does not lift.\n", name)
	}
	fmt.Fprintln(r.out, gtoVerdict(usableNow, candidates))
	top := candidates[:min(n, len(candidates))]
	switch {
	case dryRun && len(top) > 0:
		fmt.Fprintf(r.out, "Top %d of %d reset candidate(s):\n", len(top), len(candidates))
		for i, c := range top {
			wait := "weekly reset time unknown"
			if c.weeklyWaitSeconds > 0 {
				wait = "weekly resets in " + formatDuration(c.weeklyWaitSeconds)
			}
			fmt.Fprintf(r.out, "  %d. %s: %s, credit buys %d%% of a window, %d credit(s) left\n", i+1, c.name, wait, c.percent(), c.creditsRemaining)
		}
		return nil
	case dryRun:
		return nil
	case len(top) == 0 && len(spendCapped) > 0:
		return fmt.Errorf("no cooked Codex account has a rate-limit reset credit available that can un-cook it (%d skipped: cooked on a spend cap)", len(spendCapped))
	case len(top) == 0:
		return errors.New("no cooked Codex account has a rate-limit reset credit available")
	}
	ids, names := make([]string, len(top)), make([]string, len(top))
	for i, c := range top {
		ids[i], names[i] = c.id, c.name
	}
	return r.resetEach(ctx, server, ids, names)
}

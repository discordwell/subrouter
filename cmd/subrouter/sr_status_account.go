package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/ledger"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/mattn/go-runewidth"
)

// The page of one account, `sr status <account>` or `sr <email>`: its row of
// the table, its saved resets, what was last decided about them, and what it
// spent. The owner, 2026-11-29: "I want to track, for each account, how many
// tokens of each type it's spending: how many refreshes, how many caches. I
// want to track the tokenomics by account and see if it makes sense because
// I'm on the subscription plan." Every figure is the holding daemon's (PATCHES
// §119).

// accountPlace is where an account is: this machine, or a box.
type accountPlace struct {
	// heading names a box, "" for this machine. warning is what stands between
	// the figures and the present.
	heading, warning string
	// pool is what the daemon calls it.
	pool string
	rows []srUsageRow
}

func (r srRunner) statusOne(ctx context.Context, selector string, asJSON bool) error {
	budget := r.startBudgetRead(ctx)
	r.detail = true
	places, unread, err := r.accountPlaces(ctx)
	if err != nil {
		return err
	}

	found, whole := findAccount(places, selector)
	count := 0
	for _, place := range found {
		count += len(place.rows)
	}
	if count == 0 {
		if len(unread) > 0 {
			return fmt.Errorf("no account found for %s, but not every box could be read (%s)", selector, strings.Join(unread, "; "))
		}
		return askedWrongly(fmt.Errorf("no account found for %s", selector))
	}
	for _, place := range found {
		budget.tell(place.pool, place.rows)
	}
	if asJSON {
		return r.oneAccountJSON(selector, found, count)
	}
	program := r.programOrSubrouter()
	for _, place := range found {
		if place.heading != "" {
			fmt.Fprintln(r.out, style(colorEnabled(r.out), ansiBold+ansiDim, place.heading))
		}
		if place.warning != "" {
			fmt.Fprintln(r.out, "  "+style(colorEnabled(r.out), ansiYellow, place.warning))
		}
		if !whole && count > 1 {
			displayUsageRows(r.out, program, place.rows, false)
			printRowNotes(r.out, program, place.rows)
			continue
		}
		for _, row := range place.rows {
			if usageProvider(row) == proxy.ProviderGoogle {
				displayUsageRows(r.out, program, []srUsageRow{row}, false)
				fmt.Fprintf(r.out, "It is the login of Google's own program, for %[1]s gemini, %[1]s agent gemini and %[1]s image. Chats of Claude Code and Codex don't go there.\n", program)
				continue
			}
			r.printAnswers(row)
			displayUsageRows(r.out, program, []srUsageRow{row}, false)
			printRowNotes(r.out, program, []srUsageRow{row})
			printAccountDetails(r.out, row)
		}
	}
	if !whole && count > 1 {
		fmt.Fprintf(r.out, "%d accounts match %s. The page of one: %s status <its whole name>\n", count, selector, program)
		return nil
	}
	return found[0].rows[0].answer()
}

// accountPlaces is every account that this machine's daemon knows, by machine, and what it could not read.
func (r srRunner) accountPlaces(ctx context.Context) (places []accountPlace, unread []string, err error) {
	boxes := r.startBoxReads(ctx)
	rows, notice, err := r.localRows(ctx)
	if err != nil {
		return nil, nil, err
	}
	<-boxes.done
	places = []accountPlace{{warning: notice, pool: localPool, rows: rows}}
	for _, box := range boxes.boxes {
		if !box.held {
			unread = append(unread, box.name+": "+box.reason)
			continue
		}
		place := accountPlace{heading: box.heading(), pool: box.name, rows: usageRowsFromServerUsageStatuses(box.statuses, box.name)}
		if !box.current {
			place.warning, _ = box.silence()
		}
		places = append(places, place)
	}
	if boxes.err != nil {
		unread = append(unread, "the boxes: "+boxes.err.Error())
	}
	return places, unread, nil
}

// oneAccountJSON is the account's entry of `sr status --json`, with its machine and all else that its page shows.
func (r srRunner) oneAccountJSON(selector string, found []accountPlace, count int) error {
	if count > 1 {
		var names []string
		for _, place := range found {
			for _, row := range place.rows {
				names = append(names, displayUsageAccountName(row))
			}
		}
		return askedWrongly(fmt.Errorf("%d accounts match %s: %s", count, selector, strings.Join(names, ", ")))
	}
	row := found[0].rows[0]
	account := srStatusAccountFromRow(row, time.Now())
	account.Resets, account.LastClaim, account.Tokenomics = row.resets, row.lastClaim, row.tokenomics
	if account.On = found[0].pool; account.On == localPool {
		account.On = "this machine"
	}
	encoder := json.NewEncoder(r.out)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(account); err != nil {
		return err
	}
	return row.answer()
}

// findAccount is every account that selector names in full, in any case, by the
// name on the page, its login or its ID; without one, every account whose name
// has it as a part. whole says which it was. Places without one are left out.
func findAccount(places []accountPlace, selector string) (found []accountPlace, whole bool) {
	selector = strings.ToLower(strings.TrimSpace(selector))
	pick := func(match func(name string) bool) []accountPlace {
		var out []accountPlace
		for _, place := range places {
			place.rows = slices.DeleteFunc(slices.Clone(place.rows), func(row srUsageRow) bool {
				names := []string{displayUsageAccountName(row), row.email, row.loginEmail, row.owner.Email}
				return !slices.ContainsFunc(names, func(name string) bool { return match(strings.ToLower(name)) })
			})
			if len(place.rows) > 0 {
				out = append(out, place)
			}
		}
		return out
	}
	if found = pick(func(name string) bool { return name == selector }); len(found) > 0 {
		return found, true
	}
	return pick(func(name string) bool { return strings.Contains(name, selector) }), false
}

func printAccountDetails(out io.Writer, row srUsageRow) {
	if row.owner.Email != "" {
		fmt.Fprintf(out, "Signed in as %s\n\n", row.owner.Email)
	}
	if len(row.resets) > 0 {
		fmt.Fprintln(out, style(colorEnabled(out), ansiBold+ansiDim, "Saved resets"))
		for _, reset := range row.resets {
			fmt.Fprintln(out, "  "+heldResetWords(reset))
		}
		fmt.Fprintln(out)
	}
	if last := row.lastClaim; last != nil {
		fmt.Fprintln(out, style(colorEnabled(out), ansiBold+ansiDim, "Last decision on a claim"))
		fmt.Fprintf(out, "  %s: %s, %s\n\n", last.At.Local().Format("2006-01-02 15:04"), strings.ReplaceAll(string(last.Verdict), "_", " "), last.Reason)
	}
	if row.tokenomics == nil {
		fmt.Fprintln(out, "Its daemon gives no token counts: it is from before them, its recorder is off, or it is too slow just now.")
		return
	}
	for _, table := range spendingTables(row.tokenomics) {
		table.print(out)
	}
	if unpriced := unpricedModels(row.tokenomics); len(unpriced) > 0 {
		fmt.Fprintf(out, "Counted without a cost, for want of a list price: %s\n", strings.Join(unpriced, ", "))
	}
}

// heldResetWords is one entry of the account's saved resets. A date that was
// not read is said so, and never reads as no expiry.
func heldResetWords(reset accounts.HeldReset) string {
	kind := map[accounts.ResetKind]string{
		accounts.ResetKindClaudeWeek:      "of the week",
		accounts.ResetKindClaudeFable:     "of the Fable limit",
		accounts.ResetKindCodexRateLimits: "of the Codex limits",
	}[reset.Kind]
	if kind == "" {
		kind = "of an unknown kind"
		if reset.RawType != "" {
			kind += " (" + reset.RawType + ")"
		}
	}
	expiry := map[accounts.ResetExpiry]string{
		accounts.ResetExpiryNotRead:   "its expiry was not read",
		accounts.ResetExpiryNoneGiven: "the provider gives no expiry",
	}[reset.Expiry]
	if at, ok := reset.Expires(); ok {
		expiry = "expires " + at.Local().Format("2006-01-02 15:04")
		if reset.Expiry == accounts.ResetExpiryLastGood {
			expiry += ", by an earlier reading"
		}
	} else if expiry == "" {
		expiry = "its expiry is not known"
	}
	return fmt.Sprintf("%d %s, %s", reset.Count, kind, expiry)
}

// savedReset is a line of the list of saved resets.
type savedReset struct {
	ends    time.Time // zero for one whose end nobody has said
	account string
	words   string
}

// savedResetsOf is what a row says of its account's saved resets, and whether one can be used. A daemon from before 2026-11-23 gives
// their number and no list.
func savedResetsOf(row srUsageRow) (saved []savedReset, usable bool) {
	for _, reset := range row.resets {
		ends, _ := reset.Expires()
		saved = append(saved, savedReset{ends: ends, words: heldResetWords(reset)})
	}
	info := row.complimentaryReset
	if info == nil {
		return saved, len(saved) > 0
	}
	refused := info.Eligible != nil && !*info.Eligible
	if left := complimentaryResetRemaining(info); len(saved) == 0 {
		if info.Remaining != nil {
			left = *info.Remaining
		}
		ends, dated := accounts.HeldReset{ExpiresAt: info.ExpiresAt}.Expires()
		switch {
		case left > 0 && dated:
			saved = []savedReset{{ends: ends, words: fmt.Sprintf("%d left, the first expires %s", left, ends.Local().Format("2006-01-02 15:04"))}}
		case left > 0:
			saved = []savedReset{{words: fmt.Sprintf("%d left, and its daemon does not say when they expire", left)}}
		case refused && info.Remaining == nil && info.IneligibleReason != "" && info.IneligibleReason != "no_grant":
			saved = []savedReset{{words: "not known how many"}}
		}
	}
	if refused {
		for i := range saved {
			saved[i].words += ", can't be used: the provider calls the account ineligible"
			if info.IneligibleReason != "" {
				saved[i].words += " (" + strings.ReplaceAll(info.IneligibleReason, "_", " ") + ")"
			}
		}
	}
	return saved, len(saved) > 0 && !refused
}

// savedResets lists every saved reset with its account, the first to end first. It uses none. server is the box that the
// command goes to, nil for this machine's daemon, which knows the accounts of the boxes too.
func (r srRunner) savedResets(ctx context.Context, server *srServerConfig) error {
	var places []accountPlace
	var unread []string
	if server == nil {
		var err error
		if places, unread, err = r.accountPlaces(ctx); err != nil {
			return err
		}
	} else {
		statuses, available, err := r.fetchServerUsageStatuses(ctx, *server)
		if err != nil {
			return err
		}
		if !available {
			return fmt.Errorf("server %s does not say how its accounts stand; update it", server.Name)
		}
		places = []accountPlace{{pool: server.Name, rows: usageRowsFromServerUsageStatuses(statuses, server.Name)}}
	}

	var held []savedReset
	var unknown []string
	width, anyUsable := 0, false
	for _, place := range places {
		on := ""
		switch {
		case len(places) == 1:
		case place.pool == localPool:
			on = " (this machine)"
		default:
			on = " (" + place.pool + ")"
		}
		if place.warning != "" {
			fmt.Fprintf(r.out, "%s%s\n", place.warning, on)
		}
		for _, row := range place.rows {
			account := displayUsageAccountName(row) + on
			info := row.complimentaryReset
			if row.authMode == accounts.AuthModeOAuth && (info == nil || !info.Known) &&
				(usageProvider(row) == accounts.ProviderClaude || usageProvider(row) == accounts.ProviderCodex) {
				unknown = append(unknown, account)
			}
			saved, usable := savedResetsOf(row)
			for _, reset := range saved {
				reset.account = account
				held = append(held, reset)
				width = max(width, runewidth.StringWidth(account))
			}
			anyUsable = anyUsable || usable
		}
	}
	slices.SortStableFunc(held, func(a, b savedReset) int {
		if a.ends.IsZero() != b.ends.IsZero() { // one without a date goes last
			return b.ends.Compare(a.ends)
		}
		return a.ends.Compare(b.ends)
	})
	switch {
	case len(held) == 0 && len(unknown)+len(unread) > 0:
		fmt.Fprintln(r.out, "No saved resets on the accounts that could be read.")
	case len(held) == 0:
		fmt.Fprintln(r.out, "No saved resets.")
	default:
		fmt.Fprintln(r.out, style(colorEnabled(r.out), ansiBold+ansiDim, "Saved resets, the first to end first"))
	}
	for _, reset := range held {
		fmt.Fprintf(r.out, "  %s  %s\n", pad(reset.account, width), reset.words)
	}
	if anyUsable {
		program := r.programOrSubrouter()
		fmt.Fprintf(r.out, "To use one: %s claude reset <account>, %s codex reset <account>\n", program, program)
	}
	if len(unknown) > 0 {
		fmt.Fprintf(r.out, "Not known, since their readings say nothing of saved resets: %s\n", strings.Join(unknown, ", "))
	}
	for _, box := range unread {
		fmt.Fprintf(r.out, "Not read: %s\n", box)
	}
	return nil
}

// spendingWindows are the windows of a daemon's token counts, as the page
// titles them.
var spendingWindows = []struct{ key, title string }{{"24h", "last 24h"}, {"7d", "last 7d"}}

// figureTable is a title, if any, over rows of figures. The first row heads the columns.
type figureTable struct {
	title string
	rows  [][]string // a label, then a cell for each column
}

// print writes the table with its labels on the left and every figure standing
// right, and leaves out a column with nothing in it.
func (t figureTable) print(out io.Writer) {
	var widths []int
	var filled []bool
	for i, row := range t.rows {
		if i == 0 {
			widths, filled = make([]int, len(row)), make([]bool, len(row))
		}
		for column, cell := range row {
			widths[column] = max(widths[column], runewidth.StringWidth(cell))
			filled[column] = filled[column] || i > 0 && cell != ""
		}
	}
	if t.title != "" {
		fmt.Fprintln(out, style(colorEnabled(out), ansiBold+ansiDim, t.title))
	}
	for _, row := range t.rows {
		line := "  " + pad(row[0], widths[0])
		for column := 1; column < len(row); column++ {
			if filled[column] {
				line += strings.Repeat(" ", 2+widths[column]-runewidth.StringWidth(row[column])) + row[column]
			}
		}
		fmt.Fprintln(out, strings.TrimRight(line, " "))
	}
	fmt.Fprintln(out)
}

// spendingTables are the account's tokens by kind with what they would cost at
// API list prices, its cache rebuilds by cause, and the rise of its meters.
func spendingTables(spent proxy.AccountTokenomics) []figureTable {
	row := func(label string, cells func(proxy.TokenomicsWindow) (string, string)) []string {
		out := []string{label}
		for _, window := range spendingWindows {
			block, ok := spent[window.key]
			if !ok {
				out = append(out, "", "")
				continue
			}
			first, second := cells(block)
			out = append(out, first, second)
		}
		return out
	}
	head := []string{""}
	for _, window := range spendingWindows {
		head = append(head, window.title, "")
	}

	kind := func(label string, tokens func(proxy.TokenomicsTokens) int64, cost func(ledger.USD) float64) []string {
		return row(label, func(block proxy.TokenomicsWindow) (string, string) {
			if block.APIUSD == nil || cost == nil {
				return tokenFigure(tokens(block.Tokens)), ""
			}
			return tokenFigure(tokens(block.Tokens)), listPrice(cost(*block.APIUSD))
		})
	}
	written := func(t proxy.TokenomicsTokens) int64 { return t.CacheWrite5m + t.CacheWrite1h + t.CacheWriteUnsplit }
	tokens := figureTable{title: "Tokens, and what they would cost at API list prices", rows: [][]string{head,
		kind("read from the cache", func(t proxy.TokenomicsTokens) int64 { return t.CacheRead }, func(u ledger.USD) float64 { return u.Read }),
		kind("written to the cache", written, func(u ledger.USD) float64 { return u.Write }),
		kind("  for an hour", func(t proxy.TokenomicsTokens) int64 { return t.CacheWrite1h }, nil),
		kind("  for five minutes", func(t proxy.TokenomicsTokens) int64 { return t.CacheWrite5m }, nil),
		kind("  for a time not said", func(t proxy.TokenomicsTokens) int64 { return t.CacheWriteUnsplit }, nil),
		kind("other input", func(t proxy.TokenomicsTokens) int64 { return t.UncachedInput }, func(u ledger.USD) float64 { return u.New }),
		kind("output", func(t proxy.TokenomicsTokens) int64 { return t.Output }, func(u ledger.USD) float64 { return u.Output }),
		kind("all", func(t proxy.TokenomicsTokens) int64 { return t.CacheRead + written(t) + t.UncachedInput + t.Output }, func(u ledger.USD) float64 { return u.Total }),
		row("turns", func(block proxy.TokenomicsWindow) (string, string) { return tokenFigure(block.Requests), "" }),
	}}
	tokens.rows = slices.DeleteFunc(tokens.rows, func(row []string) bool {
		return row[0] != "" && row[0] != "all" && row[0] != "turns" &&
			!slices.ContainsFunc(row[1:], func(cell string) bool { return cell != "" && cell != "0" && cell != "$0.00" })
	})

	rebuilds := figureTable{title: "Cache rebuilds: turns that wrote more to the cache than they read, and the tokens written", rows: [][]string{head}}
	for _, cause := range keysInOrder(spent, rebuildCauseOrder, func(block proxy.TokenomicsWindow) map[string]proxy.TokenomicsRebuild { return block.Rebuilds }) {
		words := rebuildCauseWords[cause]
		if words == "" {
			words = cause
		}
		rebuilds.rows = append(rebuilds.rows, row(words, func(block proxy.TokenomicsWindow) (string, string) {
			rebuild := block.Rebuilds[cause]
			return tokenFigure(rebuild.Requests), tokenFigure(rebuild.WriteTokens)
		}))
	}
	if len(rebuilds.rows) == 1 {
		rebuilds = figureTable{title: "Cache rebuilds: none"}
	}

	meters := []string{"week"}
	for _, family := range models.Families() {
		meters = append(meters, family.Word)
	}
	rise := figureTable{title: "How far its meters rose, in points of 100 (~ where under 90% of the time was read)", rows: [][]string{head}}
	for _, meter := range keysInOrder(spent, meters, func(block proxy.TokenomicsWindow) map[string]proxy.TokenomicsMeter { return block.Meters }) {
		rise.rows = append(rise.rows, row(meterWords(meter), func(block proxy.TokenomicsWindow) (string, string) {
			reading, ok := block.Meters[meter]
			if !ok {
				return "-", ""
			}
			return risePoints(reading), ""
		}))
	}
	if len(rise.rows) == 1 {
		rise = figureTable{title: "How far its meters rose: not known, its daemon keeps no history of them"}
	}
	return []figureTable{tokens, rebuilds, rise}
}

// rebuildCauseWords says each cause as the daemon names it, in the order of its
// table (tokenUsageRebuildCauses).
var rebuildCauseWords = map[string]string{
	"untracked":    "a turn that names no chat",
	"first":        "the chat's first turn here",
	"switch":       "subrouter moved the chat to this account",
	"substitution": "subrouter served another model",
	"model":        "the client asked for another model",
	"expired":      "the chat was idle until the cache ran out",
	"other":        "the prompt's start changed, or the cache was dropped",
}

var rebuildCauseOrder = []string{"untracked", "first", "switch", "substitution", "model", "expired", "other"}

// keysInOrder is every key that some window has: the known ones in their order,
// then one that this build does not know.
func keysInOrder[V any](spent proxy.AccountTokenomics, known []string, of func(proxy.TokenomicsWindow) map[string]V) []string {
	seen := map[string]bool{}
	for _, block := range spent {
		for key := range of(block) {
			seen[key] = true
		}
	}
	keys := slices.DeleteFunc(slices.Clone(known), func(key string) bool { return !seen[key] })
	for _, key := range keys {
		delete(seen, key)
	}
	return append(keys, slices.Sorted(maps.Keys(seen))...)
}

func meterWords(meter string) string {
	if meter == "week" {
		return "the week"
	}
	if family, known := models.Of("claude-" + meter); known {
		meter = family.Title
	}
	return strings.TrimPrefix(meter, "week:") + "'s week"
}

func risePoints(meter proxy.TokenomicsMeter) string {
	points := meter.Rise * 100
	text := fmt.Sprintf("%.0f", points)
	if points < 9.95 {
		text = fmt.Sprintf("%.1f", points)
	}
	if meter.Covered < 0.9 {
		text += "~"
	}
	return text
}

func unpricedModels(spent proxy.AccountTokenomics) []string {
	var models []string
	for _, block := range spent {
		for _, model := range block.UnpricedModels {
			if !slices.Contains(models, model) {
				models = append(models, model)
			}
		}
	}
	slices.Sort(models)
	return models
}

// tokenFigure is a count to three figures: 950, 19.4K, 3.48B.
func tokenFigure(n int64) string {
	for _, unit := range []struct {
		letter string
		size   float64
	}{{"B", 1e9}, {"M", 1e6}, {"K", 1e3}} {
		if value := float64(n) / unit.size; value >= 0.9995 {
			decimals := max(0, 2-int(math.Floor(math.Log10(value*1.0005))))
			return fmt.Sprintf("%.*f%s", decimals, value, unit.letter)
		}
	}
	return fmt.Sprint(n)
}

// listPrice is dollars with cents below a hundred: $5.60, $4,296.
func listPrice(usd float64) string {
	if usd < 100 {
		return fmt.Sprintf("$%.2f", usd)
	}
	digits := fmt.Sprintf("%.0f", usd)
	for at := len(digits) - 3; at > 0; at -= 3 {
		digits = digits[:at] + "," + digits[at:]
	}
	return "$" + digits
}

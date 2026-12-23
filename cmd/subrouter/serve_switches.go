package main

import (
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
)

// envTrue reports whether an environment variable is set to a truthy value
// ("1", "true", "yes", "on", case-insensitive).
func envTrue(name string) bool {
	return truthy(os.Getenv(name))
}

// truthy is envTrue's reading of a value, for an installer checking an
// environment it is about to write rather than the one it runs in.
func truthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// endgameMeasuredInputsEnabled reads SUBROUTER_ENDGAME_MEASURED_INPUTS, the
// kill switch of PATCHES §55: a draining account's session cap, its 5h clamp
// and its 5% floor read the measured meters rather than this daemon's
// per-request debit. Unset means on, and 0/false/no/off turns it off. An
// unrecognized value is an error rather than a silent guess, like
// SUBROUTER_CODEX_OVERLOAD_FAILOVER.
func endgameMeasuredInputsEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_ENDGAME_MEASURED_INPUTS")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_ENDGAME_MEASURED_INPUTS=%q: want 1 (the default) or 0", raw)
}

// resetHoldPriorityEnabled reads SUBROUTER_RESET_HOLD_PRIORITY, the kill
// switch of PATCHES §56: an account holding an unclaimed saved reset ranks at
// 2x its pace and drains early below a quarter of its week, and this daemon
// publishes its holds to peers. Off governs only this daemon -- what it
// decides for its own accounts, what it publishes, and the peer holds it
// ranks on -- never a peer's own burndown verdict. Read like
// SUBROUTER_ENDGAME_MEASURED_INPUTS: unset means on, 0/false/no/off turns it
// off, anything else is an error.
func resetHoldPriorityEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_RESET_HOLD_PRIORITY")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_RESET_HOLD_PRIORITY=%q: want 1 (the default) or 0", raw)
}

// budgetRoutingEnabled reads SUBROUTER_BUDGET_ROUTING (PATCHES §146.3): new
// sessions are ranked on what each account's budget would lose, and 0 ranks
// them by the rules before it. The switch goes when those rules do. A value it
// does not recognize is an error.
func budgetRoutingEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_BUDGET_ROUTING")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_BUDGET_ROUTING=%q: want 1 (the default) or 0", raw)
}

// releaseReserveFinalDayEnabled reads SUBROUTER_RELEASE_RESERVE_FINAL_DAY, the
// kill switch of PATCHES §60: an owner's holdout (SUBROUTER_RESERVED_ACCOUNTS)
// is lifted in the last day before the account's weekly roll. Read like
// SUBROUTER_ENDGAME_MEASURED_INPUTS: unset means on, 0/false/no/off keeps the
// holdout through the roll, anything else is an error.
func releaseReserveFinalDayEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_RELEASE_RESERVE_FINAL_DAY")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_RELEASE_RESERVE_FINAL_DAY=%q: want 1 (the default) or 0", raw)
}

// fableReservationEnabled reads SUBROUTER_FABLE_RESERVATION, the switch of
// PATCHES §57: with it on, a non-Fable Claude pool's weekly headroom is less a
// reservation for the account's unspent Fable meter. Unlike §55's and §56's
// switches the default is OFF (the owner, 2026-10-15: "for now it's all about
// the opus"): unset or 0/false/no/off is off, 1/true/yes/on turns it on, and
// anything else is an error.
func fableReservationEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_FABLE_RESERVATION")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false", "no", "off":
		return false, nil
	case "1", "true", "yes", "on":
		return true, nil
	}
	return false, fmt.Errorf("SUBROUTER_FABLE_RESERVATION=%q: want 0 (the default) or 1", raw)
}

// fableSpentPreferenceEnabled reads SUBROUTER_FABLE_SPENT_PREFERENCE, the kill
// switch of PATCHES §65: an Opus or Sonnet turn ranks an account at up to 2x
// its weekly pace as its own Fable meter fills. Off governs only this daemon's
// ranking -- of its own accounts and of peers' -- never what it publishes: the
// meter is still published as normalized.fable_week_spent. Read like
// SUBROUTER_RESET_HOLD_PRIORITY: unset means on, 0/false/no/off turns it off,
// anything else is an error.
func fableSpentPreferenceEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_FABLE_SPENT_PREFERENCE")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_FABLE_SPENT_PREFERENCE=%q: want 1 (the default) or 0", raw)
}

// startUnstartedWeekEnabled reads SUBROUTER_START_UNSTARTED_WEEK, the kill
// switch of PATCHES §86: an account whose weekly window has not started takes
// the next new session first, once. Off governs only this daemon's ranking,
// never what it reads and reports. Read like SUBROUTER_FABLE_SPENT_PREFERENCE:
// unset means on, 0/false/no/off turns it off, anything else is an error.
func startUnstartedWeekEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_START_UNSTARTED_WEEK")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_START_UNSTARTED_WEEK=%q: want 1 (the default) or 0", raw)
}

// releaseOnModelChangeEnabled reads SUBROUTER_RELEASE_ON_MODEL_CHANGE, the
// kill switch of PATCHES §114: a main-thread turn on another pool model than
// its session's main model is placed as a cold session. Off, the main model is
// still recorded. Read like SUBROUTER_START_UNSTARTED_WEEK: unset means on,
// 0/false/no/off turns it off, anything else is an error.
func releaseOnModelChangeEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_RELEASE_ON_MODEL_CHANGE")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_RELEASE_ON_MODEL_CHANGE=%q: want 1 (the default) or 0", raw)
}

// selfStartWeekEnabled reads SUBROUTER_SELF_START_WEEK, the kill switch of
// PATCHES §90: the daemon sends one tiny Codex turn itself on each of its own
// accounts whose weekly window has not started. Independent of
// SUBROUTER_START_UNSTARTED_WEEK, and read like it: unset means on,
// 0/false/no/off turns it off, anything else is an error.
func selfStartWeekEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_SELF_START_WEEK")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_SELF_START_WEEK=%q: want 1 (the default) or 0", raw)
}

// readCodexResetExpiryEnabled reads SUBROUTER_READ_CODEX_RESET_EXPIRY, the
// kill switch of PATCHES §91.1's reader: the daemon reads each of its own
// Codex accounts' reset credit list for the credits' expiry dates. Off, every
// Codex credit is shown with its expiry not read. Read like
// SUBROUTER_SELF_START_WEEK: unset means on, 0/false/no/off turns it off,
// anything else is an error.
func readCodexResetExpiryEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_READ_CODEX_RESET_EXPIRY")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_READ_CODEX_RESET_EXPIRY=%q: want 1 (the default) or 0", raw)
}

// usageHistoryEnabled reads SUBROUTER_USAGE_HISTORY, the switch of §92.1's
// series of meter readings and claim records: on unless set to 0, and any
// value it cannot read stops serve.
func usageHistoryEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_USAGE_HISTORY")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_USAGE_HISTORY=%q: want 1 (the default) or 0", raw)
}

// serveUsageHistory is §92.1's history in stateDir, nil when it is off.
func serveUsageHistory(on bool, stateDir string, logger *slog.Logger) *proxy.UsageHistory {
	if !on {
		return nil
	}
	return proxy.NewUsageHistory(filepath.Join(stateDir, proxy.UsageHistoryFile), logger)
}

// autoResetMode reads SUBROUTER_AUTO_RESET (PATCHES §93): 0 is off, shadow
// (and unset) decides and logs what a claim would be and claims nothing, 1
// claims. Anything else is an error, so a typo never picks a side.
func autoResetMode() (proxy.AutoResetMode, error) {
	raw := os.Getenv("SUBROUTER_AUTO_RESET")
	switch strings.TrimSpace(raw) {
	case "", "shadow":
		return proxy.AutoResetShadow, nil
	case "0":
		return proxy.AutoResetOff, nil
	case "1":
		return proxy.AutoResetReal, nil
	}
	return proxy.AutoResetOff, fmt.Errorf("SUBROUTER_AUTO_RESET=%q: want shadow (the default), 0 or 1", raw)
}

// autoResetNearEmptyEnabled reads SUBROUTER_AUTO_RESET_NEAR_EMPTY.
// Ruling 2026-11-23: an automatic claim waits until the account has under 1%
// left on the meter its reset gives back; the owner keeps this condition on
// until they turn it off. Unset or 1 is on, 0 is off, anything else is an
// error.
func autoResetNearEmptyEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_AUTO_RESET_NEAR_EMPTY")
	switch strings.TrimSpace(raw) {
	case "", "1":
		return true, nil
	case "0":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_AUTO_RESET_NEAR_EMPTY=%q: want 1 (the default) or 0", raw)
}

// autoResetWorthEnabled reads SUBROUTER_AUTO_RESET_WORTH (PATCHES §94.2):
// unset or 1, an automatic claim is made only when it is worth making; 0
// goes back to §93.1's rule. Anything else is an error.
func autoResetWorthEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_AUTO_RESET_WORTH")
	switch strings.TrimSpace(raw) {
	case "", "1":
		return true, nil
	case "0":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_AUTO_RESET_WORTH=%q: want 1 (the default) or 0", raw)
}

// resetLoadingEnabled reads SUBROUTER_RESET_LOADING (PATCHES §95.1): unset
// or 1, the daemon chooses the accounts to run to their limit for their saved
// resets, in shadow or real mode; 0, it chooses none and ignores a peer's
// choice. Anything else is an error.
func resetLoadingEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_RESET_LOADING")
	switch strings.TrimSpace(raw) {
	case "", "1":
		return true, nil
	case "0":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_RESET_LOADING=%q: want 1 (the default) or 0", raw)
}

// fableChoices reads SUBROUTER_FABLE_CHOICES (PATCHES §112): at most how many
// of its accounts the daemon chooses for their Fable meter outside the expiry
// window, 0 to 64, 1 when unset; 0 chooses none there. Anything else is an
// error.
func fableChoices() (int, error) {
	raw := os.Getenv("SUBROUTER_FABLE_CHOICES")
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return proxy.DefaultFableChoices, nil
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 0 || n > 64 {
		return 0, fmt.Errorf("SUBROUTER_FABLE_CHOICES=%q: want accounts from 0 to 64 (default %d)", raw, proxy.DefaultFableChoices)
	}
	return n, nil
}

// autoResetFoldWarnings names each older path that redeems Codex credits by
// itself and that SUBROUTER_AUTO_RESET=1 turns off: the failover redeem
// (SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET) and the background spender in its
// spending mode, which then only advises. The proxy turns them off; serve
// says so at startup, one Warn each (PATCHES §94.2).
func autoResetFoldWarnings(mode proxy.AutoResetMode, failoverRedeem bool, spender proxy.ResetCreditAutospend) []string {
	if mode != proxy.AutoResetReal {
		return nil
	}
	var warnings []string
	if failoverRedeem {
		warnings = append(warnings, "SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET is set and SUBROUTER_AUTO_RESET=1: the failover redeem is off, automatic resets now decide every Codex claim")
	}
	if spender == proxy.ResetCreditAutospendSpend {
		warnings = append(warnings, "--reset-credit-autospend=spend and SUBROUTER_AUTO_RESET=1: the background spender redeems nothing and only advises, as with warn; automatic resets now decide every Codex claim")
	}
	return warnings
}

// pacedAllowanceEnabled reads SUBROUTER_PACED_ALLOWANCE (PATCHES §72). 0 keeps
// a burndown account at the taper of at most four sessions and gives every
// account four refugees. It does not reopen a closed admission queue: that is
// the owner's separate ruling, switched off by closed_queue 0 in
// admission.json.
func pacedAllowanceEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_PACED_ALLOWANCE")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_PACED_ALLOWANCE=%q: want 1 (the default) or 0", raw)
}

func paceWasteThreshold() (float64, error) {
	raw := os.Getenv("SUBROUTER_PACE_WASTE_THRESHOLD")
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultPaceWastePoints / 100, nil
	}
	points, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(points) || points < 0 || points > 100 {
		return 0, fmt.Errorf("SUBROUTER_PACE_WASTE_THRESHOLD=%q: want points of the week from 0 to 100 (default %g)", raw, defaultPaceWastePoints)
	}
	return points / 100, nil
}

const defaultPaceWastePoints = 5.0

// pacedSessionCeiling reads SUBROUTER_PACED_SESSION_CEILING (PATCHES §72):
// the most live sessions a paced allowance grants one account across all its
// models, 1 to 64, 20 when unset.
func pacedSessionCeiling() (int, error) {
	raw := os.Getenv("SUBROUTER_PACED_SESSION_CEILING")
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return selectacct.DefaultPacedSessionCeiling, nil
	}
	sessions, err := strconv.Atoi(trimmed)
	if err != nil || sessions < 1 || sessions > 64 {
		return 0, fmt.Errorf("SUBROUTER_PACED_SESSION_CEILING=%q: want sessions from 1 to 64 (default %d)", raw, selectacct.DefaultPacedSessionCeiling)
	}
	return sessions, nil
}

// earlyDrainEnabled reads SUBROUTER_EARLY_DRAIN (PATCHES §110): unset or 1,
// an account whose own burn would leave budget unspent at its roll joins the
// drain within SUBROUTER_EARLY_DRAIN_HOURS of it; 0, only the 24h roll window
// and a reset holder's early burndown drain. Anything else is an error.
func earlyDrainEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_EARLY_DRAIN")
	switch strings.TrimSpace(raw) {
	case "", "1":
		return true, nil
	case "0":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_EARLY_DRAIN=%q: want 1 (the default) or 0", raw)
}

// earlyDrainHours reads SUBROUTER_EARLY_DRAIN_HOURS (PATCHES §110): how many
// hours before its roll an account projected to waste budget joins the drain,
// whole hours from 25 to 168 (a week), 72 when unset. 24 or less is refused:
// the 24h roll window drains every account already, so the early drain would
// have no hours to act in. SUBROUTER_EARLY_DRAIN=0 turns it off.
func earlyDrainHours() (int, error) {
	raw := os.Getenv("SUBROUTER_EARLY_DRAIN_HOURS")
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return selectacct.DefaultEarlyDrainHours, nil
	}
	hours, err := strconv.Atoi(trimmed)
	if err != nil || hours < 25 || hours > 168 {
		return 0, fmt.Errorf("SUBROUTER_EARLY_DRAIN_HOURS=%q: want whole hours from 25 to 168 (default %d); 24 or less leaves the early drain no hours before the 24h roll window, and SUBROUTER_EARLY_DRAIN=0 turns it off",
			raw, selectacct.DefaultEarlyDrainHours)
	}
	return hours, nil
}

const paceSampleInterval = 30 * time.Second

// selfStartScanInterval is how often the daemon looks for an unstarted Codex
// week to start (PATCHES §90): a reading arrives about every two minutes, so
// a pass this often sends within seconds of the one that says unstarted.
const selfStartScanInterval = 10 * time.Second

// codexResetExpiryScanInterval is how often the daemon looks for a Codex
// account whose reset credit list is due a read (PATCHES §91.1). The pass
// reads the last sweep's counts, so a changed count is read within seconds.
const codexResetExpiryScanInterval = 10 * time.Second

// autoResetScanInterval is how often the daemon looks at its newest usage
// readings for the reading moment of an automatic claim (PATCHES §93.1), and for
// a reset about to expire, of which it claims one a pass (§142).
const autoResetScanInterval = 10 * time.Second

// claimFollowUpScanInterval is how often the daemon looks for an account whose
// saved resets a landed claim left unread and the provider now lets it read
// (PATCHES §102.2).
const claimFollowUpScanInterval = 10 * time.Second

// defaultAccountReserve is the weekly holdout applied to an account named in
// SUBROUTER_RESERVED_ACCOUNTS without its own fraction. Small on purpose: it
// only has to be enough to ask the pool why it is empty.
const defaultAccountReserve = 0.05

// accountReserves parses SUBROUTER_RESERVED_ACCOUNTS: a comma-separated list of
// account IDs, each optionally "id=fraction" to override defaultAccountReserve.
//
//	SUBROUTER_RESERVED_ACCOUNTS="main,owner@example.com"
//	SUBROUTER_RESERVED_ACCOUNTS="main=0.10,owner@example.com"
//
// Per-account rather than a single global name because the reserve is personal:
// each operator holds back their own account, and a daemon shared between
// people carries one entry each.
//
// FAILS OPEN, and that is not a style choice. This first refused to start on a
// malformed entry, which made a typo here produce ConnectionRefused --
// indistinguishable from the dead daemon the reserve exists to keep you out
// of, and unfixable without the tooling that just died with it. A daemon that
// is up with one holdout missing is strictly recoverable; a daemon that will
// not boot because of a comma is the failure mode itself. Bad entries are
// dropped and returned as problems for the caller to log loudly, so the
// degradation is noisy rather than silent.
func accountReserves(raw string) (map[string]float64, []string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	reserves := map[string]float64{}
	var problems []string
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, fraction := entry, defaultAccountReserve
		if name, value, ok := strings.Cut(entry, "="); ok {
			id = strings.TrimSpace(name)
			parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				problems = append(problems, fmt.Sprintf("entry %q: %v; no holdout applied to it", entry, err))
				continue
			}
			fraction = parsed
		}
		if id == "" {
			problems = append(problems, fmt.Sprintf("entry %q has no account id; ignored", entry))
			continue
		}
		// A reserve at or above 1 would hold back the entire account, which is
		// removing it from the pool by a confusing route rather than reserving
		// anything.
		if fraction <= 0 || fraction >= 1 {
			problems = append(problems, fmt.Sprintf("entry %q: reserve must be between 0 and 1, got %v; no holdout applied to it", entry, fraction))
			continue
		}
		reserves[id] = fraction
	}
	return reserves, problems
}

// pinOnlyAccounts parses SUBROUTER_PIN_ONLY_ACCOUNTS (PATCHES §98): a
// comma-separated list of the account IDs this daemon holds that take pinned
// sessions only. Unset or empty lists none, and nothing changes.
//
// 2026-11-23 owner: an account listed here takes pinned sessions only (the meter test).
func pinOnlyAccounts(raw string) []string {
	var ids []string
	for _, entry := range strings.Split(raw, ",") {
		if id := strings.TrimSpace(entry); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// setSwitches reads each switch and sets it for the whole process.
func (w *worker) setSwitches() (err error) {
	// PATCHES §55, set once for the process before any scheduler exists.
	measuredInputs, err := endgameMeasuredInputsEnabled()
	if err != nil {
		return err
	}
	selectacct.SetEndgameMeasuredInputs(measuredInputs)
	if !measuredInputs {
		slog.Info("endgame measured inputs disabled by SUBROUTER_ENDGAME_MEASURED_INPUTS; a draining account's session cap and 5h floor read this daemon's per-request debit",
			"reenable", "unset SUBROUTER_ENDGAME_MEASURED_INPUTS and restart")
	}
	// PATCHES §56, the same way.
	resetHoldPriority, err := resetHoldPriorityEnabled()
	if err != nil {
		return err
	}
	selectacct.SetResetHoldPriority(resetHoldPriority)
	if !resetHoldPriority {
		slog.Info("reset hold priority disabled by SUBROUTER_RESET_HOLD_PRIORITY; accounts holding an unclaimed saved reset rank at 1x, never drain early, and no hold is published to peers",
			"reenable", "unset SUBROUTER_RESET_HOLD_PRIORITY and restart")
	}
	// PATCHES §60, the same way.
	releaseReserveFinalDay, err := releaseReserveFinalDayEnabled()
	if err != nil {
		return err
	}
	selectacct.SetReleaseReserveFinalDay(releaseReserveFinalDay)
	if !releaseReserveFinalDay {
		slog.Info("final-day reserve release disabled by SUBROUTER_RELEASE_RESERVE_FINAL_DAY; a reserved account keeps its holdout through its weekly roll",
			"reenable", "unset SUBROUTER_RELEASE_RESERVE_FINAL_DAY and restart")
	}
	// PATCHES §57, the same way, except that its default is off: logged only
	// when it is on.
	fableReservation, err := fableReservationEnabled()
	if err != nil {
		return err
	}
	selectacct.SetFableReservation(fableReservation)
	if fableReservation {
		slog.Info("fable reservation enabled by SUBROUTER_FABLE_RESERVATION; a Claude account's non-Fable weekly headroom is less half its unspent Fable meter",
			"disable", "unset SUBROUTER_FABLE_RESERVATION and restart")
	}
	// PATCHES §65, the same way as §56.
	fableSpentPreference, err := fableSpentPreferenceEnabled()
	if err != nil {
		return err
	}
	selectacct.SetFableSpentPreference(fableSpentPreference)
	if !fableSpentPreference {
		slog.Info("fable spent preference disabled by SUBROUTER_FABLE_SPENT_PREFERENCE; Opus and Sonnet turns rank every account on its weekly pace alone, and the Fable meter is still published to peers",
			"reenable", "unset SUBROUTER_FABLE_SPENT_PREFERENCE and restart")
	}
	// PATCHES §86, the same way as §65.
	startUnstartedWeek, err := startUnstartedWeekEnabled()
	if err != nil {
		return err
	}
	selectacct.SetStartUnstartedWeek(startUnstartedWeek)
	if !startUnstartedWeek {
		slog.Info("unstarted week priority disabled by SUBROUTER_START_UNSTARTED_WEEK; an account whose weekly window has not started ranks on its weekly pace like any other",
			"reenable", "unset SUBROUTER_START_UNSTARTED_WEEK and restart")
	}
	// PATCHES §114, the same way as §86.
	releaseOnModelChange, err := releaseOnModelChangeEnabled()
	if err != nil {
		return err
	}
	proxy.SetReleaseOnModelChange(releaseOnModelChange)
	if !releaseOnModelChange {
		slog.Info("release on main model change disabled by SUBROUTER_RELEASE_ON_MODEL_CHANGE; a session keeps its account when its main model changes, and the main model is still recorded",
			"reenable", "unset SUBROUTER_RELEASE_ON_MODEL_CHANGE and restart")
	}
	// PATCHES §90, the same way as §86. SUBROUTER_SELF_START_MODEL names the
	// turn's model; unset, it is proxy.SelfStartDefaultModel.
	selfStartWeek, err := selfStartWeekEnabled()
	if err != nil {
		return err
	}
	proxy.SetSelfStartWeek(selfStartWeek, os.Getenv("SUBROUTER_SELF_START_MODEL"))
	if !selfStartWeek {
		slog.Info("self-start of unstarted weeks disabled by SUBROUTER_SELF_START_WEEK; an account whose weekly window has not started waits for a session to start it",
			"reenable", "unset SUBROUTER_SELF_START_WEEK and restart")
	}
	// PATCHES §115, the same way as §90.
	subagentOwnPlacement, err := subagentOwnPlacementEnabled()
	if err != nil {
		return err
	}
	proxy.SetSubagentOwnPlacement(subagentOwnPlacement)
	if !subagentOwnPlacement {
		slog.Info("subagent own placement disabled by SUBROUTER_SUBAGENT_OWN_PLACEMENT; every subagent turn is served on its session's account, as before PATCHES 115",
			"reenable", "unset SUBROUTER_SUBAGENT_OWN_PLACEMENT and restart")
	}
	// PATCHES §117, the same way as §115.
	placementLiveAtChoice, err := placementLiveAtChoiceEnabled()
	if err != nil {
		return err
	}
	proxy.SetPlacementLiveAtChoice(placementLiveAtChoice)
	if !placementLiveAtChoice {
		slog.Info("placement live at choice disabled by SUBROUTER_PLACEMENT_LIVE_AT_CHOICE; a new placement counts as live on its account only once its request is under way, as before PATCHES 117",
			"reenable", "unset SUBROUTER_PLACEMENT_LIVE_AT_CHOICE and restart")
	}
	// PATCHES §118, the same way as §115.
	fableWeekHold, err := fableWeekHoldEnabled()
	if err != nil {
		return err
	}
	selectacct.SetFableWeekHold(fableWeekHold)
	if !fableWeekHold {
		slog.Info("fable week hold disabled by SUBROUTER_FABLE_WEEK_HOLD; Opus and Sonnet turns rank every account as before PATCHES 118, and no account here is published as held for Fable",
			"reenable", "unset SUBROUTER_FABLE_WEEK_HOLD and restart")
	}
	budgetRouting, err := budgetRoutingEnabled()
	if err != nil {
		return err
	}
	proxy.SetBudgetRouting(budgetRouting)
	if !budgetRouting {
		slog.Info("ranking on budget disabled by SUBROUTER_BUDGET_ROUTING; new sessions are placed by the rules before PATCHES 146",
			"reenable", "unset SUBROUTER_BUDGET_ROUTING and restart")
	}
	// PATCHES §91.1, the same way as §90.
	readCodexResetExpiry, err := readCodexResetExpiryEnabled()
	if err != nil {
		return err
	}
	proxy.SetReadCodexResetExpiry(readCodexResetExpiry)
	if !readCodexResetExpiry {
		slog.Info("codex reset credit expiry reads disabled by SUBROUTER_READ_CODEX_RESET_EXPIRY; usage-status shows each Codex credit with its expiry not read",
			"reenable", "unset SUBROUTER_READ_CODEX_RESET_EXPIRY and restart")
	}
	// PATCHES §92.1, read with the other switches so a value it cannot read
	// stops serve before anything starts.
	w.usageHistoryOn, err = usageHistoryEnabled()
	if err != nil {
		return err
	}
	if !w.usageHistoryOn {
		slog.Info("usage history disabled by SUBROUTER_USAGE_HISTORY; no meter reading or reset claim is recorded",
			"reenable", "unset SUBROUTER_USAGE_HISTORY and restart")
	}
	// PATCHES §93.1, refused like §86's switch on a value it cannot read.
	autoReset, err := autoResetMode()
	if err != nil {
		return err
	}
	autoResetNearEmpty, err := autoResetNearEmptyEnabled()
	if err != nil {
		return err
	}
	autoResetWorth, err := autoResetWorthEnabled()
	if err != nil {
		return err
	}
	resetLoading, err := resetLoadingEnabled()
	if err != nil {
		return err
	}
	choices, err := fableChoices()
	if err != nil {
		return err
	}
	proxy.SetAutoReset(autoReset, autoResetNearEmpty)
	proxy.SetAutoResetWorth(autoResetWorth)
	proxy.SetResetLoading(resetLoading)
	proxy.SetFableChoices(choices)
	if !resetLoading {
		slog.Warn("SUBROUTER_RESET_LOADING=0: this daemon chooses no account to run to its limit for a saved reset, and ignores a peer's choice",
			"reenable", "unset SUBROUTER_RESET_LOADING and restart")
	}
	if choices != proxy.DefaultFableChoices {
		slog.Info("accounts chosen for their Fable meter outside the expiry window set by SUBROUTER_FABLE_CHOICES",
			"accounts", choices, "default", proxy.DefaultFableChoices)
	}
	// §94.2: in real mode only automatic resets spend Codex credits.
	for _, warning := range autoResetFoldWarnings(autoReset, envTrue("SUBROUTER_CODEX_AUTO_RATE_LIMIT_RESET"), w.resetCreditAutospend) {
		slog.Warn(warning)
	}
	if !autoResetWorth {
		slog.Warn("SUBROUTER_AUTO_RESET_WORTH=0: an automatic claim follows §93's rule alone, at the limit with demand, whatever the pool's burn",
			"reenable", "unset SUBROUTER_AUTO_RESET_WORTH and restart")
	}
	switch {
	case autoReset == proxy.AutoResetOff:
		slog.Info("automatic resets disabled by SUBROUTER_AUTO_RESET=0; nothing decides or logs a claim",
			"reenable", "unset SUBROUTER_AUTO_RESET and restart")
	case autoReset == proxy.AutoResetReal:
		slog.Warn("SUBROUTER_AUTO_RESET=1: this daemon claims its accounts' saved resets by itself, when an account runs out or a reset is about to expire",
			"shadow", "unset SUBROUTER_AUTO_RESET and restart")
	}
	if !autoResetNearEmpty {
		slog.Warn("the under-1-percent condition on automatic claims is off (SUBROUTER_AUTO_RESET_NEAR_EMPTY=0)",
			"reenable", "unset SUBROUTER_AUTO_RESET_NEAR_EMPTY and restart")
	}
	pacedAllowance, err := pacedAllowanceEnabled()
	if err != nil {
		return err
	}
	selectacct.SetPacedAllowance(pacedAllowance)
	if !pacedAllowance {
		slog.Info("paced allowance disabled by SUBROUTER_PACED_ALLOWANCE; a burndown account keeps the taper of at most four sessions and every account takes four refugees, except an account with a closed admission queue, which takes none",
			"reenable", "unset SUBROUTER_PACED_ALLOWANCE and restart",
			"closed_queue_off", "set closed_queue to 0 in admission.json to stop closing queues; it applies within seconds, with no restart")
	}
	wasteThreshold, err := paceWasteThreshold()
	if err != nil {
		return err
	}
	selectacct.SetPaceWasteThreshold(wasteThreshold)
	if wasteThreshold != defaultPaceWastePoints/100 {
		slog.Info("pace waste threshold set by SUBROUTER_PACE_WASTE_THRESHOLD", "points", wasteThreshold*100)
	}
	ceiling, err := pacedSessionCeiling()
	if err != nil {
		return err
	}
	selectacct.SetPacedSessionCeiling(ceiling)
	if ceiling != selectacct.DefaultPacedSessionCeiling {
		slog.Info("paced session ceiling per account set by SUBROUTER_PACED_SESSION_CEILING", "sessions", ceiling, "default", selectacct.DefaultPacedSessionCeiling)
	}
	earlyDrain, err := earlyDrainEnabled()
	if err != nil {
		return err
	}
	drainHours, err := earlyDrainHours()
	if err != nil {
		return err
	}
	selectacct.SetEarlyDrain(earlyDrain)
	selectacct.SetEarlyDrainHours(drainHours)
	switch {
	case !earlyDrain:
		slog.Info("early drain disabled by SUBROUTER_EARLY_DRAIN; an account projected to waste budget drains only inside its 24h roll window",
			"reenable", "unset SUBROUTER_EARLY_DRAIN and restart")
	case drainHours != selectacct.DefaultEarlyDrainHours:
		slog.Info("early drain horizon set by SUBROUTER_EARLY_DRAIN_HOURS", "hours", drainHours, "default", selectacct.DefaultEarlyDrainHours)
	}
	return nil
}

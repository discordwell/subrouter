package main

import (
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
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

// selfStartWeekEnabled reads SUBROUTER_SELF_START_WEEK, the kill switch of
// PATCHES §90: the daemon sends one tiny Codex turn itself on each of its own
// accounts whose weekly window has not started. Unset means on,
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

// setRules sets what the packages below keep for the whole process. Two of them are settings. The others were switches that
// nobody turned, and they go with the rules they belong to.
func (w *worker) setRules() error {
	proxy.SetBudgetRouting(true)
	proxy.SetResetLoading(true)
	proxy.SetAutoResetWorth(true)
	selfStartWeek, err := selfStartWeekEnabled()
	if err != nil {
		return err
	}
	proxy.SetSelfStartWeek(selfStartWeek)
	if !selfStartWeek {
		slog.Info("self-start of unstarted weeks disabled by SUBROUTER_SELF_START_WEEK; an account whose weekly window has not started waits for a session to start it",
			"reenable", "unset SUBROUTER_SELF_START_WEEK and restart")
	}
	autoReset, err := autoResetMode()
	if err != nil {
		return err
	}
	// Always under 1% left: the owner's ruling of 2026-11-23, at autoResetNearEmptyLeft.
	proxy.SetAutoReset(autoReset, true)
	switch autoReset {
	case proxy.AutoResetOff:
		slog.Info("automatic resets disabled by SUBROUTER_AUTO_RESET=0; nothing decides or logs a claim",
			"reenable", "unset SUBROUTER_AUTO_RESET and restart")
	case proxy.AutoResetReal:
		slog.Warn("SUBROUTER_AUTO_RESET=1: this daemon claims its accounts' saved resets by itself, when an account runs out or a reset is about to expire",
			"shadow", "unset SUBROUTER_AUTO_RESET and restart")
	}
	return nil
}

package main

import (
	"flag"
	"log/slog"
	"strings"
)

// Settings that serve read until 2026-12 and reads no more. Nobody set them, and each is a constant now, at the value that
// it had by default. serve names the ones that are still set, and starts: a unit, a plist or a file from before must never
// be the reason that the daemon does not run.

var retiredFlags = []string{
	"hold-deadline", "hold-max-requests", "hold-max-bytes", "reset-credit-interval", "reset-credit-autospend", "cx-switch-interval", "local-data-socket",
	"release-state", "stack-legacy-key-grace",
}

var retiredBoolFlags = []string{"allow-unauthenticated-admin"}

var retiredVariables = strings.Fields(`
	ENDGAME_MEASURED_INPUTS RESET_HOLD_PRIORITY FABLE_RESERVATION FABLE_SPENT_PREFERENCE FABLE_WEEK_HOLD FABLE_CHOICES
	START_UNSTARTED_WEEK RESET_LOADING AUTO_RESET_WORTH EARLY_DRAIN EARLY_DRAIN_HOURS PACED_ALLOWANCE PACED_SESSION_CEILING
	PACE_WASTE_THRESHOLD CODEX_AUTO_RATE_LIMIT_RESET BUDGET_ROUTING
	RELEASE_RESERVE_FINAL_DAY RELEASE_ON_MODEL_CHANGE SUBAGENT_OWN_PLACEMENT PLACEMENT_LIVE_AT_CHOICE READ_CODEX_RESET_EXPIRY
	USAGE_HISTORY SELF_START_MODEL AUTO_RESET_NEAR_EMPTY
	HOLD_DEADLINE HOLD_MAX_REQUESTS HOLD_MAX_BYTES STRANDED_GIVE_UP CLIENT_RETRY_AFTER_MAX STICKY_DNS_MAX_AGE OUTAGE_SPILL_RATE
	OUTAGE_SPILL_BURST PEER_DOWN_GRACE CODEX_OVERLOAD_FAILOVER CODEX_OVERLOAD_FAILOVER_MAX_INPUT CODEX_OVERLOAD_MARK_TTL
	CODEX_OVERLOAD_MAX_ACCOUNTS CODEX_CAPACITY_RETRY_MAX_WAIT CODEX_CAPACITY_RETRY_INTERVAL FABLE_CACHE_1H_OFF
	IDENTITY_ONLY HOST_ID ALLOW_LOOPBACK_PROXY RELEASE_STATE`)

func acceptRetiredFlags(flags *flag.FlagSet, given *[]string) {
	const usage = "no longer read"
	for _, name := range retiredFlags {
		flags.Func(name, usage, func(string) error { *given = append(*given, "--"+name); return nil })
	}
	for _, name := range retiredBoolFlags {
		flags.BoolFunc(name, usage, func(string) error { *given = append(*given, "--"+name); return nil })
	}
}

func warnRetiredSettings(given []string, getenv func(string) string, logger *slog.Logger) {
	for _, name := range retiredVariables {
		if name = "SUBROUTER_" + name; strings.TrimSpace(getenv(name)) != "" {
			given = append(given, name)
		}
	}
	if len(given) > 0 {
		logger.Warn("these settings are no longer read; each rule runs as it did by default", "settings", strings.Join(given, " "))
	}
}

package main

import (
	"fmt"
	"os"
	"strings"
)

// fableWeekHoldEnabled reads SUBROUTER_FABLE_WEEK_HOLD, the kill switch of
// PATCHES §118: an Opus or Sonnet turn stays off the share of an account's
// week that its unspent Fable meter needs, whenever another account can take
// the turn. Off governs this daemon's ranking, of its own accounts and of
// peers', and what it publishes about its own: no account of its is held.
// Read like SUBROUTER_SUBAGENT_OWN_PLACEMENT: unset means on, 0/false/no/off
// turns it off, anything else is an error.
func fableWeekHoldEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_FABLE_WEEK_HOLD")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_FABLE_WEEK_HOLD=%q: want 1 (the default) or 0", raw)
}

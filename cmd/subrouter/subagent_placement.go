package main

import (
	"fmt"
	"os"
	"strings"
)

// subagentOwnPlacementEnabled reads SUBROUTER_SUBAGENT_OWN_PLACEMENT, the
// kill switch of PATCHES §115: a Claude Code subagent on another model than
// its session's main model is placed on its own instead of riding on its
// session's account. Read like SUBROUTER_SELF_START_WEEK: unset means on,
// 0/false/no/off turns it off, anything else is an error.
func subagentOwnPlacementEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_SUBAGENT_OWN_PLACEMENT")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_SUBAGENT_OWN_PLACEMENT=%q: want 1 (the default) or 0", raw)
}

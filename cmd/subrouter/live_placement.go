package main

import (
	"fmt"
	"os"
	"strings"
)

// placementLiveAtChoiceEnabled reads SUBROUTER_PLACEMENT_LIVE_AT_CHOICE, the
// kill switch of PATCHES §117: a placement counts as live on its account from
// the moment it is chosen, not only once its request is under way. Read like
// SUBROUTER_SUBAGENT_OWN_PLACEMENT: unset means on, 0/false/no/off turns it
// off, anything else is an error.
func placementLiveAtChoiceEnabled() (bool, error) {
	raw := os.Getenv("SUBROUTER_PLACEMENT_LIVE_AT_CHOICE")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("SUBROUTER_PLACEMENT_LIVE_AT_CHOICE=%q: want 1 (the default) or 0", raw)
}

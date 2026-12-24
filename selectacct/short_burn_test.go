package selectacct

import (
	"testing"
	"time"
)

// The short window is a burn rate, not a level. 20% left means "something is
// ripping through this account, do not add to it" hours before the reset, and
// "harmless, it refills shortly" minutes before.
func TestShortWindowGateIsARate(t *testing.T) {
	for reset, want := range map[time.Duration]bool{4 * time.Hour: false, 4 * time.Minute: true} {
		score := Score{Headroom: 1, ShortHeadroom: 0.20, ShortResetAfterSeconds: int64(reset.Seconds()), ShortWindowSeconds: 5 * 60 * 60}
		if got := score.usableForNewSession(); got != want {
			t.Errorf("20%% left and %s to the reset: usable %v, want %v", reset, got, want)
		}
	}
}

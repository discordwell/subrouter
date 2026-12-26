package relay

import (
	"strings"
	"time"
)

// Silence is what this machine knows of a box that does not answer, and the zero
// value while it answers. Every place that says something about a box says these
// words. It is on disk, since an update ends no silence.
type Silence struct {
	Heard time.Time `json:"heard,omitzero"` // the box's last word, zero for none yet
	Began time.Time `json:"began,omitzero"` // the first look that failed
	// Since and Last are the first and the last look that count against the box:
	// they failed while this machine was online.
	Since time.Time `json:"since,omitzero"`
	Last  time.Time `json:"last,omitzero"`
}

// State is how a box stands. It is worked out and never stored.
type State string

const (
	Answers State = ""
	Trying  State = "trying"  // it may be one lost packet, and nobody needs to know
	Offline State = "offline" // this machine reaches nothing, so nothing is known of the box
	Down    State = "down"
	Gone    State = "gone" // a person is needed, and nobody whom all others refused waits for it
)

// goneAfter is for how long a silence counts against a box until it is gone. No chat
// goes by it: a chat waits for its box until its own cache is gone (turn.cold).
const goneAfter = 15 * time.Minute

// lasts is for how long a silence counts against the box before it is more than a lost
// packet. The owner, 2026-12-23: "it says one box is down or another is down and it's
// an intermittent issue. It should be clearer, or show last known and continue to
// poll." Of the 187 silences of that day 2 to 6 were longer.
const lasts = 2 * time.Minute

func (s Silence) State(now time.Time) State {
	counted, watched := s.Last.Sub(s.Since), now.Sub(s.Last) < unwatched
	switch {
	case s.Began.IsZero():
		return Answers
	case watched && counted >= goneAfter:
		return Gone
	case watched && counted >= lasts:
		return Down
	case watched || now.Sub(s.Began) < lasts:
		return Trying
	}
	return Offline
}

// Words are the state's, for a person. They name no address. Whoever goes on looking
// adds that it does.
func (s Silence) Words(now time.Time) string {
	switch s.State(now) {
	case Answers:
		return ""
	case Offline:
		return "this machine has no connection"
	case Trying:
		if s.Heard.IsZero() {
			return "no answer yet"
		}
		ago := now.Sub(s.Heard)
		if ago < time.Minute {
			return "last answer " + ago.Round(time.Second).String() + " ago"
		}
		return "last answer " + strings.TrimSuffix(ago.Truncate(time.Minute).String(), "0s") + " ago"
	}
	return "no answer since " + Clock(s.Since, now)
}

// Clock is a moment as a person here says it: the hour, with the day when that is not
// near.
func Clock(at, now time.Time) string {
	if at = at.Local(); at.Sub(now).Abs() < 20*time.Hour {
		return at.Format("15:04")
	}
	return at.Format("Mon 2 Jan 15:04")
}

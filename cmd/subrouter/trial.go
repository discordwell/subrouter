package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// A build that sr update brought is on trial: proxy.Judge says what its page shows, against whom the last build that was judged had
// served. The supervisor asks for that (supervisor_trial.go). Under one that does not, sr update does it for the first minute.

// How long a new build is judged before sr update calls it good, and how long the supervisor goes on looking after its first answer.
// Variables for tests.
var (
	trialEnough = 100 // turns, after trialLeast
	trialLeast  = proxy.LateAfter + 5*time.Second
	trialMost   = time.Minute
	trialEvery  = time.Second
	trialWatch  = func() time.Duration { return 10 * time.Minute }
	// trialSilence is how long it may say nothing to its supervisor. The third time in a row it is taken back.
	trialSilence = 10 * time.Second
)

// buildsFile is what the supervisor remembers of the programs that it ran, in the state folder (builds).
const buildsFile = "builds.json"

type trial struct {
	before proxy.SettingsReport // what the build before said last
	served map[string]bool      // proxy.ServedBy of the last build that was judged
	began  time.Time
	shown  time.Time // since when it is known to serve somebody; zero while nothing shows that
	saw    proxy.Verdict
	mute   bool // it is too old to say what became of its callers
}

// trialReport is a trial in supervisor-status, for sr update.
type trialReport struct {
	Good bool   `json:"good"` // it was judged, and serves
	Over bool   `json:"over"` // sr update need not wait any longer, whether that shows anything or not
	Says string `json:"says"`
}

// refusedBuild is one that was taken back, or that is not started again by itself.
type refusedBuild struct {
	File    string    `json:"file"`
	Version string    `json:"version"`
	Why     string    `json:"why"`
	At      time.Time `json:"at"`
	// TurnsAway: its clients got nothing from it, so it is worse than one that ends now and then.
	TurnsAway bool `json:"turns_away"`
}

func (r refusedBuild) line() string {
	return fmt.Sprintf("%s was refused at %s (%s)", r.Version, r.At.Local().Format("15:04"), r.Why)
}

// errRefuses is that the build turns clients away or keeps them waiting, so that each further moment with it costs some.
var errRefuses = errors.New("it does not serve its clients")

// judge says why the build is no good, by its page.
func (t *trial) judge(page proxy.SettingsReport, now time.Time) error {
	t.saw, t.mute = proxy.Judge(t.before, t.served, page, now.Sub(t.began)), page.Callers == nil
	if t.saw.Serves && t.shown.IsZero() {
		t.shown = now
	}
	if t.saw.Fault != nil {
		return fmt.Errorf("%w: %w", errRefuses, t.saw.Fault)
	}
	if now.Sub(t.began) > trialMost { // later on somebody may have moved an account, or a provider may have ended a login
		return nil
	}
	return proxy.LostSince(t.before, page)
}

// good is whether the build has served long enough to be called that. One that has served nobody is not, however long it lasts.
func (t *trial) good(now time.Time) bool {
	lasted := now.Sub(t.began)
	return (t.mute || !t.shown.IsZero()) && (lasted >= trialMost || lasted >= trialLeast && t.saw.Turns >= trialEnough)
}

// nothingShows is in the words on a build that has served nobody yet, by which sr update knows it, also from another machine.
const nothingShows = "nothing shows yet that it serves"

// words is what sr update says of a build that stays.
func (t *trial) words(now time.Time) string {
	if t.mute {
		return "It is too old to say what its clients get"
	}
	since := fmt.Sprintf("In its first %.0f seconds", now.Sub(t.began).Seconds())
	if now.Sub(t.began) > 2*trialMost {
		since = "Since " + t.began.Local().Format("15:04")
	}
	said := since + " it " + t.saw.Says
	if t.shown.IsZero() {
		return said + t.few() + ". So " + nothingShows
	} else if len(t.served) == 0 {
		said += ". The build before does not say whom it had served, so only what befalls everybody counts"
	}
	return said + t.few()
}

// few says that some callers fare badly with it, where they are too few to take it back.
func (t *trial) few() string {
	if t.saw.Fails == 0 {
		return ""
	}
	return fmt.Sprintf(". It fails %d callers who had been served, too few to take it back by itself", t.saw.Fails)
}

func previousOf(program string) string { return program + ".previous" }

// provenOf is the last build that was through its trial, where the one before is none. sr update previous goes back by one build all the
// same, and this is for the supervisor, when the two after it are no good.
func provenOf(program string) string { return program + ".proven" }

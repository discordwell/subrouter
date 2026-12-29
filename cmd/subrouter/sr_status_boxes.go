package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/relay"
)

// boxRead is a box as this machine's daemon has it. The daemon keeps a link to
// each box, with its address, certificate and tailnet, and reads the box's page
// over it. So the box is on the pages here whether or not this machine is on the
// tailnet.
type boxRead struct {
	name, url string
	// held says that the daemon has a reading of the box. Without one, statuses
	// says nothing, and is no empty box.
	held     bool
	statuses []proxy.AccountUsageStatus
	// current says that the daemon's latest look at the box brought the
	// reading. Otherwise it is the last one that did, and reason says why.
	current bool
	reason  string
	// asOf is when the daemon read the box, zero when it did not say.
	asOf time.Time
	// failing is since when no read has reached it, zero under an older daemon.
	failing time.Time
	state   relay.State
	words   string
}

func boxReadOf(peer proxy.PeerUsageView) boxRead {
	// The daemon takes the box's address out of its errors. A tenant's key is
	// taken out here too, so that no build of the daemon can put one on screen.
	box := boxRead{name: peer.Name, url: peer.URL, failing: peer.FailingSince, state: peer.State, words: peer.Words,
		reason: tenantPathErrorPattern.ReplaceAllString(strings.TrimSpace(peer.Error), "/t/[redacted]")}
	body := bytes.TrimSpace(peer.Accounts)
	if len(body) == 0 || bytes.Equal(body, []byte("null")) {
		box.reason = cmp.Or(box.reason, "no reading yet")
		return box
	}
	if err := json.Unmarshal(body, &box.statuses); err != nil {
		box.reason = cmp.Or(box.reason, "its accounts did not decode")
		return box
	}
	box.held, box.current = true, peer.Reachable
	box.asOf, _ = time.Parse(time.RFC3339, peer.AsOf)
	if !box.current {
		box.reason = cmp.Or(box.reason, "its latest read failed")
	}
	return box
}

// silence is what a person reads of a box that gave no answer just now, in the words
// of the daemon (relay.Silence), and whether it lasts.
func (box boxRead) silence() (words string, lasts bool) {
	switch box.state {
	case relay.Down, relay.Gone:
		return box.words + ", trying again: " + box.reason, true
	case relay.Answers:
		return cmp.Or(box.words, "it answers, and "+box.reason), false
	}
	return box.words + ", trying again", false
}

// boxStaleAfter is how old a reading may be before its heading says so. The
// daemon reads a box again after 10 s while anything asks.
const boxStaleAfter = 2 * time.Minute

func (box boxRead) heading() string {
	title, about := box.name, []string{redactedServerURL(box.url)}
	if parsed, err := url.Parse(box.url); err == nil && parsed.Host == box.name {
		// A box that the daemon knows by its address alone.
		title, about = about[0], nil
	}
	dated := !box.asOf.IsZero()
	_, lasts := box.silence()
	switch {
	case !box.current && !lasts && box.state != relay.Offline: // the line below says how old it is
	case !box.held || box.current && (!dated || time.Since(box.asOf) < boxStaleAfter):
	case !dated:
		about = append(about, "last good reading")
	case box.current:
		about = append(about, "as of "+formatAgo(time.Since(box.asOf)))
	default:
		about = append(about, "last good as of "+formatAgo(time.Since(box.asOf)))
	}
	if len(about) == 0 {
		return "Server: " + title
	}
	return "Server: " + title + " (" + strings.Join(about, ", ") + ")"
}

// boxReads is the daemon's page of the boxes, read beside the page of this
// machine's own accounts. done closes when boxes and err are final.
type boxReads struct {
	done  chan struct{}
	boxes []boxRead
	err   error
}

func (r srRunner) startBoxReads(ctx context.Context) *boxReads {
	// fetch is taken now: a command that fails does not wait for this read, and a test then puts the variable back beside it.
	reads, fetch := &boxReads{done: make(chan struct{})}, fetchLocalPeerView
	go func() {
		defer close(reads.done)
		reads.boxes, reads.err = r.readBoxes(ctx, fetch)
	}()
	return reads
}

func (r srRunner) readBoxes(ctx context.Context, fetch func(srRunner, context.Context) ([]proxy.PeerUsageView, bool, error)) ([]boxRead, error) {
	ctx, cancel := context.WithTimeout(ctx, boxesPageBudget)
	defer cancel()
	peers, _, err := fetch(r, ctx)
	boxes := make([]boxRead, len(peers))
	for i, peer := range peers {
		boxes[i] = boxReadOf(peer)
	}
	return boxes, err
}

// localHeadingWait bounds how long the local table waits to learn whether a box
// follows it. The daemon answers at once when it has none, and is slower only
// while it reads one.
const localHeadingWait = time.Second

// follow reports whether anything will print after the local table.
func (reads *boxReads) follow() bool {
	timer := time.NewTimer(localHeadingWait)
	defer timer.Stop()
	select {
	case <-reads.done:
		return len(reads.boxes) > 0 || reads.err != nil
	case <-timer.C:
		return true
	}
}

// printLocalAccountsHeading labels the local table, but only when a box
// follows it. With nothing to tell it from, the heading is noise.
func printLocalAccountsHeading(out io.Writer, boxes *boxReads) {
	if boxes.follow() {
		fmt.Fprintln(out, style(colorEnabled(out), ansiBold+ansiDim, "Local (this machine)"))
	}
}

// printBoxes prints a section for each box and returns the rows it printed, for
// the total. A box without a reading prints one red line: losing a box never
// costs the view of the rest, and is never silent.
func (r srRunner) printBoxes(reads *boxReads) []srUsageRow {
	<-reads.done
	colored := colorEnabled(r.out)
	var shown []srUsageRow
	for i, box := range reads.boxes {
		fmt.Fprintln(r.out, style(colored, ansiBold+ansiDim, box.heading()))
		if !box.current && (box.state != relay.Offline || i == 0 || reads.boxes[i-1].state != relay.Offline) { // said of this machine once
			words, lasts := box.silence()
			colour := ansiDim
			if lasts {
				colour = ansiRed
			}
			fmt.Fprintf(r.out, "  %s\n", style(colored, colour, words))
		}
		rows := usageRowsFromServerUsageStatuses(box.statuses, box.name)
		switch {
		case !box.held:
			fmt.Fprintln(r.out)
		case len(rows) == 0:
			fmt.Fprintf(r.out, "  %s\n\n", style(colored, ansiDim, "No accounts configured on server."))
		default:
			// Unnumbered: a box picks an account for each session, so no row
			// here is one that the switch prompt could act on.
			displayUsageRows(r.out, r.programOrSubrouter(), rows, false)
			printRowNotes(r.out, r.programOrSubrouter(), rows)
			shown = append(shown, rows...)
		}
	}
	if reads.err != nil {
		fmt.Fprintf(r.out, "  %s\n\n", style(colored, ansiRed, "The boxes are not shown: the daemon of this machine did not say how they stand ("+reads.err.Error()+")"))
	}
	return shown
}

// printNeeds prints what only the person can do. It comes last, where they look, and is
// asked for last: the daemon has read its accounts for the table above.
func (r srRunner) printNeeds(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, lastFiguresBudget)
	defer cancel()
	for _, need := range fetchLocalNeeds(r, ctx) {
		fmt.Fprintf(r.out, "%s\n\n", style(colorEnabled(r.out), ansiYellow, need.Line()))
	}
}

// clockWords is a moment as a person here says it: the hour, with the day when
// that is not today.
func clockWords(at, now time.Time) string {
	at, now = at.Local(), now.Local()
	layout := "2006-01-02 15:04"
	switch days := now.Sub(at).Abs().Hours() / 24; {
	case at.YearDay() == now.YearDay() && days < 1:
		layout = "15:04"
	case days < 6:
		layout = "Mon 15:04"
	}
	return at.Format(layout)
}

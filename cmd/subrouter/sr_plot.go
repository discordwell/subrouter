package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/burnpace"
	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr plot` holds no rule of the read-out here: every rule, and every word of
// the page but a failed read's reason, is in internal/burnpace. The lines at the
// foot are the daemon's word on what is lost (sr_pace.go).

// plotNow is the page's clock, read once, after the reads.
var plotNow = time.Now

// plotUsageBudget covers the daemon's 60 s bound on reading its accounts anew:
// a reading in progress is waited for, not reported as a missing machine. A
// variable only so that a test can time a read out without waiting for it.
var plotUsageBudget = 65 * time.Second

var plotWaitNoteAfter = 2 * time.Second

var errPlotNoNumbers = quietFailure{what: "sr plot: no numbers to show"}

func (r srRunner) plot(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("sr plot", flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	asJSON := flags.Bool("json", false, "print what is spent, needed and lost as JSON, without the chart")
	if err := parseFlagsNoPositionals(flags, args); err != nil {
		return askedWrongly(err)
	}
	var report proxy.BudgetReport
	var available bool
	var budgetErr error
	told := make(chan struct{})
	go func() {
		defer close(told)
		report, available, budgetErr = fetchBudget(r, ctx)
	}()
	if *asJSON {
		<-told
		return r.printPlotJSON(report, available, budgetErr)
	}
	snapshot, err := r.readPlotSnapshot(ctx)
	if err != nil {
		return err
	}
	model := burnpace.Derive(snapshot, plotNow())
	if err := burnpace.Render(r.out, model, plotPage(r.out)); err != nil {
		return err
	}
	if !model.Drawn() {
		return errPlotNoNumbers
	}
	if <-told; len(report.Paces) > 0 {
		printPaces(r.out, report.Paces, plotNow())
	}
	return nil
}

// readPlotSnapshot reads the daemon's two pages at once and waits for both. A
// page that failed is a value in the snapshot, and an error only when no daemon
// runs here at all.
func (r srRunner) readPlotSnapshot(ctx context.Context) (burnpace.Snapshot, error) {
	note := startPlotWaitNote(r.errOut, isTerminalWriter(r.errOut), plotWaitNoteAfter, []string{
		fmt.Sprintf("this machine's accounts, up to %gs: its daemon may be reading them anew", plotUsageBudget.Seconds()),
		fmt.Sprintf("the boxes, up to %gs", boxesPageBudget.Seconds()),
	})
	var snapshot burnpace.Snapshot
	var usageErr, boxesErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		defer note.done(0)
		usageCtx, cancel := context.WithTimeout(ctx, plotUsageBudget)
		defer cancel()
		var statuses []remoteServerUsageStatus
		var available bool
		statuses, available, usageErr = fetchLocalDaemonUsage(r, usageCtx)
		switch {
		case usageErr != nil:
			snapshot.Local = burnpace.Unread(plotReason(usageErr, plotUsageBudget))
		case !available:
			snapshot.Local = burnpace.Unread("no usage-status route")
		default:
			snapshot.Local = burnpace.Answered(plotRows(statuses)...)
		}
	})
	wg.Go(func() {
		defer note.done(1)
		var boxes []boxRead
		if boxes, boxesErr = r.readBoxes(ctx); boxesErr != nil {
			snapshot.BoxesUnread = plotReason(boxesErr, boxesPageBudget)
		}
		for _, box := range boxes {
			snapshot.Boxes = append(snapshot.Boxes, plotBox(box))
		}
	})
	wg.Wait()
	note.stop()
	if nothingListens(usageErr) && nothingListens(boxesErr) {
		return snapshot, r.noDaemonPage(usageErr)
	}
	return snapshot, nil
}

// plotRows is the only wire-to-Row mapping. It leaves reset_at alone: the
// read-out takes a direct read's resets as relative to now, and rebases a
// peer body by its age itself.
func plotRows(statuses []remoteServerUsageStatus) []burnpace.Row {
	rows := make([]burnpace.Row, 0, len(statuses))
	for _, status := range statuses {
		windows := make([]burnpace.Window, 0, len(status.Windows))
		for _, window := range status.Windows {
			windows = append(windows, burnpace.Window{
				Name:              window.Name,
				Feature:           window.Feature,
				UsedPercent:       window.UsedPercent,
				LimitSeconds:      window.LimitWindowSeconds,
				ResetAfterSeconds: window.ResetAfterSeconds,
			})
		}
		rows = append(rows, burnpace.Row{
			Provider:    string(status.Provider),
			ID:          strings.TrimSpace(status.ID),
			Label:       strings.TrimSpace(status.Label),
			AuthMode:    string(status.AuthMode),
			AuthChecked: status.AuthChecked,
			AuthValid:   status.AuthValid,
			SweepCut:    status.SweepCut,
			Error:       status.Error,
			Windows:     windows,
		})
	}
	return rows
}

func plotBox(box boxRead) burnpace.Box {
	switch {
	case !box.held:
		return burnpace.BoxBodiless(box.name, box.reason)
	case !box.current:
		return burnpace.BoxLastGood(box.name, box.asOf, box.reason, plotRows(box.statuses)...)
	}
	return burnpace.BoxCurrent(box.name, box.asOf, plotRows(box.statuses)...)
}

var plotErrnoWords = map[syscall.Errno]string{
	syscall.ECONNREFUSED: "Connection refused",
	syscall.EHOSTUNREACH: "No route to host",
	syscall.ENETUNREACH:  "Network is unreachable",
	syscall.ECONNRESET:   "Connection reset by peer",
}

var userinfoPattern = regexp.MustCompile(`//[^/?#\s@]*@`)

// plotReason is the short reason a failed read prints. The fixed phrases come
// first, so nothing of the error text passes through them; any other error is
// printed redacted and cut, and never shows a token or a URL's userinfo.
func plotReason(err error, budget time.Duration) string {
	var status *adminStatusError
	var syntax *json.SyntaxError
	var mistyped *json.UnmarshalTypeError
	var errno syscall.Errno
	switch {
	case waitedInVain(err):
		return fmt.Sprintf("timeout after %gs", budget.Seconds())
	case errors.As(err, &status) && status.code/100 == 3:
		// The client never follows a redirect, so a 3xx is the daemon's own answer.
		return "redirected to another address"
	case errors.As(err, &status):
		return fmt.Sprintf("HTTP %d", status.code)
	case errors.As(err, &syntax), errors.As(err, &mistyped), errors.Is(err, io.ErrUnexpectedEOF):
		return "its answer did not decode"
	case errors.As(err, &errno) && plotErrnoWords[errno] != "":
		return plotErrnoWords[errno]
	}
	text := strings.TrimSpace(userinfoPattern.ReplaceAllString(err.Error(), "//[redacted]@"))
	if runes := []rune(text); len(runes) > 60 {
		text = string(runes[:60])
	}
	return cmp.Or(text, "read failed")
}

// plotPage reports the terminal as it is; burnpace picks the defaults.
// colorEnabled is shared with `sr status` and does not read NO_COLOR, so
// NO_COLOR is honoured here alone.
func plotPage(out io.Writer) burnpace.Page {
	cols, lines := terminalSize(out)
	return burnpace.Page{
		Cols:   cols,
		Lines:  lines,
		Colour: os.Getenv("NO_COLOR") == "" && colorEnabled(out),
	}
}

// plotWaitNote is one stderr line, written plotWaitNoteAfter after the reads
// start if any is still out, naming each read still out, and erased when they
// all finish. Every method is safe on a nil note and from any goroutine.
type plotWaitNote struct {
	mu      sync.Mutex
	out     io.Writer
	parts   []string
	pending []bool
	shown   bool
	stopped bool
	timer   *time.Timer
}

func startPlotWaitNote(out io.Writer, terminal bool, after time.Duration, parts []string) *plotWaitNote {
	if !terminal {
		return nil
	}
	note := &plotWaitNote{out: out, parts: parts, pending: make([]bool, len(parts))}
	for i := range note.pending {
		note.pending[i] = true
	}
	note.timer = time.AfterFunc(after, note.show)
	return note
}

func (n *plotWaitNote) show() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return
	}
	var out []string
	for i, part := range n.parts {
		if n.pending[i] {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return
	}
	// stop erases only the cursor's row, so the note must not wrap.
	note := []rune("  reading… " + strings.Join(out, "; "))
	if cols := terminalColumns(n.out); cols > 1 && len(note) > cols-1 {
		note = note[:cols-1]
	}
	fmt.Fprint(n.out, string(note))
	n.shown = true
}

func (n *plotWaitNote) done(part int) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.pending[part] = false
}

// stop ends the note: nothing is written after it returns.
func (n *plotWaitNote) stop() {
	if n == nil {
		return
	}
	n.timer.Stop()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stopped = true
	if n.shown {
		fmt.Fprint(n.out, "\r\033[K")
		n.shown = false
	}
}

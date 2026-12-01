package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Waking a stopped peer (PATCHES §122). A peer can be a box that stops itself
// when idle, and a stopped box's URL may take the connection at its
// provider's edge and never answer. A forward sent there waits out the
// header timeout and is never sent to that peer again (mayRunPeers), and the
// box stays stopped. A peer with a wake command (the wake file,
// PeerWakeFile) is handled in two steps instead:
//
//   - Before a turn goes to it, a peer that has been quiet must answer
//     GET /_subrouter/health (checkAwake). One that does not has been sent
//     nothing, so the turn is held (PATCHES §58) like one whose dial failed,
//     and asked again once the peer answers.
//   - A forward or a health check it does not answer starts its wake command
//     (wakeOnSilence): at most one run per peer at a time, none within
//     peerWakeGap of the last one's end, each bounded by peerWakeTimeout.
//     A run that exits 0 clears the peer's breaker and its usage-read
//     backoff, so held turns reach it on their next attempt.
//
// A peer without a wake command gets the same check and no run (PATCHES
// §132). Nothing here can start it, so a check it took and did not answer
// finds it down: the turn goes on without it and is not held for it, and
// turns skip it without a check for peerSkipFor. A check whose request
// never left (a refused or failed dial) finds nothing down and is a failed
// dial, as before.
const (
	// peerProbeAfterQuiet: a peer that has not answered a turn or a health
	// check within this, or has failed since, is checked before a turn goes
	// to it. A busy peer is never checked; one quiet for longer costs one
	// round trip on its next turn. A usage read does not count: a box that
	// stops when idle stops while this daemon reads its usage, never while
	// it is serving turns.
	peerProbeAfterQuiet = 10 * time.Second
	// peerProbeTimeout bounds the check, as remotePoolAdminTimeout bounds
	// any other control read: a daemon that is up answers health at once.
	peerProbeTimeout = 3 * time.Second
	// peerSkipFor is how long turns skip a peer without a wake command
	// after a check found it down, before the next turn checks it again: the
	// breaker's cooldown, so a stopped peer costs one check per cooldown.
	peerSkipFor = remotePoolCooldown
	// peerWakeTimeout bounds one run. A resume measured 6-12 s and a box
	// started from nothing about 40 s; a run still going at 5 minutes is
	// killed, with its process group, and counts as failed.
	peerWakeTimeout = 5 * time.Minute
	// peerWakeGap is the least time from one run's end to the next run's
	// start. It keeps a stream of failing turns from running the command in
	// a loop (one provider call a minute at most), and leaves room for
	// several runs inside one held turn's 8 minutes.
	peerWakeGap = time.Minute
	// peerWakeWaitDelay is how long a run's output pipes may stay open after
	// the command exits, held by a child it left running.
	peerWakeWaitDelay = 5 * time.Second
	// The command's output goes to the log a line at a time, up to this many
	// lines a run and this many bytes a line.
	peerWakeOutputLines     = 20
	peerWakeOutputLineBytes = 300
)

// peerWake is one peer's wake command and the state of its runs.
type peerWake struct {
	argv []string
	// The bounds, per peer so a test can shrink them.
	timeout, gap time.Duration

	mu      sync.Mutex
	running bool
	endedAt time.Time // when the last run ended; zero before the first
}

// peerHealth is the state of one peer's health checks.
type peerHealth struct {
	// probeTimeout bounds a check; zero is peerProbeTimeout. A test shrinks it.
	probeTimeout time.Duration

	mu        sync.Mutex
	probe     *peerProbe // the health check in flight, nil when none
	checkedAt time.Time  // when the peer last answered a health check
	// downAt is when a check whose request reached the peer last got no
	// answer in time, or an answer but a 200.
	downAt time.Time
}

// peerProbe is one health check, shared by every turn that waits for it.
type peerProbe struct {
	done chan struct{}
	err  error
}

// peerSkipped is a turn's check answered without asking the peer: a peer
// without a wake command that a check found down within peerSkipFor.
type peerSkipped struct{ ago time.Duration }

func (e peerSkipped) Error() string {
	return fmt.Sprintf("a health check found the peer down %s ago", e.ago.Round(time.Second))
}

func newPeerWake(argv []string) *peerWake {
	return &peerWake{argv: append([]string(nil), argv...), timeout: peerWakeTimeout, gap: peerWakeGap}
}

// setWake gives the peer argv as its wake command, or none for nil. The same
// command keeps its runs' state, so a reload re-arms an unchanged peer with
// it (PATCHES §125).
func (p *RemotePool) setWake(argv []string) (changed bool) {
	current := p.wake.Load()
	switch {
	case current == nil && argv == nil:
		return false
	case current != nil && slices.Equal(current.argv, argv):
		return false
	case argv == nil:
		p.wake.Store(nil)
	default:
		p.wake.Store(newPeerWake(argv))
	}
	return true
}

// checkAwake returns nil when a turn may go to the peer: it answered within
// peerProbeAfterQuiet with nothing failed since, or it answers a health check
// now. Concurrent turns share one check, which runs on its own clock, so a
// client that leaves ends only its own wait. A check the peer answers calls
// back, so the turns held for a peer retry at once (PATCHES §126). A peer
// without a wake command that a check found down within peerSkipFor is
// not asked again: the answer is peerSkipped (PATCHES §132).
func (p *RemotePool) checkAwake(ctx context.Context, back func(peer string)) error {
	now := time.Now()
	if p.answeredRecently(now) {
		return nil
	}
	h := &p.health
	h.mu.Lock()
	if down := h.downAt; p.wake.Load() == nil && p.downAtCheckLocked() && now.Sub(down) < peerSkipFor {
		h.mu.Unlock()
		return peerSkipped{ago: now.Sub(down)}
	}
	probe := h.probe
	if probe == nil {
		probe = &peerProbe{done: make(chan struct{})}
		h.probe = probe
		go func() {
			probe.err = p.probeHealth()
			if probe.err == nil && back != nil {
				back(p.name())
			}
			h.mu.Lock()
			h.probe = nil
			h.mu.Unlock()
			close(probe.done)
		}()
	}
	h.mu.Unlock()
	select {
	case <-probe.done:
		return probe.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// answeredRecently reports the peer answering a turn or a health check within
// peerProbeAfterQuiet of now, with no counted failure after it.
func (p *RemotePool) answeredRecently(now time.Time) bool {
	p.breaker.mu.Lock()
	answered, failed := p.breaker.lastSuccessAt, p.breaker.lastFailureAt
	p.breaker.mu.Unlock()
	p.health.mu.Lock()
	if p.health.checkedAt.After(answered) {
		answered = p.health.checkedAt
	}
	p.health.mu.Unlock()
	return !answered.IsZero() && now.Sub(answered) <= peerProbeAfterQuiet && !failed.After(answered)
}

// downAtCheck reports a peer that nothing here can start, whose last health
// check found it down, and that has answered nothing since: a turn neither
// waits for it nor is held for it (PATCHES §132).
func (p *RemotePool) downAtCheck() bool {
	p.health.mu.Lock()
	defer p.health.mu.Unlock()
	return p.wake.Load() == nil && p.downAtCheckLocked()
}

// downAtCheckLocked is downAtCheck's reading of the checks and the breaker, with
// p.health.mu held and the wake command left to the caller.
func (p *RemotePool) downAtCheckLocked() bool {
	down := p.health.downAt
	if down.IsZero() || !down.After(p.health.checkedAt) {
		return false
	}
	p.breaker.mu.Lock()
	defer p.breaker.mu.Unlock()
	return down.After(p.breaker.lastSuccessAt)
}

// probeHealth asks the peer's daemon for /_subrouter/health, which needs no
// credential, and returns nil only for its 200: an edge that answers for a
// stopped box with an error page is not the daemon answering. A check whose
// request reached the peer and got no answer in time, or another answer,
// finds the peer down. One whose request never left (a failed lookup or
// dial, no route, a TLS handshake) finds nothing: that can be this machine's
// network, and the breaker's rules judge it as they judge a failed dial
// (PATCHES §54, §58).
func (p *RemotePool) probeHealth() error {
	sent, err := p.askHealth()
	now := time.Now()
	p.health.mu.Lock()
	defer p.health.mu.Unlock()
	switch {
	case err == nil:
		p.health.checkedAt = now
	case sent:
		p.health.downAt = now
	}
	return err
}

// askHealth is one check, and whether its request was written to the peer.
func (p *RemotePool) askHealth() (sent bool, err error) {
	timeout := p.health.probeTimeout
	if timeout <= 0 {
		timeout = peerProbeTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) { wrote.Store(info.Err == nil) },
	})
	target := *p.URL
	target.Path = strings.TrimSuffix(target.Path, "/") + "/_subrouter/health"
	target.RawQuery = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return false, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return wrote.Load(), fmt.Errorf("health check: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return true, fmt.Errorf("health check answered %s", resp.Status)
	}
	p.breaker.noteAnswer(time.Now())
	return true, nil
}

// wakeOnSilence starts the peer's wake command after the peer gave no answer
// (err), unless it has none, a run is going, the last one ended within the
// gap, or err is this machine having no route, which no command on the peer
// can mend. A run that exits 0 calls back (PATCHES §126).
func (p *RemotePool) wakeOnSilence(err error, logger *slog.Logger, back func(peer string)) {
	w := p.wake.Load()
	if w == nil || noRoute(err) {
		return
	}
	now := time.Now()
	w.mu.Lock()
	if w.running || (!w.endedAt.IsZero() && now.Sub(w.endedAt) < w.gap) {
		w.mu.Unlock()
		return
	}
	w.running = true
	w.mu.Unlock()
	if logger == nil {
		logger = slog.Default()
	}
	go p.runWake(w, logger, back)
}

// runWake runs the command once, with no shell and the daemon's own
// environment: subrouter adds nothing to it, no token above all. One line
// starts the run and one ends it, with the exit and the duration; the
// command's output lines go between them.
func (p *RemotePool) runWake(w *peerWake, logger *slog.Logger, back func(peer string)) {
	started := time.Now()
	logger.Warn("peer wake started", "remote", p.name(), "command", w.argv[0])
	ctx, cancel := context.WithTimeout(context.Background(), w.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.argv[0], w.argv[1:]...)
	output := &wakeOutput{logger: logger, peer: p.name()}
	cmd.Stdout, cmd.Stderr = output.stream("stdout"), output.stream("stderr")
	cmd.WaitDelay = peerWakeWaitDelay
	killProcessGroupOnCancel(cmd)
	err := cmd.Run()
	output.flush()
	// A child the command left running may hold its output open past
	// WaitDelay; the command itself still succeeded.
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	if err == nil {
		p.breaker.clearAfterWake()
		p.admin.forgetFailure(remotePoolUsagePath)
	}
	w.mu.Lock()
	w.running = false
	w.endedAt = time.Now()
	w.mu.Unlock()
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
	}
	logger.Log(context.Background(), level, "peer wake ended", "remote", p.name(),
		"exit", wakeExit(ctx, cmd, err), "duration", time.Since(started).Round(time.Millisecond).String())
	if err == nil && back != nil {
		back(p.name())
	}
}

// wakeExit is a run's exit for the log: the code, timeout, a signal, or why
// it did not start.
func wakeExit(ctx context.Context, cmd *exec.Cmd, err error) string {
	switch {
	case err == nil:
		return "0"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if code := exit.ExitCode(); code >= 0 {
			return strconv.Itoa(code)
		}
		return exit.ProcessState.String()
	}
	if cmd.ProcessState == nil {
		return "not started: " + err.Error()
	}
	return err.Error()
}

// clearAfterWake forgets the strikes and the cooldown once a wake command
// says the peer serves. It records no answer: the peer gives that itself.
func (b *remotePoolBreaker) clearAfterWake() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.openUntil = time.Time{}
	b.seriesStarted = time.Time{}
	b.unattributed = false
}

// forgetFailure lets the next decision read path at once rather than a
// remotePoolAdminTTL after a failed read.
func (c *remotePoolAdminCache) forgetFailure(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[path]; ok && entry.err != "" {
		entry.tried = time.Time{}
		c.entries[path] = entry
	}
}

// wakeOutput logs a run's output one line at a time, each line cut at
// peerWakeOutputLineBytes, and at most peerWakeOutputLines lines a run; one
// more line counts what was left out.
type wakeOutput struct {
	logger  *slog.Logger
	peer    string
	mu      sync.Mutex
	partial map[string]*bytes.Buffer
	logged  int
	dropped int
}

func (o *wakeOutput) stream(name string) io.Writer {
	return wakeStream{o, name}
}

type wakeStream struct {
	o    *wakeOutput
	name string
}

func (s wakeStream) Write(b []byte) (int, error) {
	s.o.mu.Lock()
	defer s.o.mu.Unlock()
	if s.o.partial == nil {
		s.o.partial = map[string]*bytes.Buffer{}
	}
	buf := s.o.partial[s.name]
	if buf == nil {
		buf = &bytes.Buffer{}
		s.o.partial[s.name] = buf
	}
	for _, c := range b {
		if c == '\n' {
			s.o.lineLocked(s.name, buf.String())
			buf.Reset()
			continue
		}
		if buf.Len() < peerWakeOutputLineBytes {
			buf.WriteByte(c)
		}
	}
	return len(b), nil
}

func (o *wakeOutput) lineLocked(stream, line string) {
	if o.logged >= peerWakeOutputLines {
		o.dropped++
		return
	}
	o.logged++
	o.logger.Info("peer wake output", "remote", o.peer, "stream", stream, "line", strings.ToValidUTF8(line, "?"))
}

func (o *wakeOutput) flush() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, stream := range []string{"stdout", "stderr"} {
		if buf := o.partial[stream]; buf != nil && buf.Len() > 0 {
			o.lineLocked(stream, buf.String())
			buf.Reset()
		}
	}
	if o.dropped > 0 {
		o.logger.Info("peer wake output truncated", "remote", o.peer, "lines_left_out", o.dropped)
	}
}

// Package daemonlog writes the daemon's log. An Info line is a decision, and each
// one is written. A warning or an error is a state: a line when it begins, and one
// line an hour with a count for as long as it goes on. The router copes with a warning.
// An error is for a person, and says what to do ("do"). The owner, 2026-12-23: "log can
// record warnings vs. errors; I feel like this is a more general issue where there are
// best practices around it!"
package daemonlog

import (
	"bytes"
	"context"
	"fmt"
	"hash/maphash"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	again = time.Hour
	// most is how many warnings are counted at once, and long how much of each line
	// is kept for that: what a stranger sends may stand in one. Beyond most, each line
	// is written as it comes.
	most, long = 1000, 2 << 10
)

// figure is what differs in an error from one time to the next: numbers, addresses,
// lengths of time and long names of requests. A name in quotes or with a hyphen stays.
var figure = regexp.MustCompile(`[\w-]{20,}|(^|[^\w"-])\d[\w.:]*`)

// about is what an attribute adds to which trouble a line is about. Two lines of one
// level with the same words and the same of these are one. Figures, lengths of time and
// a request's own names add nothing, and the error of a warning only its cause. That of
// an error counts to the letter, since a person must not miss that there are two.
func about(level slog.Level, a slog.Attr) string {
	switch a.Value.Kind() {
	case slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindDuration, slog.KindTime:
		return ""
	}
	said := a.Value.String()
	_, noLength := time.ParseDuration(said)
	_, noDate := time.Parse(time.RFC3339, said)
	if noLength == nil || noDate == nil || slices.Contains([]string{"words", "request_id", "cf_ray"}, a.Key) {
		return ""
	}
	if level < slog.LevelError && strings.Contains(a.Key, "err") {
		said = figure.ReplaceAllString(said, "$1#")
	}
	return "\x00" + a.Key + "=" + said
}

// Handler writes the lines as log.Logger and slog's own handler do, since the
// status line and the setup read them.
type Handler struct {
	level slog.Leveler
	attrs slog.Handler // writes to book.line, for the form of the attributes
	with  string       // the attributes of WithAttrs and WithGroup
	*book
}

type book struct {
	mu   sync.Mutex
	out  io.Writer
	line bytes.Buffer
	seed maphash.Seed
	open map[uint64]*spell // by a hash of what the line is about
}

// spell is a warning that goes on: since when, and how often it came after its last line.
type spell struct {
	since time.Time
	times int
	last  string
}

func New(out io.Writer, level slog.Leveler) *Handler {
	b := &book{out: out, seed: maphash.MakeSeed(), open: map[uint64]*spell{}}
	return &Handler{level, slog.NewTextHandler(&b.line, nil), "", b}
}

func (h *Handler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }
func (h *Handler) WithAttrs(as []slog.Attr) slog.Handler {
	return &Handler{h.level, h.attrs.WithAttrs(as), h.with + fmt.Sprint(as), h.book}
}
func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{h.level, h.attrs.WithGroup(name), h.with + name, h.book}
}

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	words := r.Level.String() + r.Message + "\x00" + h.with
	r.Attrs(func(a slog.Attr) bool {
		words += about(r.Level, a)
		return true
	})
	attrs := r
	attrs.Time, attrs.Level, attrs.Message = time.Time{}, slog.LevelInfo, ""
	h.mu.Lock()
	defer h.mu.Unlock()
	h.line.Reset()
	if err := h.attrs.Handle(ctx, attrs); err != nil {
		return err
	}
	line := r.Level.String() + " " + r.Message + strings.TrimSuffix(strings.TrimPrefix(h.line.String(), `level=INFO msg=""`), "\n")
	key, joined := maphash.String(h.seed, words), r.Level >= slog.LevelWarn && h.level.Level() > slog.LevelDebug // at debug each one is written
	if s := h.open[key]; joined && s != nil {
		s.times, s.last = s.times+1, strings.Clone(line[:min(len(line), long)])
		return nil
	}
	err := h.write(r.Time, line)
	if joined && err == nil && len(h.open) < most { // one that the disk did not take is written with the next
		h.open[key] = &spell{since: r.Time}
		time.AfterFunc(again, func() { h.goesOn(key) })
	}
	return err
}

// goesOn says once an hour how often a warning came, until it came no more. It is a
// timer's, since a process that writes little may write no next line for days.
func (b *book) goesOn(key uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.open[key]
	if s.times == 0 {
		delete(b.open, key)
		return
	}
	b.count(s)
	time.AfterFunc(again, func() { b.goesOn(key) })
}

func (b *book) count(s *spell) {
	if s.times > 0 && b.write(time.Now(), fmt.Sprintf("%s times=%d since=%s", s.last, s.times, s.since.Format("2006-01-02T15:04:05"))) == nil {
		s.times = 0
	}
}

// Close writes what was counted since the last lines. The process is about to end.
func (b *book) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.open {
		b.count(s)
	}
}

func (b *book) write(at time.Time, line string) error {
	_, err := io.WriteString(b.out, at.Format("2006/01/02 15:04:05 ")+line+"\n")
	return err
}

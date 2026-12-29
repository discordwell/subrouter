package daemonlog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The same bytes as slog's own handler, whose lines the status line reads.
func TestTheFormStays(t *testing.T) {
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var old, now bytes.Buffer
	log.SetOutput(&old)
	a, b := slog.Default(), slog.New(New(&now, slog.LevelInfo))
	for _, l := range []*slog.Logger{a, b} {
		l.Info("proxy request", "agent", "claude", "path", "/v1/messages", "n", 3, "level", "high", "msg", "m")
		l.Warn("a b", "error", errors.New(`dial "x": i/o timeout`), "empty", "", "d", 3*time.Second)
		l.Error("m", "do", "sr add claude")
		l.Info("no attributes")
		l.With("k", "v").WithGroup("g").Info("m", slog.Group("h", "x", 1), "t", time.Unix(0, 0).UTC())
		l.Debug("not written")
	}
	if old.String() != now.String() {
		t.Fatalf("\n%s\n%s", old.String(), now.String())
	}
}

// One chat tried for seven hours on 2026-12-23, and each try was a warning.
func TestAWarningThatGoesOnIsCountedAndNotRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const tries = 344
		var out bytes.Buffer
		l := slog.New(New(&out, slog.LevelInfo))
		for i := range tries {
			l.Warn("remote pool forward failed", "session", "s", "attempts", i, "waited", (time.Duration(i) * time.Second).String(),
				"error", fmt.Errorf("read tcp 192.0.2.5:%d->203.0.113.7:443: no answer in %ds to req_%020d", 50000+i, i, i))
			time.Sleep(76 * time.Second)
		}
		time.Sleep(24 * time.Hour) // nothing more is written, and yet the last count is
		synctest.Wait()
		lines, told := strings.Count(out.String(), "\n"), 1
		for _, times := range regexp.MustCompile(` times=(\d+)`).FindAllStringSubmatch(out.String(), -1) {
			n, _ := strconv.Atoi(times[1])
			told += n
		}
		if lines > tries/10 || told != tries {
			t.Fatalf("%d lines that tell of %d of %d tries:\n%s", lines, told, tries, out.String())
		}
	})
}

func TestAnotherTroubleIsAnotherLine(t *testing.T) {
	type say = func(l *slog.Logger)
	warn := func(args ...any) say { return func(l *slog.Logger) { l.Warn("m", args...) } }
	fail := func(args ...any) say { return func(l *slog.Logger) { l.Error("m", args...) } }
	for name, c := range map[string]struct {
		one, two say
		lines    int
	}{
		"the same again":              {warn("box", "a"), warn("box", "a"), 1},
		"with another figure":         {warn("error", "3 of 5 came"), warn("error", "4 of 5 came"), 1},
		"with another cause":          {warn("error", "no space left"), warn("error", "permission denied"), 2},
		"of another account":          {warn("error", `profile "2" is gone`), warn("error", `profile "3" is gone`), 2},
		"another box":                 {warn("box", "a"), warn("box", "b"), 2},
		"accounts named by a number":  {fail("account", "1"), fail("account", "2"), 2},
		"now a person is needed":      {warn("box", "a"), fail("box", "a"), 2},
		"another thing to do":         {fail("do", "sr claude addr a"), fail("do", "sr add claude"), 2},
		"an error with another cause": {fail("error", "3 of 5 came"), fail("error", "4 of 5 came"), 2},
		"a logger of another box":     {func(l *slog.Logger) { l.With("box", "a").Warn("m") }, func(l *slog.Logger) { l.With("box", "b").Warn("m") }, 2},
	} {
		var out bytes.Buffer
		l := slog.New(New(&out, slog.LevelInfo))
		for range 5 {
			c.one(l)
			c.two(l)
		}
		if n := strings.Count(out.String(), "\n"); n != c.lines {
			t.Errorf("%s: %d lines, want %d:\n%s", name, n, c.lines, out.String())
		}
	}
}

type writer func([]byte) (int, error)

func (w writer) Write(b []byte) (int, error) { return w(b) }

func TestALineThatTheDiskDidNotTakeComesWithTheNext(t *testing.T) {
	var took bytes.Buffer
	room := false
	l := slog.New(New(writer(func(b []byte) (int, error) {
		if !room {
			return 0, io.ErrShortWrite
		}
		return took.Write(b)
	}), slog.LevelInfo))
	l.Error("a login ended", "do", "sr claude addr a")
	room = true
	l.Error("a login ended", "do", "sr claude addr a")
	if !strings.Contains(took.String(), "sr claude addr a") {
		t.Fatal("nobody is told")
	}
}

// Whoever reaches a public port can have a warning say what he likes, as often and as long as he likes.
func TestWhatAStrangerSendsIsNotKept(t *testing.T) {
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	l, before := slog.New(New(io.Discard, slog.LevelInfo)), heap()
	for i := range 5 * most {
		for range 2 {
			l.Warn("refused", "path", strconv.Itoa(i)+strings.Repeat("x", 5*long))
		}
	}
	if grew := int64(heap()) - int64(before); grew > 2*most*long {
		t.Fatalf("%d MB are kept", grew>>20)
	}
	runtime.KeepAlive(l)
}

func TestWhatWasCountedIsWrittenWhenTheDaemonLeaves(t *testing.T) {
	var out bytes.Buffer
	h := New(&out, slog.LevelInfo)
	for range 3 {
		slog.New(h).Warn("m", "box", "a")
	}
	h.Close()
	h.Close()
	if strings.Count(out.String(), "\n") != 2 || !strings.Contains(out.String(), "times=2 ") {
		t.Fatalf("two came after the first, and the log says:\n%s", out.String())
	}
}

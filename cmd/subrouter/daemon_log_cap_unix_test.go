//go:build darwin || linux

package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// PATCHES §39: the daemon keeps the file behind its own stderr short, by a copy beside it and a truncate in place.

// cappedLog is a daemon's log in a folder of its own, opened as launchd opens it: to write, at the end.
type cappedLog struct {
	*stderrLogCap
	path string
	file *os.File
	free int64 // on its disk
	said bytes.Buffer
}

func newCappedLog(t *testing.T, how int) *cappedLog {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir()) // as the kernel names it: a Mac's /var is a link
	if err != nil {
		t.Fatal(err)
	}
	c := &cappedLog{path: filepath.Join(dir, "subrouter.err.log"), free: 1 << 50}
	if c.file, err = os.OpenFile(c.path, os.O_WRONLY|os.O_CREATE|how, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.file.Close() })
	c.stderrLogCap = c.another()
	return c
}

// another is the cap of a further process on the same file: a supervisor and its workers share one.
func (c *cappedLog) another() *stderrLogCap {
	return &stderrLogCap{fd: int(c.file.Fd()), maxBytes: 1000, keep: 2, logger: slog.New(slog.NewTextHandler(&c.said, &slog.HandlerOptions{Level: slog.LevelError})),
		freeBytes: func(int) (int64, error) { return c.free, nil }}
}

func (c *cappedLog) write(t *testing.T, text string) {
	t.Helper()
	if _, err := io.WriteString(c.file, text); err != nil {
		t.Fatal(err)
	}
}

// holds checks the files of a folder: these and no others, with this text.
func holds(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != len(want) {
		t.Errorf("the folder has %v, %v; want %d files", entries, err, len(want))
	}
	for name, text := range want {
		if got := readFile(t, filepath.Join(dir, name)); got != text {
			t.Errorf("%s holds %d bytes, %.40q...; want %d, %.40q...", name, len(got), got, len(text), text)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func lines(what string, n int) string {
	var text strings.Builder
	for i := range n {
		fmt.Fprintf(&text, "%s %04d\n", what, i)
	}
	return text.String()
}

// Over the cap the file's text moves to .1, what was there moves on, and only so many copies are kept. Nothing is lost, and whoever has
// the file open writes on at its beginning, with no hole before it. Of several processes that share the file one does it, once.
func TestTheDaemonLogIsCappedInPlace(t *testing.T) {
	c := newCappedLog(t, os.O_APPEND)
	worker := c.another()
	for _, text := range []string{"first", "second", "third"} {
		c.write(t, lines(text, 100))
		held, err := os.Open(c.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Flock(int(held.Fd()), unix.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		if worker.tick(); readFile(t, c.path) != lines(text, 100) {
			t.Fatal("two processes cap the file at once")
		}
		held.Close()
		c.tick()
		worker.tick()
	}
	c.write(t, "after\n")
	holds(t, filepath.Dir(c.path), map[string]string{"subrouter.err.log": "after\n", "subrouter.err.log.1": lines("third", 100), "subrouter.err.log.2": lines("second", 100)})
	if c.said.Len() > 0 {
		t.Errorf("nothing was wrong, and an error is logged:\n%s", c.said.String())
	}
}

// Somebody moves the log by hand, or deletes it to free the disk, and another file takes its name. The daemon's own file is kept short
// wherever it is, or it grows on where nobody sees it, and the other one is not touched.
func TestTheDaemonLogIsCappedWhereverItIs(t *testing.T) {
	old, others := lines("old", 200), lines("others", 200)
	for _, to := range []string{"moved.log", "deleted"} {
		c := newCappedLog(t, os.O_APPEND)
		c.write(t, old)
		dir := filepath.Dir(c.path)
		if err := os.Rename(c.path, filepath.Join(dir, to)); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"subrouter.err.log": others, to: "after\n", to + ".1": old}
		if to == "deleted" {
			want = map[string]string{"subrouter.err.log": others}
			_ = os.Remove(filepath.Join(dir, to))
		}
		putFile(t, c.path, others)
		c.tick()
		c.write(t, "after\n")
		holds(t, dir, want)
		if info, err := c.file.Stat(); err != nil || info.Size() != int64(len("after\n")) {
			t.Errorf("%s: the daemon's own file has %d bytes, %v", to, info.Size(), err)
		}
	}
}

// It happened on a disk that was 98% full, with 930 MB of log. The copy leaves the daemon the space that its own files need: where the
// whole doesn't fit it keeps the newest part, from the start of a line, and where not even that fits the file stays whole. What a copy
// that was killed left behind goes in any case.
func TestTheDaemonLogOnAFullDisk(t *testing.T) {
	old := lines("line", 300) // of ten bytes each
	for _, c := range []struct {
		most, room int64
		from       int // where the copy begins, or nowhere
	}{{1000, 1500, 2000}, {995, 1500, 2010}, {1000, 500, -1}} {
		l := newCappedLog(t, os.O_APPEND)
		l.maxBytes, l.free = c.most, daemonLogFreeFloor+c.room
		l.write(t, old)
		putFile(t, l.path+".rotating", "a killed one's")
		l.tick()
		want := map[string]string{"subrouter.err.log": old}
		if c.from >= 0 {
			want = map[string]string{"subrouter.err.log": "", "subrouter.err.log.1": old[c.from:]}
		}
		holds(t, filepath.Dir(l.path), want)
	}
}

// Each try may copy hundreds of MB, so one that fails is not made again at each look, and it is said once, at a level that every
// setting writes. Once one went well all of that begins anew.
func TestACapThatFailsIsNotTriedAtEachLook(t *testing.T) {
	c, tries := newCappedLog(t, os.O_APPEND), 0
	c.write(t, lines("line", 200))
	c.freeBytes = func(int) (int64, error) { tries++; return c.free, nil }
	c.free = daemonLogFreeFloor
	for range 100 {
		c.tick()
	}
	if tries < 2 || tries > 20 {
		t.Errorf("%d tries at 100 looks", tries)
	}
	if said := c.said.String(); strings.Count(said, "\n") != 1 || !strings.Contains(said, "level=ERROR") {
		t.Errorf("of one problem it says:\n%s", said)
	}
	for c.free = 1 << 50; readFile(t, c.path) != "" && tries < 100; {
		c.tick()
	}
	c.free = daemonLogFreeFloor
	c.write(t, lines("next", 200))
	if c.tick(); strings.Count(c.said.String(), "\n") != 2 {
		t.Errorf("the same problem, back after a rotation that went well, is not met at once and said again:\n%s", c.said.String())
	}
}

// Under systemd the daemon's stderr is a socket of the journal. That is nothing to cap, and no error at each start.
func TestTheJournalIsNoFileToCap(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])
	if reason := (&stderrLogCap{fd: fds[0]}).ineligible(); reason != daemonLogNotAFile {
		t.Errorf("a socket is not capped because of %q", reason)
	}
}

// daemonLogChild runs main's configureDaemonLog in a child with this stderr, as launchd starts the daemon.
func daemonLogChild(t *testing.T, stderr *os.File, level string, env ...string) {
	t.Helper()
	child := exec.Command(os.Args[0])
	child.Env = append(append(os.Environ(), "SUBROUTER_TEST_DAEMON_LOG_CHILD=1", "SUBROUTER_LOG_MAX_MB=1", "SUBROUTER_LOG_LEVEL="+level), env...)
	child.Stderr = stderr
	if out, err := child.Output(); err != nil {
		t.Fatalf("the child at level %q: %v\n%s", level, err, out)
	}
}

// The whole, through a process: a file that is over the cap already when the daemon starts, its level, a level that is none, and a
// warning that comes again and again.
func TestDaemonLogUnderALaunchdStyleStderr(t *testing.T) {
	c := newCappedLog(t, os.O_APPEND)
	old := strings.Repeat("2026/09/28 23:03:14 INFO remote pool decision session=warm\n", 30000) // 1.7 MB
	c.write(t, old)
	was := 0
	runs := func(level string, has, hasNot []string) {
		t.Helper()
		daemonLogChild(t, c.file, level)
		text := readFile(t, c.path)[was:]
		was += len(text)
		for _, part := range has {
			if !strings.Contains(text, part) {
				t.Errorf("at level %q there is no %q:\n%s", level, part, text)
			}
		}
		for _, part := range hasNot {
			if strings.Contains(text, part) {
				t.Errorf("at level %q there is %q:\n%s", level, part, text)
			}
		}
	}
	const debug, info = "DEBUG child debug line", "INFO child info line"
	runs("debug", []string{debug, info, "INFO daemon log rotated"}, []string{"\x00"})
	runs("", []string{info, "WARN child warning", "times=2"}, []string{debug})
	runs("verbose", []string{info, "SUBROUTER_LOG_LEVEL is malformed; logging at info"}, []string{debug})
	if got := readFile(t, c.path+".1"); got != old {
		t.Errorf(".1 holds %d bytes; want the %d from before the start", len(got), len(old))
	}
}

// The 930 MB came while the daemon ran, so one look at its start is not enough.
func TestADaemonLogThatGrowsIsCappedAgain(t *testing.T) {
	c := newCappedLog(t, os.O_APPEND)
	c.write(t, "begun\n")
	daemonLogChild(t, c.file, "", "SUBROUTER_TEST_DAEMON_LOG_GROWS=1")
	if moved := readFile(t, c.path+".1"); !strings.Contains(moved, "a line of a busy day") {
		t.Fatalf("what grew over the cap is not in .1: %.80q", moved)
	}

	// Whoever turns the cap off wants the whole log, and 0 is no size that every log is over.
	whole := newCappedLog(t, os.O_APPEND)
	whole.write(t, "begun\n")
	daemonLogChild(t, whole.file, "", "SUBROUTER_LOG_MAX_MB=0")
	if _, err := os.Stat(whole.path + ".1"); err == nil || !strings.HasPrefix(readFile(t, whole.path), "begun\n") {
		t.Error("a log whose cap is turned off is moved away")
	}
}

// A file that the cap can't take on, as that of a shell's plain 2>, grows without end. That is said at every level, and so is the panic
// of a handler.
func TestDaemonLogNotCappedIsWrittenAtEveryLevel(t *testing.T) {
	c := newCappedLog(t, 0)
	daemonLogChild(t, c.file, "error")
	if got := readFile(t, c.path); !containsAll(got, "ERROR daemon log is not capped", "O_APPEND", "child panic") || strings.Contains(got, "child info line") {
		t.Fatalf("at the level of errors:\n%s", got)
	}
}

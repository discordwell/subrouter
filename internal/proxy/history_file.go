package proxy

import (
	"log/slog"
	"os"
	"sync"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// addToHistory adds to a file of JSON lines, for a person or a program that looks later. A file that has reached most becomes path.1, in
// place of the one that was there, so at most twice that is kept.
func addToHistory[T any](path string, most int64, lines ...T) {
	size, err := fsutil.AppendLines(path, lines)
	if err == nil && size >= most {
		err = os.Rename(path, path+".1")
	}
	if err != nil {
		slog.Warn("a history file cannot be written", "path", path, "error", err)
	}
}

// readHistory is what stands in such a file and in the one before it, the oldest line first.
func readHistory[T any](path string) (lines []T) {
	for _, part := range []string{path + ".1", path} {
		_ = fsutil.ReadLines(part, func(line T) { lines = append(lines, line) }) // there is none as long as nothing happened
	}
	return lines
}

// historyFile is one that no turn waits for: the lines are written beside the turn that they are about.
type historyFile[T any] struct {
	path string
	most int64

	mu      sync.Mutex
	waiting []T
	writing bool
}

// historyWaits is how many lines wait for a disk that does not answer. More are lost.
const historyWaits = 1024

func (h *historyFile[T]) add(line T) {
	if h == nil || h.path == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.waiting) >= historyWaits {
		return
	}
	if h.waiting = append(h.waiting, line); !h.writing {
		h.writing = true
		go h.write()
	}
}

func (h *historyFile[T]) write() {
	for {
		h.mu.Lock()
		lines := h.waiting
		h.waiting, h.writing = nil, len(lines) > 0
		h.mu.Unlock()
		if len(lines) == 0 {
			return
		}
		addToHistory(h.path, h.most, lines...)
	}
}

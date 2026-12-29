package proxy

import (
	"log/slog"
	"os"
	"sync"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// historyFile is a file of JSON lines that the daemon only adds to, for a person or a program that looks later. Nothing waits for the
// disk: the lines are written beside the turn that they are about. A file that has reached most becomes path.1, in place of the one
// that was there, so at most twice that is kept.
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
		size, err := fsutil.AppendLines(h.path, lines)
		if err == nil && size >= h.most {
			err = os.Rename(h.path, h.path+".1")
		}
		if err != nil {
			slog.Warn("a history file cannot be written", "path", h.path, "error", err)
		}
	}
}

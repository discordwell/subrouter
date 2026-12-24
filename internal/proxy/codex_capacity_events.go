package proxy

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// Codex capacity event log.
//
// Every "Selected model is at capacity" (and every other pre-output pool
// failure) the router sees is one event: each failed physical attempt, with
// the region and transport it went out on, and, once per request or
// websocket turn that hit one, whether the client still got served
// (absorbed) or got the failure (client_visible). Events append to a JSONL
// file next to the session store, rotated by size.

const (
	codexCapacityOutcomeAttempt       = "attempt_failed"
	codexCapacityOutcomeAbsorbed      = "absorbed"
	codexCapacityOutcomeClientVisible = "client_visible"
	// codexCapacityOutcomeFailedOther is a request that hit capacity and then
	// ended in some other error (quota, auth, transport).
	codexCapacityOutcomeFailedOther = "failed_other"

	codexCapacityEventsMaxBytes = 32 << 20
	codexCapacityEventsKeep     = 4
)

// CodexCapacityEvent is one line of codex-capacity-events.jsonl.
type CodexCapacityEvent struct {
	Time      time.Time `json:"time"`
	Transport string    `json:"transport"`
	Region    string    `json:"region,omitempty"`
	Account   string    `json:"account,omitempty"`
	Model     string    `json:"model,omitempty"`
	Tier      string    `json:"tier,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Agent     string    `json:"agent,omitempty"`
	Session   string    `json:"session,omitempty"`
	Outcome   string    `json:"outcome"`
	// Attempts is the request's capacity failures, on absorbed and
	// client_visible events.
	Attempts int `json:"attempts,omitempty"`
}

type codexCapacityEventLog struct {
	mu   sync.Mutex
	path string
	file *os.File
	size int64
}

func newCodexCapacityEventLog(path string) *codexCapacityEventLog {
	return &codexCapacityEventLog{path: path}
}

func (s *Server) recordCodexCapacityEvent(event CodexCapacityEvent) {
	if s == nil || s.codexCapacityEvents == nil {
		return
	}
	s.codexCapacityEvents.record(event)
}

func (l *codexCapacityEventLog) record(event CodexCapacityEvent) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if event.Time.IsZero() {
		event.Time = time.Now().UTC()
	}
	l.appendLocked(event)
}

func (l *codexCapacityEventLog) appendLocked(event CodexCapacityEvent) {
	if l.path == "" {
		return
	}
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	line = append(line, '\n')
	if l.file == nil {
		file, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		info, err := file.Stat()
		if err == nil {
			l.size = info.Size()
		}
		l.file = file
	}
	if l.size+int64(len(line)) > codexCapacityEventsMaxBytes {
		l.rotateLocked()
		if l.file == nil {
			return
		}
	}
	n, _ := l.file.Write(line)
	l.size += int64(n)
}

func (l *codexCapacityEventLog) rotateLocked() {
	_ = l.file.Close()
	l.file = nil
	for index := codexCapacityEventsKeep - 1; index >= 1; index-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", l.path, index), fmt.Sprintf("%s.%d", l.path, index+1))
	}
	_ = os.Rename(l.path, l.path+".1")
	_ = os.Remove(fmt.Sprintf("%s.%d", l.path, codexCapacityEventsKeep+1))
	file, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	l.file, l.size = file, 0
}

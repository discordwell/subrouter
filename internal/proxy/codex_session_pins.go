package proxy

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
)

// azureCodexSticky pins a Codex session to an Azure endpoint. Prompt caching is
// per-deployment and keyed on an identical prefix, so a session that has fallen
// back must keep going to the same place: alternating providers turn by turn
// re-uploads the whole conversation as a cache miss every time.
type azureCodexSticky struct {
	mu      sync.Mutex
	entries map[string]azureCodexStickyEntry
	now     func() time.Time
	// path persists the pins. Empty keeps them in memory only.
	path string
}

type azureCodexStickyEntry struct {
	endpoint  int
	expiresAt time.Time
	// refused: no plan had room for the turn that comes next (refuse).
	refused bool
}

func newAzureCodexSticky() *azureCodexSticky {
	return &azureCodexSticky{entries: map[string]azureCodexStickyEntry{}}
}

// newPersistentAzureCodexSticky restores pins written by an earlier process. A
// missing or unreadable file is not an error: pins are an optimisation, and the
// worst case without them is one repaired turn.
func newPersistentAzureCodexSticky(path string) *azureCodexSticky {
	sticky := &azureCodexSticky{entries: map[string]azureCodexStickyEntry{}, path: strings.TrimSpace(path)}
	if sticky.path == "" {
		return sticky
	}
	raw, err := os.ReadFile(sticky.path)
	if err != nil {
		return sticky
	}
	var stored map[string]azureCodexStoredPin
	if json.Unmarshal(raw, &stored) != nil {
		return sticky
	}
	now := sticky.clock()
	for key, pin := range stored {
		expiry, err := time.Parse(time.RFC3339, pin.ExpiresAt)
		if err != nil || !expiry.After(now) {
			continue
		}
		sticky.entries[key] = azureCodexStickyEntry{endpoint: pin.Endpoint, expiresAt: expiry}
	}
	return sticky
}

// azureCodexStoredPin is one pin on disk.
type azureCodexStoredPin struct {
	Endpoint  int    `json:"endpoint"`
	ExpiresAt string `json:"expires_at"`
}

// persistLocked writes the live pins. Callers hold the lock. The file is small
// (one line per active thread) and rewritten whole, so a crash mid-write leaves
// either the old set or the new one.
func (s *azureCodexSticky) persistLocked() {
	if s.path == "" {
		return
	}
	stored := make(map[string]azureCodexStoredPin, len(s.entries))
	for key, entry := range s.entries {
		stored[key] = azureCodexStoredPin{Endpoint: entry.endpoint, ExpiresAt: entry.expiresAt.UTC().Format(time.RFC3339)}
	}
	encoded, err := json.Marshal(stored)
	if err != nil {
		return
	}
	temp := s.path + ".tmp"
	if os.WriteFile(temp, encoded, 0o600) != nil {
		return
	}
	_ = os.Rename(temp, s.path)
}

func (s *azureCodexSticky) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// lookup returns the pinned endpoint index for a session and extends the pin,
// because the pin exists to keep a live conversation on one cache.
func (s *azureCodexSticky) lookup(key string) (int, bool) {
	if s == nil || key == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return 0, false
	}
	now := s.clock()
	if !entry.expiresAt.After(now) {
		delete(s.entries, key)
		return 0, false
	}
	entry.expiresAt = now.Add(azureCodexStickyTTL)
	s.entries[key] = entry
	return entry.endpoint, true
}

// refuse says of the chat with this key that no plan had room for the turn that it sends once more now.
func (s *azureCodexSticky) refuse(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.entries[key]; ok {
		entry.refused = true
		s.entries[key] = entry
	}
}

// last is where the chat with this key was answered last, and whether the plans have refused the turn that comes now. A chat that is
// back on a plan is forgotten in time: a look alone does not count as use.
func (s *azureCodexSticky) last(key string) (endpoint int, refused, known bool) {
	if s == nil {
		return 0, false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, known := s.entries[key]
	return entry.endpoint, entry.refused, known && entry.expiresAt.After(s.clock())
}

func (s *azureCodexSticky) pin(key string, endpoint int) {
	if s == nil || key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	s.sweepLocked(now)
	s.entries[key] = azureCodexStickyEntry{endpoint: endpoint, expiresAt: now.Add(azureCodexStickyTTL)}
	s.persistLocked()
}

func (s *azureCodexSticky) unpin(key string) {
	if s == nil || key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[key]; !ok {
		return
	}
	delete(s.entries, key)
	s.persistLocked()
}

// sweepLocked drops expired pins. Sessions end without telling the proxy, so
// without this the map grows for the life of the process.
func (s *azureCodexSticky) sweepLocked(now time.Time) {
	for key, entry := range s.entries {
		if !entry.expiresAt.After(now) {
			delete(s.entries, key)
		}
	}
}

func azureCodexSessionKeyFor(agentType, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	return agentType + "\x00" + sessionID
}

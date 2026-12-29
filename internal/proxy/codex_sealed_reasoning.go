package proxy

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// azureCodexFieldMemory remembers which request fields an Azure deployment has
// rejected. Without it, every turn of a long Codex session pays for the same
// discovery twice: Codex re-sends the field, Azure refuses it, and the whole
// conversation is uploaded a second time before the retry succeeds. The memory
// expires so an Azure model upgrade that starts accepting a field is picked up
// on its own.
type azureCodexFieldMemory struct {
	mu     sync.Mutex
	fields map[string]map[string]time.Time
	now    func() time.Time
}

// azureCodexFieldMemoryTTL is how long a rejection is trusted. Long enough that
// a busy session never rediscovers it, short enough that an Azure model upgrade
// takes effect the same day.
const azureCodexFieldMemoryTTL = 6 * time.Hour

func newAzureCodexFieldMemory() *azureCodexFieldMemory {
	return &azureCodexFieldMemory{fields: map[string]map[string]time.Time{}}
}

func (m *azureCodexFieldMemory) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func azureCodexFieldMemoryKey(endpoint, deployment string) string {
	return endpoint + "\x00" + deployment
}

// remember records that this deployment refused this field.
func (m *azureCodexFieldMemory) remember(key, field string) {
	if m == nil || key == "" || field == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	for existingKey, fields := range m.fields {
		for existingField, expiry := range fields {
			if !expiry.After(now) {
				delete(fields, existingField)
			}
		}
		if len(fields) == 0 {
			delete(m.fields, existingKey)
		}
	}
	if m.fields[key] == nil {
		m.fields[key] = map[string]time.Time{}
	}
	m.fields[key][field] = now.Add(azureCodexFieldMemoryTTL)
}

// known lists the still-trusted rejections for a deployment.
func (m *azureCodexFieldMemory) known(key string) []string {
	if m == nil || key == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	fields := m.fields[key]
	if len(fields) == 0 {
		return nil
	}
	now := m.clock()
	known := make([]string, 0, len(fields))
	for field, expiry := range fields {
		if !expiry.After(now) {
			delete(fields, field)
			continue
		}
		known = append(known, field)
	}
	sort.Strings(known)
	return known
}

// azureCodexEncryptedContentRejected reports whether Azure refused the request
// because it cannot decrypt reasoning items the conversation carries.
//
// Codex asks for reasoning.encrypted_content and replays those items on every
// later turn. The blobs are sealed by the provider that produced them, so a
// conversation that starts on the ChatGPT pool and then falls back to Azure
// hands Azure ciphertext it has no key for. That is the exact situation the
// fallback exists to survive, and it arrives as a 400 with a null param, so the
// field-dropping retry cannot help.
func azureCodexEncryptedContentRejected(body []byte) bool {
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	if payload.Error.Code == "invalid_encrypted_content" {
		return true
	}
	return strings.Contains(strings.ToLower(payload.Error.Message), "encrypted content")
}

// azureCodexStripEncryptedReasoning removes every sealed blob from the request,
// whatever item carries it. The turn loses the model's own earlier reasoning
// and any compacted history, which costs some continuity, and keeps the user's
// messages and tool results, which is what the answer actually depends on.
// Returns false when there was nothing to strip, so the caller does not retry
// an identical request.
func azureCodexStripEncryptedReasoning(payload map[string]json.RawMessage) bool {
	raw, ok := payload["input"]
	if !ok {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	kept := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		var fields map[string]json.RawMessage
		if json.Unmarshal(item, &fields) != nil {
			kept = append(kept, item)
			continue
		}
		// Any item type may carry a sealed blob, not only reasoning: Codex also
		// replays compaction items ("cmp_..."), and a provider that cannot read
		// one cannot read the other. Keying this on the item type left those
		// behind and the retry resent an identical body.
		if _, sealed := fields["encrypted_content"]; !sealed {
			kept = append(kept, item)
			continue
		}
		changed = true
		// An item whose only payload was the sealed blob has nothing left to
		// send; keeping an empty shell invites a different rejection.
		delete(fields, "encrypted_content")
		if azureCodexSealedItemIsEmpty(fields) {
			continue
		}
		rebuilt, err := json.Marshal(fields)
		if err != nil {
			return false
		}
		kept = append(kept, rebuilt)
	}
	if !changed {
		return false
	}
	rebuilt, err := json.Marshal(kept)
	if err != nil {
		return false
	}
	payload["input"] = rebuilt
	return true
}

// azureCodexSplitIndex splits "input[39]" into its name and index.
func azureCodexSplitIndex(name string) (string, int, bool) {
	open := strings.IndexByte(name, '[')
	if open <= 0 || !strings.HasSuffix(name, "]") {
		return name, 0, false
	}
	index, err := strconv.Atoi(name[open+1 : len(name)-1])
	if err != nil || index < 0 {
		return name, 0, false
	}
	return name[:open], index, true
}

// azureCodexSealedItemIsEmpty reports whether an item carries no visible
// content once its sealed blob is gone.
func azureCodexSealedItemIsEmpty(fields map[string]json.RawMessage) bool {
	for _, field := range []string{"summary", "content", "text", "output"} {
		raw, ok := fields[field]
		if !ok {
			continue
		}
		var entries []json.RawMessage
		if json.Unmarshal(raw, &entries) == nil && len(entries) > 0 {
			return false
		}
	}
	return true
}

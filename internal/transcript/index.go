package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Summary struct {
	AgentType    string `json:"agent_type"`
	SessionID    string `json:"session_id"`
	EventCount   int    `json:"event_count"`
	TotalBytes   int64  `json:"total_bytes"`
	Usage        Usage  `json:"usage"`
	FirstEventAt string `json:"first_event_at,omitempty"`
	LastEventAt  string `json:"last_event_at,omitempty"`
	User         string `json:"user,omitempty"`
	Account      string `json:"account,omitempty"`
	HasBodies    bool   `json:"has_bodies"`
	SizeBytes    int64  `json:"size_bytes"`
	// CutLines are lines that a crash or a full disk cut off.
	CutLines int `json:"cut_lines,omitempty"`
}

type SanitizedEvent struct {
	Timestamp string         `json:"timestamp"`
	Type      string         `json:"type"`
	Payload   map[string]any `json:"payload"`
}

func (r *Recorder) Dir() string {
	if r == nil {
		return ""
	}
	return r.dir
}

// readFile goes through a saved file. body is what an event completes: its own, or the pieces of a stream put together, and nil
// for one that completes none. A line that a crash or a full disk cut off holds no event, and the ones after it do: the recorder
// ends such a line before it goes on (appender.writeFile).
func readFile(path string, visit func(event Event, body []byte)) (cut int, err error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	chunks := bodyChunkAccumulator{}
	reader := bufio.NewReaderSize(file, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var event Event
			if json.Unmarshal(line, &event) != nil {
				cut++
			} else {
				body, _ := chunks.bodyFromEvent(event)
				visit(event, body)
			}
		}
		if errors.Is(err, io.EOF) {
			return cut, nil
		}
		if err != nil {
			return cut, err
		}
	}
}

// eachFile visits the saved files below dir. One that cannot be read hides no other.
func eachFile(dir string, visit func(root, path string) error) error {
	if dir = strings.TrimSpace(dir); dir == "" {
		return nil
	}
	root := filepath.Join(dir, "by-agent")
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".jsonl" {
			return err
		}
		if err := visit(root, path); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("a saved transcript cannot be read; the others are shown", "path", path, "error", err)
		}
		return nil
	})
}

func ListSummaries(dir string) ([]Summary, error) {
	var summaries []Summary
	err := eachFile(dir, func(root, path string) error {
		summary, err := summarizeFile(root, path)
		if err == nil {
			summaries = append(summaries, summary)
		}
		return err
	})
	sort.Slice(summaries, func(i, j int) bool {
		left := summaries[i].LastEventAt
		right := summaries[j].LastEventAt
		if left == right {
			return summaries[i].SessionID < summaries[j].SessionID
		}
		return left > right
	})
	return summaries, err
}

func ReadSanitizedSession(dir, agentType, sessionID string) ([]SanitizedEvent, error) {
	var events []SanitizedEvent
	_, err := readFile(SessionPath(dir, agentType, sessionID), func(event Event, _ []byte) {
		events = append(events, SanitizedEvent{
			Timestamp: event.Timestamp,
			Type:      event.Type,
			Payload:   sanitizePayload(event.Payload),
		})
	})
	return events, err
}

func SessionPath(dir, agentType, sessionID string) string {
	agent := safeFilename(normalizeAgentType(agentType))
	base := BaseSessionID(sessionID)
	return filepath.Join(dir, "by-agent", agent, "by-session", safeFilename(base)+".jsonl")
}

func summarizeFile(root, path string) (Summary, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Summary{}, err
	}

	rel, err := filepath.Rel(root, path)
	if err != nil {
		return Summary{}, err
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	summary := Summary{SizeBytes: info.Size()}
	if len(parts) >= 3 {
		summary.AgentType = parts[0]
	}
	summary.SessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")

	summary.CutLines, err = readFile(path, func(event Event, body []byte) {
		applyEvent(&summary, event)
		if usage, _, ok := usageOf(event, body); ok {
			summary.Usage.add(usage)
		}
	})
	return summary, err
}

func applyEvent(summary *Summary, event Event) {
	summary.EventCount++
	if event.Timestamp != "" {
		if summary.FirstEventAt == "" || timestampLess(event.Timestamp, summary.FirstEventAt) {
			summary.FirstEventAt = event.Timestamp
		}
		if summary.LastEventAt == "" || timestampLess(summary.LastEventAt, event.Timestamp) {
			summary.LastEventAt = event.Timestamp
		}
	}

	if agent, ok := stringValue(event.Payload["agent_type"]); ok && summary.AgentType == "" {
		summary.AgentType = agent
	}
	if session, ok := stringValue(event.Payload["agent_session_id"]); ok && summary.SessionID == "" {
		summary.SessionID = session
	}
	if user, ok := eventUser(event.Payload); ok && summary.User == "" {
		summary.User = user
	}
	if account, ok := stringValue(event.Payload["account"]); ok && summary.Account == "" {
		summary.Account = account
	}
	if bytesValue, ok := numericValue(event.Payload["bytes"]); ok {
		summary.TotalBytes += bytesValue
	}
	if _, ok := event.Payload["body_base64"]; ok {
		summary.HasBodies = true
	}
	if boolField(event.Payload, "body_chunked") || boolField(event.Payload, "body_chunk") {
		summary.HasBodies = true
	}
}

func sanitizePayload(payload map[string]any) map[string]any {
	out := make(map[string]any, len(payload)+1)
	for key, value := range payload {
		if key == "body_base64" {
			out["body_base64_redacted"] = true
			continue
		}
		out[key] = value
	}
	return out
}

func timestampLess(left, right string) bool {
	leftTime, leftErr := time.Parse(time.RFC3339Nano, left)
	rightTime, rightErr := time.Parse(time.RFC3339Nano, right)
	if leftErr == nil && rightErr == nil {
		return leftTime.Before(rightTime)
	}
	return left < right
}

func stringValue(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok && text != ""
}

func numericValue(value any) (int64, bool) {
	switch v := value.(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	default:
		return 0, false
	}
}

// eventUser is the user a meta event names. Transcripts written before 2026-08-27 carry the email as
// "user"; later ones carry only "user_hash" (the proxy's userEmailHash), shown as "user:<hash>" so
// analytics can still group by person without the address.
func eventUser(payload map[string]any) (string, bool) {
	if user, ok := stringValue(payload["user"]); ok {
		return user, true
	}
	if hash, ok := stringValue(payload["user_hash"]); ok {
		return "user:" + hash, true
	}
	return "", false
}

package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// testRecorderOptions never flushes on its own, so a test controls exactly
// when buffered events reach disk.
var testRecorderOptions = recorderOptions{
	maxOpenFiles:     256,
	flushBytes:       1 << 30,
	flushInterval:    time.Hour,
	idleTicks:        1 << 30,
	maxBufferedBytes: 64 << 20,
	manualFlush:      true,
}

func TestRecorderConcurrentSessionsWriteCompleteOrderedLines(t *testing.T) {
	dir := t.TempDir()
	// A small LRU, a small flush threshold, and a short interval exercise
	// eviction, size-triggered flushes, and ticks while writers are running.
	recorder := newRecorder(dir, recorderOptions{
		maxOpenFiles:     6,
		flushBytes:       8 << 10,
		flushInterval:    5 * time.Millisecond,
		idleTicks:        3,
		maxBufferedBytes: 64 << 20,
	})

	const sessions = 12
	const writersPerSession = 4
	const eventsPerWriter = 60
	// Dashboard reads call Flush while the flusher runs.
	stopFlushing := make(chan struct{})
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		for {
			select {
			case <-stopFlushing:
				return
			default:
				_ = recorder.Flush()
			}
		}
	}()
	var wg sync.WaitGroup
	for s := 0; s < sessions; s++ {
		for w := 0; w < writersPerSession; w++ {
			wg.Add(1)
			go func(s, w int) {
				defer wg.Done()
				sessionID := fmt.Sprintf("session-%02d", s)
				streamID := fmt.Sprintf("writer-%d", w)
				for i := 0; i < eventsPerWriter; i++ {
					body := bytes.Repeat([]byte{byte('a' + w)}, 100+i%400)
					recorder.RecordPayloadChunk("codex", sessionID, "http_body", "upstream_to_client", streamID, i, 0, body, nil)
				}
			}(s, w)
		}
	}
	wg.Wait()
	close(stopFlushing)
	<-flushed
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	if got := recorder.DroppedEvents(); got != 0 {
		t.Fatalf("dropped %d events", got)
	}

	for s := 0; s < sessions; s++ {
		path := recorder.PathForSession("codex", fmt.Sprintf("session-%02d", s))
		next := map[string]int{}
		for _, event := range readEvents(t, path) {
			streamID := event.Payload["stream_id"].(string)
			index := int(event.Payload["chunk_index"].(float64))
			if index != next[streamID] {
				t.Fatalf("%s: %s chunk %d out of order, want %d", path, streamID, index, next[streamID])
			}
			next[streamID]++
		}
		for w := 0; w < writersPerSession; w++ {
			if got := next[fmt.Sprintf("writer-%d", w)]; got != eventsPerWriter {
				t.Fatalf("%s: writer-%d has %d events, want %d", path, w, got, eventsPerWriter)
			}
		}
	}
}

func TestRecorderCloseFlushesBufferedEvents(t *testing.T) {
	dir := t.TempDir()
	recorder := newRecorder(dir, testRecorderOptions)
	for i := 0; i < 10; i++ {
		recorder.RecordMeta("claude", fmt.Sprintf("s%d:0", i%3), map[string]any{"i": i})
	}
	path := recorder.PathForSession("claude", "s0")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("events reached disk before any flush: %v", err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	total := 0
	for i := 0; i < 3; i++ {
		total += len(readEvents(t, recorder.PathForSession("claude", fmt.Sprintf("s%d", i))))
	}
	if total != 10 {
		t.Fatalf("after Close found %d events, want 10", total)
	}

	// Late writers after Close still reach disk, synchronously and in order.
	recorder.RecordMeta("claude", "s0:0", map[string]any{"i": "late"})
	events := readEvents(t, path)
	if got := events[len(events)-1].Payload["i"]; got != "late" {
		t.Fatalf("last event after Close = %v, want late", got)
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestRecorderLRUEvictionFlushesAndReopens(t *testing.T) {
	dir := t.TempDir()
	opts := testRecorderOptions
	opts.maxOpenFiles = 2
	recorder := newRecorder(dir, opts)
	defer recorder.Close()

	recorder.RecordMeta("codex", "a", map[string]any{"n": 1})
	recorder.RecordMeta("codex", "b", map[string]any{"n": 1})
	recorder.RecordMeta("codex", "c", map[string]any{"n": 1}) // evicts a
	recorder.mu.Lock()
	_, live := recorder.appenders[recorder.PathForSession("codex", "a")]
	open := recorder.lru.Len()
	recorder.mu.Unlock()
	if live || open != 2 {
		t.Fatalf("after eviction: a live=%v, open=%d, want false and 2", live, open)
	}

	// Writing a again before the evicted appender is flushed must keep order:
	// the new appender finishes the old one before its own first write, even
	// when it is flushed first, as when the flusher's tick races Flush.
	recorder.RecordMeta("codex", "a", map[string]any{"n": 2})
	recorder.mu.Lock()
	successor := recorder.appenders[recorder.PathForSession("codex", "a")]
	recorder.mu.Unlock()
	successor.ioMu.Lock()
	err := recorder.flushLocked(successor)
	successor.ioMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	var got []float64
	for _, event := range readEvents(t, recorder.PathForSession("codex", "a")) {
		got = append(got, event.Payload["n"].(float64))
	}
	if fmt.Sprint(got) != "[1 2]" {
		t.Fatalf("a events = %v, want [1 2]", got)
	}
}

func TestRecorderIdleFilesCloseAndFlusherStops(t *testing.T) {
	dir := t.TempDir()
	recorder := newRecorder(dir, recorderOptions{
		maxOpenFiles:     8,
		flushBytes:       1 << 20,
		flushInterval:    time.Millisecond,
		idleTicks:        2,
		maxBufferedBytes: 1 << 20,
	})
	recorder.RecordMeta("codex", "idle", nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		recorder.mu.Lock()
		running, open := recorder.running, len(recorder.appenders)
		recorder.mu.Unlock()
		if !running && open == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("flusher still running=%v with %d open files", running, open)
		}
		time.Sleep(time.Millisecond)
	}
	if n := len(readEvents(t, recorder.PathForSession("codex", "idle"))); n != 1 {
		t.Fatalf("idle session has %d events, want 1", n)
	}
	// A write after the flusher exited starts it again.
	recorder.RecordMeta("codex", "idle", nil)
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	if n := len(readEvents(t, recorder.PathForSession("codex", "idle"))); n != 2 {
		t.Fatalf("idle session has %d events, want 2", n)
	}
}

// The syncers archive and delete transcript files, then prune empty
// directories, while the recorder may still hold the file open.
func TestRecorderReopensFileRemovedBySync(t *testing.T) {
	dir := t.TempDir()
	recorder := newRecorder(dir, testRecorderOptions)
	defer recorder.Close()
	path := recorder.PathForSession("codex", "archived")

	recorder.RecordMeta("codex", "archived", map[string]any{"n": 1})
	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	pruneEmptyDirs(dir)
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("session directory survived pruning: %v", err)
	}

	recorder.RecordMeta("codex", "archived", map[string]any{"n": 2})
	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	events := readEvents(t, path)
	if len(events) != 1 || events[0].Payload["n"].(float64) != 2 {
		t.Fatalf("recreated file events = %+v, want only n=2", events)
	}
	assertMode(t, path, 0o600)
	assertMode(t, filepath.Dir(path), 0o700|os.ModeDir)
}

func TestRecorderDropsWhenBufferFull(t *testing.T) {
	dir := t.TempDir()
	opts := testRecorderOptions
	opts.maxBufferedBytes = 4 << 10
	recorder := newRecorder(dir, opts)

	// Each event is about 1.6 KiB, so two fit under the 4 KiB cap.
	body := bytes.Repeat([]byte("x"), 1<<10)
	for i := 0; i < 20; i++ {
		recorder.RecordPayload("codex", "full", "http_body", "client_to_upstream", body, nil)
	}
	dropped := recorder.DroppedEvents()
	if dropped != 18 {
		t.Fatalf("dropped %d of 20 events, want 18", dropped)
	}
	if got := recorder.buffered.Load(); got > opts.maxBufferedBytes {
		t.Fatalf("buffered %d bytes, cap %d", got, opts.maxBufferedBytes)
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int64(len(readEvents(t, recorder.PathForSession("codex", "full")))); got != 20-dropped {
		t.Fatalf("wrote %d events, want %d", got, 20-dropped)
	}
	if got := recorder.buffered.Load(); got != 0 {
		t.Fatalf("buffered %d bytes after Close, want 0", got)
	}
}

func TestRecordersShareProcessBufferBudget(t *testing.T) {
	budget := &bufferBudget{max: 4 << 10}
	opts := testRecorderOptions
	opts.budget = budget
	first := newRecorder(t.TempDir(), opts)
	second := newRecorder(t.TempDir(), opts)

	body := bytes.Repeat([]byte("x"), 1<<10)
	first.RecordPayload("codex", "s", "http_body", "client_to_upstream", body, nil)
	first.RecordPayload("codex", "s", "http_body", "client_to_upstream", body, nil)
	second.RecordPayload("codex", "s", "http_body", "client_to_upstream", body, nil)
	if got := second.DroppedEvents(); got != 1 {
		t.Fatalf("second recorder dropped %d events, want 1 once the shared budget is spent", got)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second.RecordPayload("codex", "s", "http_body", "client_to_upstream", body, nil)
	if got := second.DroppedEvents(); got != 1 {
		t.Fatalf("second recorder dropped %d events after the first flushed, want 1", got)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if got := budget.used.Load(); got != 0 {
		t.Fatalf("budget holds %d bytes after both recorders closed", got)
	}
}

func relSessionPath(agentType, sessionID string) string {
	return filepath.Join("by-agent", safeFilename(normalizeAgentType(agentType)), "by-session", safeFilename(BaseSessionID(sessionID))+".jsonl")
}

func readEvents(t *testing.T, path string) []Event {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var events []Event
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("%s: malformed line %q: %v", path, scanner.Text(), err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode() & (os.ModeDir | os.ModePerm); got != want {
		t.Fatalf("%s mode = %v, want %v", path, got, want)
	}
}

// A crash or a full disk cuts a line off. Until 2026-12-29 one such line hid every session of the folder, and the dashboard.
func TestACutLineHidesNoSession(t *testing.T) {
	dir := t.TempDir()
	path := SessionPath(dir, "codex", "torn")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"timestamp":"t","type":"x","payload":{}}`+"\n"+`{"timestamp":"t","ty`), 0o600); err != nil {
		t.Fatal(err)
	}
	recorder := NewRecorder(dir)
	for _, session := range []string{"torn", "whole"} { // the recorder ends the cut line and goes on
		recorder.RecordPayload("codex", session, "http_body", "upstream_to_client", []byte(`{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`), nil)
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	cut := map[string]int{}
	summaries, err := ListSummaries(dir)
	for _, summary := range summaries {
		cut[summary.SessionID] = summary.CutLines
	}
	if err != nil || len(cut) != 2 || cut["torn"] != 1 || cut["whole"] != 0 {
		t.Errorf("sessions with their cut lines: %v (%v)", cut, err)
	}
	if analytics, err := Analyze(dir); err != nil || analytics.Totals.Requests != 2 {
		t.Errorf("the dashboard counts %d requests (%v), want 2", analytics.Totals.Requests, err)
	}
	if events, err := ReadRawSession(dir, "codex", "torn"); err != nil || len(events) != 2 {
		t.Errorf("the session shows %d events (%v), want 2", len(events), err)
	}
}

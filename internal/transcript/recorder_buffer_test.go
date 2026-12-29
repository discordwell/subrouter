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

// More chats than files that may be open: each chat's lines stay in their order, whichever file is closed and opened again, and
// whenever they are written out.
func TestTheLinesOfAChatKeepTheirOrder(t *testing.T) {
	opts := testRecorderOptions
	opts.maxOpenFiles = 2
	recorder := newRecorder(t.TempDir(), opts)
	chats, done := []string{"a", "b", "c"}, make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			_ = recorder.Flush()
		}
	}()
	for n := range 100 {
		for _, chat := range chats {
			recorder.RecordMeta("codex", chat, map[string]any{"n": n})
		}
	}
	<-done
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	for _, chat := range chats {
		events := readEvents(t, recorder.PathForSession("codex", chat))
		if len(events) != 100 {
			t.Errorf("chat %s has %d lines, want 100", chat, len(events))
		}
		for n, event := range events {
			if event.Payload["n"].(float64) != float64(n) {
				t.Fatalf("line %d of chat %s is %v", n, chat, event.Payload["n"])
			}
		}
	}
}

// A chat that pauses is on the disk soon, and goes on in the same file.
func TestAChatThatPausesIsWrittenOutAndGoesOn(t *testing.T) {
	recorder := newRecorder(t.TempDir(), recorderOptions{
		maxOpenFiles: 8, flushBytes: 1 << 20, flushInterval: time.Millisecond, idleTicks: 2, maxBufferedBytes: 1 << 20,
	})
	path := recorder.PathForSession("codex", "chat")
	for turn := 1; turn <= 3; turn++ {
		recorder.RecordMeta("codex", "chat", nil)
		for until := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) { // long enough to close the file
			if _, err := os.Stat(path); err == nil && len(readEvents(t, path)) == turn {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("line %d is not on the disk", turn)
			}
		}
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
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

// A disk that takes nothing costs lines and never a turn: what does not fit is dropped and counted, and the rest is written.
func TestWhatDoesNotFitIsDroppedAndCounted(t *testing.T) {
	const lines = 20
	opts := testRecorderOptions // writes nothing out by itself
	opts.maxBufferedBytes = 4 << 10
	recorder := newRecorder(t.TempDir(), opts)
	for range lines {
		recorder.RecordPayload("codex", "full", "http_body", "client_to_upstream", bytes.Repeat([]byte("x"), 1<<10), nil)
	}
	dropped := int(recorder.DroppedEvents())
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	if written := len(readEvents(t, recorder.PathForSession("codex", "full"))); written == 0 || dropped == 0 || written+dropped != lines {
		t.Errorf("%d lines are written and %d counted as dropped, of %d", written, dropped, lines)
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

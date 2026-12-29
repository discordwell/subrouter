package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

// More chats than files that may be open, some of them too long to wait in memory, and a dashboard that reads meanwhile: each
// chat's lines are whole and in their order, also those that come after the end, and whether the recorder writes them out by itself
// or only when somebody reads.
func TestTheLinesOfAChatKeepTheirOrder(t *testing.T) {
	const chats, beside, lines = 12, 4, 60 // some turns of a chat run beside each other, and each has its order
	alone := testRecorderOptions
	alone.maxOpenFiles = 2
	for _, opts := range []recorderOptions{alone, {maxOpenFiles: 6, flushBytes: 8 << 10, flushInterval: 5 * time.Millisecond, idleTicks: 3, maxBufferedBytes: 64 << 20}} {
		recorder := newRecorder(t.TempDir(), opts)
		var writers, reader sync.WaitGroup
		done := make(chan struct{})
		reader.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					_ = recorder.Flush()
				}
			}
		})
		name := func(chat int) string { return string(rune('a' + chat)) }
		write := func(turn, n int) {
			recorder.RecordMeta("codex", name(turn%chats), map[string]any{"turn": turn / chats, "n": n, "text": strings.Repeat("x", 10*n)})
		}
		if opts.manualFlush { // the chats take turns, and each line opens a file anew
			writers.Go(func() {
				for n := range lines {
					for turn := range chats * beside {
						write(turn, n)
					}
				}
			})
		}
		for turn := range chats * beside {
			if !opts.manualFlush {
				writers.Go(func() {
					for n := range lines {
						write(turn, n)
					}
				})
			}
		}
		writers.Wait()
		close(done)
		reader.Wait()
		for chat := range chats {
			write(chat, lines) // nobody writes it out before the end
		}
		if err := recorder.Close(); err != nil {
			t.Fatal(err)
		}
		for chat := range chats {
			write(chat, lines+1)
			var next [beside]int
			for _, event := range readEvents(t, recorder.PathForSession("codex", name(chat))) {
				turn, n := int(event.Payload["turn"].(float64)), int(event.Payload["n"].(float64))
				if n != next[turn] {
					t.Fatalf("chat %s goes on with line %d of a turn after line %d", name(chat), n, next[turn]-1)
				}
				next[turn]++
			}
			if next != [beside]int{lines + 2, lines, lines, lines} {
				t.Errorf("chat %s has %v lines of its turns, want %d of each and two more of the first", name(chat), next, lines)
			}
		}
		if err := recorder.Close(); err != nil { // whoever ends the daemon may do so twice
			t.Error(err)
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

// The copier deletes a file that is in the cloud, and its folder, while the recorder has it open. The chat goes on in a new one.
func TestAChatGoesOnAfterItsFileWasDeleted(t *testing.T) {
	dir := t.TempDir()
	recorder := newRecorder(dir, testRecorderOptions)
	defer recorder.Close()
	path := recorder.PathForSession("codex", "chat")
	for n := range 2 {
		recorder.RecordMeta("codex", "chat", map[string]any{"n": n})
		if err := recorder.Flush(); err != nil {
			t.Fatal(err)
		}
		if events := readEvents(t, path); len(events) != 1 || events[0].Payload["n"].(float64) != float64(n) {
			t.Fatalf("after line %d the file holds %+v", n, events)
		}
		for name, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
			if info, err := os.Stat(name); err != nil || info.Mode().Perm() != mode {
				t.Errorf("others can read %s: %v (%v)", name, info.Mode(), err)
			}
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		pruneEmptyDirs(dir)
	}
}

// A disk that takes nothing costs lines and never a turn: what does not fit is dropped and counted, and the rest is written. A
// tenant's recorder has no memory of its own for that, or a thousand tenants would take a thousand times as much.
func TestWhatDoesNotFitIsDroppedAndCounted(t *testing.T) {
	const lines = 20
	opts := testRecorderOptions // writes nothing out by itself
	opts.budget = &bufferBudget{max: 4 << 10}
	host := newRecorder(t.TempDir(), opts)
	tenant := host.Below("tenants/a")
	body := bytes.Repeat([]byte("x"), 1<<10)
	for range lines {
		host.RecordPayload("codex", "full", "http_body", "client_to_upstream", body, nil)
	}
	tenant.RecordPayload("codex", "full", "http_body", "client_to_upstream", body, nil)
	dropped := int(host.DroppedEvents())
	if tenant.DroppedEvents() != 1 {
		t.Error("a tenant has memory of its own")
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	if written := len(readEvents(t, host.PathForSession("codex", "full"))); written == 0 || dropped == 0 || written+dropped != lines {
		t.Errorf("%d lines are written and %d counted as dropped, of %d", written, dropped, lines)
	}
	tenant.RecordPayload("codex", "full", "http_body", "client_to_upstream", body, nil)
	if err := tenant.Close(); err != nil || len(readEvents(t, tenant.PathForSession("codex", "full"))) != 1 {
		t.Errorf("once the host has written its lines there is no room for a tenant's (%v)", err)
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

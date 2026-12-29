package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/internal/transcript"
)

// container is an Azure blob container, as far as the transcripts commands use one.
func container(t *testing.T) string {
	t.Helper()
	var mu sync.Mutex
	staged, blobs := map[string][]byte{}, map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		name, query := strings.TrimPrefix(r.URL.Path, "/calls/"), r.URL.Query()
		body, _ := io.ReadAll(r.Body)
		switch {
		case query.Get("comp") == "list":
			_, _ = io.WriteString(w, "<EnumerationResults><Blobs>")
			for name := range blobs {
				if strings.HasPrefix(name, query.Get("prefix")) {
					_, _ = io.WriteString(w, "<Blob><Name>"+name+"</Name></Blob>")
				}
			}
			_, _ = io.WriteString(w, "</Blobs></EnumerationResults>")
		case query.Get("comp") == "block":
			staged[name+query.Get("blockid")] = body
			w.WriteHeader(http.StatusCreated)
		case query.Get("comp") == "blocklist":
			var list struct{ Latest []string }
			_ = xml.Unmarshal(body, &list)
			blobs[name] = nil
			for _, id := range list.Latest {
				blobs[name] = append(blobs[name], staged[name+id]...)
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut:
			blobs[name] = body
			w.WriteHeader(http.StatusCreated)
		case blobs[name] == nil:
			http.NotFound(w, r)
		default:
			first, last := 0, len(blobs[name])-1
			_, _ = fmt.Sscanf(r.Header.Get("x-ms-range"), "bytes=%d-%d", &first, &last)
			_, _ = w.Write(blobs[name][first : last+1])
		}
	}))
	t.Cleanup(server.Close)
	return server.URL + "/calls"
}

// A transcript is deleted here only once every cloud that is set has it (docs/production.md). A cloud whose address is mistyped has
// nothing, so everything stays, though the other one has it all.
func TestAMistypedCloudKeepsTheTranscriptsHere(t *testing.T) {
	const chat = `{"type":"x"}` + "\n"
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-ms-blob-type", "AppendBlob")
		_, _ = io.WriteString(w, chat)
	}))
	defer azure.Close()
	t.Setenv("SUBROUTER_TRANSCRIPT_AZURE_SAS", "sv=test")
	for google, stays := range map[string]bool{"": false, "gs:/bucket": true} {
		dir := t.TempDir()
		file, old := filepath.Join(dir, "chat.jsonl"), time.Now().Add(-48*time.Hour)
		w := &worker{}
		if err := errors.Join(os.WriteFile(file, []byte(chat), 0o600), os.Chtimes(file, old, old),
			w.readFlags([]string{"--transcripts", dir, "--transcript-azure-url", azure.URL + "/calls", "--transcript-gcs-uri", google, "--transcript-local-retention", "1h", "--transcript-gcs-sync-interval", "0"}),
			w.readTranscriptSettings()); err != nil {
			t.Fatal(err)
		}
		w.startTranscriptSync()
		if err := w.transcriptCopier.SyncOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(file); (err == nil) != stays {
			t.Errorf("Google is at %q: the file is here %v, want %v", google, err == nil, stays)
		}
	}
}

// `transcripts recompress --delete` deletes the only copy of a chat, so what it stored has to come back whole, and a file of which
// a part cannot be read has to stay. Until 2026-12-29 no call of a file that is written today came into the index, and `export`
// found none.
func TestTranscriptsMoveFromAFolderToAContainer(t *testing.T) {
	t.Setenv("SUBROUTER_TRANSCRIPT_AZURE_SAS", "sv=test")
	at, dir, out := container(t), t.TempDir(), filepath.Join(t.TempDir(), "calls.jsonl")
	recorder := transcript.NewRecorder(dir)
	const question, answer = `{"model":"m","messages":["how?"]}`, `{"model":"m","usage":{"input_tokens":5,"output_tokens":7}}`
	for _, chat := range []string{"whole", "cut"} {
		id, sum := map[string]any{"request_id": chat}, sha256.Sum256([]byte(answer))
		recorder.RecordRequestMeta("claude", chat, "127.0.0.1:1", map[string]any{"transport": "http", "request_id": chat, "method": "POST", "path": "/v1/messages"})
		recorder.RecordRequestBody("claude", chat, "http_body", "client_to_upstream", chat+"-1", []byte(question), "", id)
		recorder.RecordPayloadChunk("claude", chat, "http_body", "upstream_to_client", chat+"-2", 0, 0, []byte(answer), id)
		recorder.RecordPayloadSummary("claude", chat, "http_body", "upstream_to_client", chat+"-2", int64(len(answer)), hex.EncodeToString(sum[:]), 1, map[string]any{"request_id": chat, "status": 200})
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	cut, err := os.OpenFile(transcript.SessionPath(dir, "claude", "cut"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cut.WriteString(`{"timestamp":"t","ty`)
	_ = cut.Close()

	if err := runTranscriptsCommand([]string{"recompress", "--local-dir", dir, "--container", at, "--delete", "--quiet", "0s"}); err != nil {
		t.Fatal(err)
	}
	for chat, stays := range map[string]bool{"whole": false, "cut": true} {
		if _, err := os.Stat(transcript.SessionPath(dir, "claude", chat)); (err == nil) != stays {
			t.Errorf("the file of the chat %q is there: %v, want %v", chat, err == nil, stays)
		}
	}
	if err := runTranscriptsCommand([]string{"verify", "--container", at}); err != nil {
		t.Error(err)
	}
	if err := runTranscriptsCommand([]string{"export", "--container", at, "--session", "whole", "--out", out}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var call transcript.CallBodies
	if err := json.Unmarshal(raw, &call); err != nil || !call.Verified || call.Row.InputTokens != 5 || !strings.Contains(string(raw), "how?") {
		t.Errorf("the chat comes back as %s (%v)", raw, err)
	}
}

// A daemon that is told to stop writes down the calls that it still holds, those of its tenants as well as its own.
func TestAStopLosesNoSavedCall(t *testing.T) {
	home, saved := claudeSocketTestDir(t), t.TempDir()
	state := filepath.Join(home, "state")
	alpha, key, err := tenant.NewRegistry(state).Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Change(state, "", func(settings *config.Settings) error { settings.Token = "the-proxy-token"; return nil }); err != nil {
		t.Fatal(err)
	}
	child := startServeChild(t, serveChildSandbox(home), "--sessions", filepath.Join(state, "sessions.json"), "--transcripts", saved, "--multi-tenant")
	for _, whose := range []string{"", "/t/" + key} { // nobody has an account here, and that answer is one too
		if status, text, _ := child.turn(t, whose+claudeTurns, "chat"); status != http.StatusServiceUnavailable {
			t.Fatalf("calibration: %d %s", status, text)
		}
	}
	child.stop(t, syscall.SIGTERM, 30*time.Second)
	for whose, folder := range map[string]string{"its own": saved, "its tenant's": filepath.Join(saved, "tenants", alpha.ID)} {
		if call, err := os.ReadFile(transcript.NewRecorder(folder).PathForSession("claude", "chat")); !strings.Contains(string(call), `"direction":"upstream_to_client"`) {
			t.Errorf("of %s last call the stopped daemon has saved %q (%v), without the answer", whose, call, err)
		}
	}
}

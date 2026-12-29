package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/transcript"
	"github.com/discordwell/subrouter/selectacct"
)

// exchangeRig is a daemon with --transcripts in front of a fake Anthropic and,
// optionally, a peer daemon.
type exchangeRig struct {
	daemon   *httptest.Server
	recorder *transcript.Recorder
	pool     *RemotePool
	asked    atomic.Int32 // how often Anthropic was, from here
	answer   []byte
}

type exchangeRigOptions struct {
	accounts []string // the Claude accounts here, the best first. Without one the peer serves
	peer     bool
	hold     *frontWait
	refuses  http.HandlerFunc     // Anthropic's first answer, if it is another one
	recorder *transcript.Recorder // default: files in a folder
}

func newExchangeRig(t *testing.T, opts exchangeRigOptions) *exchangeRig {
	t.Helper()
	// An answer that takes several of the recorder's chunks, sent in pieces.
	rig := &exchangeRig{recorder: opts.recorder, answer: []byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n" +
		strings.Repeat("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\""+strings.Repeat("é", 2000)+"\"}}\n\n", 40) + "data: {\"type\":\"message_stop\"}\n\n")}
	stream := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		for piece := range bytes.Lines(rig.answer) {
			_, _ = w.Write(piece)
			w.(http.Flusher).Flush()
		}
	}
	anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if rig.asked.Add(1) == 1 && opts.refuses != nil {
			opts.refuses(w, r)
			return
		}
		stream(w)
	}))
	t.Cleanup(anthropic.Close)
	if opts.peer {
		peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if answeredHealth(w, r) || r.URL.Path == remotePoolUsagePath {
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set(subrouterAccountHeader, "its-account")
			stream(w)
		}))
		t.Cleanup(peer.Close)
		rig.pool = boxOf(config.Box{Name: "box", Address: peer.URL, Token: "secret-of-the-box"})
	}
	var pooled []accounts.Account
	var scores []selectacct.Score
	for i, id := range opts.accounts {
		pooled = append(pooled, accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "secret-of-" + id})
		scores = append(scores, selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Headroom: 1 / float64(i+1), ShortHeadroom: 1 / float64(i+1), Fresh: true})
	}
	if rig.recorder == nil {
		rig.recorder = transcript.NewRecorder(filepath.Join(t.TempDir(), "transcripts"))
		t.Cleanup(func() { _ = rig.recorder.Close() })
	}
	server := Server{
		ClaudeUpstream: mustParseURL(t, anthropic.URL), Accounts: pooled, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(scores)),
		MaxBodyBytes: 1 << 20, LocalProxyToken: "secret-of-the-client", PeerSet: boxes(rig.pool), Transcripts: rig.recorder,
		Logger: slog.New(slog.DiscardHandler),
	}
	opts.hold.on(&server)
	rig.daemon = newProxyTestServer(t, server.Handler())
	return rig
}

// turn sends the turn of one of Claude Code's subagents, and gives back what was sent and what came.
func (rig *exchangeRig) turn(t *testing.T, path, chat, token string) (status int, sent, got []byte) {
	t.Helper()
	sent = []byte(`{"model":"claude-sonnet-4-5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("ü", 90000) + `"}]}`)
	request, err := http.NewRequest(http.MethodPost, rig.daemon.URL+path+"?beta=true", bytes.NewReader(sent))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"Content-Type": "application/json", "Authorization": "Bearer " + token, "X-Claude-Code-Session-Id": chat, "X-Claude-Code-Agent-Id": "agent-7",
		"X-Claude-Code-Parent-Agent-Id": "agent-main", "X-Claude-Code-Agent-Type": "general-purpose", "X-Claude-Code-Request-Class": "subagent",
		"X-Client-Request-Id": "creq-1", "X-Claude-Code-Ide-Authorization": "secret-of-the-editor",
	} {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if got, err = io.ReadAll(response.Body); err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, sent, got
}

// With --transcripts each turn is in its chat's file once, as its client sent and got it, whoever served it, with who that was. A
// box's turns were not in there at all once. A try that the client never saw is not in there, nor is a caller who was refused, nor
// any secret.
func TestATurnIsSavedOnceAsItsClientSawIt(t *testing.T) {
	here, both := []string{"first"}, []string{"first", "second"}
	for name, c := range map[string]struct {
		opts   exchangeRigOptions
		path   string
		served string
		asked  int32
	}{
		"here":                            {exchangeRigOptions{accounts: here}, "/v1/messages", "local first claude <nil> <nil>", 1},
		"on a box":                        {exchangeRigOptions{peer: true}, "/v1/messages", "peer peer:box <nil> box its-account", 0},
		"on a box, by a front that waits": {exchangeRigOptions{peer: true, hold: waitsFor(2 * time.Second)}, "/v1/messages", "peer peer:box <nil> box its-account", 0},
		// Of a count of tokens nobody but the front makes a second try.
		"here, after a wait": {exchangeRigOptions{accounts: here, hold: waitsFor(5 * time.Second), refuses: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"type":"error","error":{"type":"api_error","message":"a try that failed"}}`, http.StatusBadGateway)
		}}, "/v1/messages/count_tokens", "local first claude <nil> <nil>", 2},
		"here, on another account than it began on": {exchangeRigOptions{accounts: both, refuses: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
			w.Header().Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10))
			http.Error(w, `{"type":"error","error":{"type":"rate_limit_error","message":"a try that failed"}}`, http.StatusTooManyRequests)
		}}, "/v1/messages", "local second claude <nil> <nil>", 2},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newExchangeRig(t, c.opts)
			if status, _, _ := rig.turn(t, c.path, "chat", "secret-of-nobody"); status != http.StatusUnauthorized {
				t.Fatalf("calibration: a stranger gets %d", status)
			}
			status, sent, got := rig.turn(t, c.path, "chat", "secret-of-the-client")
			if status != http.StatusOK || !bytes.Equal(got, rig.answer) || rig.asked.Load() != c.asked {
				t.Fatalf("calibration: %d with %d bytes, and Anthropic was asked %d times from here, want %d", status, len(got), rig.asked.Load(), c.asked)
			}
			rig.daemon.Close() // which waits for the last word of the turn
			_ = rig.recorder.Flush()
			raw, err := os.ReadFile(rig.recorder.PathForSession("claude", "chat"))
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(raw, []byte("secret-of")) || bytes.Contains(raw, []byte("a try that failed")) {
				t.Errorf("the file has a secret, or a try that nobody saw: %.3000s", raw)
			}
			var events []map[string]any
			parts, ids := map[string]int{}, map[any]bool{}
			var meta, end map[string]any
			for line := range bytes.Lines(raw) {
				var event struct {
					Type    string
					Payload map[string]any
				}
				if err := json.Unmarshal(line, &event); err != nil {
					t.Fatalf("%v in %.200s", err, line)
				}
				events = append(events, map[string]any{"type": event.Type, "payload": event.Payload})
				ids[event.Payload["exchange_id"]], ids[event.Payload["request_id"]] = true, true
				if event.Payload["partial"] != nil || event.Payload["truncated"] != nil {
					t.Errorf("a part of the turn counts as cut: %v", event.Payload)
				}
				part := fmt.Sprint(event.Type, " ", event.Payload["direction"])
				switch parts[part]++; part {
				case "subrouter_meta <nil>":
					meta = event.Payload
				case "http_body upstream_to_client":
					end = event.Payload
				}
			}
			if parts["subrouter_meta <nil>"] != 1 || parts["http_body client_to_upstream"] != 1 || parts["http_body upstream_to_client"] != 1 || len(ids) != 1 || ids[nil] ||
				parts["http_body_chunk client_to_upstream"] < 2 || parts["http_body_chunk upstream_to_client"] < 2 || fmt.Sprint(end["chunks"]) != fmt.Sprint(parts["http_body_chunk upstream_to_client"]) {
				t.Fatalf("the file has %v under the names %v, want one turn", parts, ids)
			}
			assertTranscriptPayload(t, events, "http_body", "client_to_upstream", sent)
			assertTranscriptPayload(t, events, "http_body", "upstream_to_client", got)
			if served := fmt.Sprint(end["served_by"], " ", end["account"], " ", end["provider"], " ", end["peer"], " ", end["peer_account"]); served != c.served || end["status"] != 200.0 || end["aborted"] != nil {
				t.Errorf("served by %q with %v, aborted %v, want %q", served, end["status"], end["aborted"], c.served)
			}
			if headers, _ := end["response_headers"].(map[string]any); fmt.Sprint(headers["Content-Type"]) != "[text/event-stream]" {
				t.Errorf("the client got the headers %v", headers)
			}
			for field, want := range map[string]string{
				"cc_session_id": "chat", "agent_id": "agent-7", "parent_agent_id": "agent-main", "cc_agent_type": "general-purpose", "request_class": "subagent",
				"client_request_id": "creq-1", "query": "beta=true", "path": c.path, "method": http.MethodPost,
			} {
				if meta[field] != want {
					t.Errorf("its %s is %v, want %s", field, meta[field], want)
				}
			}
		})
	}
}

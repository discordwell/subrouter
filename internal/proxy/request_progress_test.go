package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testStuckAfter = 150 * time.Millisecond

// progressServer serves handler, tracked, and returns what it logged. leave
// makes the process one that is leaving.
func progressServer(t *testing.T, handler http.HandlerFunc) (server *httptest.Server, lifecycle *Lifecycle, cuts func() []map[string]any) {
	t.Helper()
	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	lifecycle = NewLifecycle()
	lifecycle.requests.stuckAfter, lifecycle.requests.grace = testStuckAfter, 50*time.Millisecond
	server = httptest.NewUnstartedServer(lifecycle.TrackRequests(handler))
	server.Config.ConnContext = ConnContext
	server.Start()
	t.Cleanup(server.Close)
	return server, lifecycle, func() []map[string]any {
		var out []map[string]any
		for line := range strings.Lines(logs.String()) {
			var entry map[string]any
			if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == stuckCutMessage {
				out = append(out, entry)
			}
		}
		return out
	}
}

func TestAStuckRequestIsCutOnlyWhenTheProcessLeaves(t *testing.T) {
	server, lifecycle, _ := progressServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		http.Error(w, "the handler's own words", http.StatusServiceUnavailable)
	})
	answered := make(chan *http.Response, 1)
	go func() {
		response, err := http.Post(server.URL+"/v1/messages", "application/json", strings.NewReader("12345"))
		if err != nil {
			t.Error(err)
		}
		answered <- response
	}()
	select {
	case <-answered:
		t.Fatal("a silent request was cut while the process was staying")
	case <-time.After(3 * testStuckAfter):
	}
	lifecycle.Retire()
	response := <-answered
	if response == nil {
		return
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusBadGateway || response.Header.Get(subrouterReasonHeader) != stuckReason || !response.Close || !strings.Contains(string(body), "send it again") {
		t.Fatalf("answer = %d %v %s; want a 502 that closes the connection", response.StatusCode, response.Header, body)
	}
}

// Bytes in either direction keep a request, however long it takes.
func TestARequestThatMovesBytesIsNeverCut(t *testing.T) {
	const parts = 12 // each a third of the limit apart, so four limits in all
	server, lifecycle, cuts := progressServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/up" {
			got, _ := io.ReadAll(r.Body)
			_, _ = w.Write(got)
			return
		}
		for range parts {
			_, _ = io.WriteString(w, "x")
			_ = http.NewResponseController(w).Flush()
			time.Sleep(testStuckAfter / 3)
		}
	})
	lifecycle.BeginShutdown()
	reader, writer := io.Pipe()
	go func() {
		for range parts {
			_, _ = io.WriteString(writer, "x")
			time.Sleep(testStuckAfter / 3)
		}
		_ = writer.Close()
	}()
	for path, upload := range map[string]io.Reader{"/down": nil, "/up": reader} {
		response, err := http.Post(server.URL+path, "text/plain", upload)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || string(body) != strings.Repeat("x", parts) {
			t.Fatalf("%s: got %q, %v; want every byte", path, body, err)
		}
	}
	if logged := cuts(); len(logged) != 0 {
		t.Fatalf("cut %v", logged)
	}
}

// A client must be able to tell a cut stream from a finished one.
func TestAStreamThatStopsMovingIsBrokenOff(t *testing.T) {
	server, lifecycle, cuts := progressServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	response, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	lifecycle.Retire()
	if body, err := io.ReadAll(response.Body); string(body) != "first" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read %q, %v; want the stream broken off", body, err)
	}
	if logged := cuts(); len(logged) != 1 || logged[0]["bytes_out"] != 5.0 {
		t.Fatalf("logged %v, want one line with 5 bytes sent", logged)
	}
}

// A handler that listens to nothing holds neither its client nor the exit.
// A leaving worker may have nothing to answer for a moment, and then one more request on a connection that is still open.
func TestARequestThatGetsStuckLaterIsCutToo(t *testing.T) {
	server, lifecycle, cuts := progressServer(t, func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stuck" {
			<-r.Context().Done()
		}
	})
	lifecycle.Retire()
	for _, path := range []string{"/", "/stuck", "/", "/stuck"} {
		client := &http.Client{Timeout: 10 * time.Second}
		response, err := client.Get(server.URL + path)
		if want := map[string]int{"/": http.StatusOK, "/stuck": http.StatusBadGateway}[path]; err != nil || response.StatusCode != want {
			t.Fatalf("%s: %v, %v, want %d", path, response, err, want)
		}
		_ = response.Body.Close()
		time.Sleep(testStuckAfter / 2) // longer than it takes to see that nothing is left
	}
	if n := len(cuts()); n != 2 {
		t.Errorf("%d requests were cut, want 2", n)
	}
}

func TestACutRequestWhoseHandlerNeverReturnsHoldsNobody(t *testing.T) {
	release := make(chan struct{})
	server, lifecycle, _ := progressServer(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	failed := make(chan error, 1)
	go func() {
		_, err := http.Get(server.URL)
		failed <- err
	}()
	time.Sleep(testStuckAfter / 2)
	lifecycle.BeginShutdown()
	for what, done := range map[string]func() <-chan struct{}{
		"its client": func() <-chan struct{} {
			gone := make(chan struct{})
			go func() {
				if err := <-failed; err == nil {
					t.Error("the client got an answer from a handler that never gave one")
				}
				close(gone)
			}()
			return gone
		},
		"the exit": lifecycle.OnlyStuckRequests,
	} {
		select {
		case <-done():
		case <-time.After(10 * time.Second):
			t.Fatalf("a stuck handler still holds %s", what)
		}
	}
}

func TestASilentWebSocketIsClosed(t *testing.T) {
	server, lifecycle, cuts := progressServer(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\n\r\nhello")
		_, _ = io.Copy(io.Discard, conn)
	})
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	reader := bufio.NewReader(conn)
	if line, err := reader.ReadString('\n'); err != nil || !strings.Contains(line, "101") {
		t.Fatalf("upgrade = %q, %v", line, err)
	}
	lifecycle.Retire()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadAll(reader); errors.Is(err, context.DeadlineExceeded) || err != nil && strings.Contains(err.Error(), "timeout") {
		t.Fatalf("the silent websocket stayed open: %v", err)
	}
	if logged := cuts(); len(logged) != 1 || logged[0]["phase"] != phaseWebSocketOpen.String() {
		t.Fatalf("logged %v, want one websocket line", logged)
	}
}

func TestStuckAfterSetting(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"": defaultStuckAfter, "90s": 90 * time.Second, "0": 0, "off": 0, "soon": defaultStuckAfter, "-1s": defaultStuckAfter,
	} {
		if got := stuckAfterFrom(value); got != want {
			t.Errorf("stuckAfterFrom(%q) = %v, want %v", value, got, want)
		}
	}
}

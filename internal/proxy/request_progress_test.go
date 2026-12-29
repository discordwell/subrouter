package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A process that leaves, for an update or for good, waits for each request that still moves, however long that takes, and cuts one
// that stands still (PATCHES §151.2). Its client can tell: it gets a 502 that says so, or an answer that visibly breaks off. Nobody
// is held by a handler that listens to nothing, not the client and not the exit, nor by a WebSocket, which Go's own shutdown does not
// see. Before the process leaves, nothing is cut.
func TestAProcessThatLeavesCutsWhatStandsStill(t *testing.T) {
	const after = 150 * time.Millisecond
	const parts = 12 // each a third of that apart, so four times as long in all
	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slogJSON(logs))
	defer slog.SetDefault(previous)
	deaf := make(chan struct{})
	t.Setenv("SUBROUTER_STUCK_AFTER", after.String())
	serves := func() (*httptest.Server, *Lifecycle) {
		lifecycle := NewLifecycle()
		lifecycle.requests.grace = 50 * time.Millisecond
		server := httptest.NewUnstartedServer(lifecycle.TrackRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/":
				_, _ = io.WriteString(w, "here")
			case "/silent":
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
				http.Error(w, "the handler's own words", http.StatusServiceUnavailable)
			case "/deaf":
				<-deaf
			case "/stops":
				_, _ = io.WriteString(w, "first")
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done()
			case "/comes":
				got, _ := io.ReadAll(r.Body)
				_, _ = w.Write(got)
			case "/goes":
				for range parts {
					_, _ = io.WriteString(w, "x")
					_ = http.NewResponseController(w).Flush()
					time.Sleep(after / 3)
				}
			case "/socket":
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\n\r\nhello")
				_, _ = io.Copy(io.Discard, conn)
			}
		})))
		server.Config.ConnContext = ConnContext
		server.Start()
		t.Cleanup(server.Close)
		return server, lifecycle
	}
	defer close(deaf)
	ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
	defer end()
	ask := func(server *httptest.Server, path string, upload io.Reader) (*http.Response, string, error) {
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, upload)
		response, err := (&http.Client{Transport: &http.Transport{}}).Do(request)
		if err != nil {
			return &http.Response{}, "", err
		}
		defer response.Body.Close()
		got, err := io.ReadAll(response.Body)
		return response, string(got), err
	}
	isCut := func(what string, server *httptest.Server) {
		got, body, err := ask(server, "/silent", strings.NewReader("12345"))
		if err != nil || got.StatusCode != http.StatusBadGateway || got.Header.Get(subrouterReasonHeader) != stuckReason || !got.Close || !strings.Contains(body, "send it again") {
			t.Errorf("%s is answered %d %v %q, %v; want a 502 that says why and ends the connection", what, got.StatusCode, got.Header, body, err)
		}
	}
	var all sync.WaitGroup
	left := make(chan struct{})

	// Each of the first four has one request when it leaves, and gets no other that would wake it.
	silent, silentLeaves := serves()
	all.Go(func() {
		isCut("a silent request", silent)
		select {
		case <-left:
		default:
			t.Error("a silent request was cut while the process was staying")
		}
		// It has nothing to answer for a moment, and then one more request on a connection that is still open, whose client opens its
		// next one to the worker that took over.
		time.Sleep(after / 2)
		if got, _, err := ask(silent, "/", nil); got.StatusCode != http.StatusOK || !got.Close {
			t.Errorf("one more request is answered %d, %v, and its connection ends: %v", got.StatusCode, err, got.Close)
		}
		time.Sleep(after / 2)
		isCut("one more that is silent", silent)
	})
	holds, holdsLeaves := serves()
	all.Go(func() {
		if _, _, err := ask(holds, "/deaf", nil); err == nil || ctx.Err() != nil {
			t.Errorf("the client of a handler that never answers has %v", err)
		}
		select {
		case <-holdsLeaves.OnlyStuckRequests():
		case <-ctx.Done():
			t.Error("a handler that never returns still holds the exit")
		}
	})
	socket, socketLeaves := serves()
	conn, err := net.Dial("tcp", socket.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /socket HTTP/1.1\r\nHost: x\r\n\r\n")
	says := bufio.NewReader(conn)
	if line, err := says.ReadString('\n'); err != nil || !strings.Contains(line, "101") {
		t.Fatalf("upgrade = %q, %v", line, err)
	}
	moving, movingLeaves := serves()

	time.Sleep(3 * after)
	close(left)
	for _, lifecycle := range []*Lifecycle{silentLeaves, holdsLeaves, socketLeaves, movingLeaves} {
		lifecycle.Retire()
	}
	all.Go(func() {
		if _, body, err := ask(moving, "/stops", nil); body != "first" || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("of a stream that stops its client reads %q, %v; want it broken off", body, err)
		}
	})
	reader, writer := io.Pipe()
	go func() {
		for range parts {
			_, _ = io.WriteString(writer, "x")
			time.Sleep(after / 3)
		}
		_ = writer.Close()
	}()
	for path, upload := range map[string]io.Reader{"/comes": reader, "/goes": nil} {
		all.Go(func() {
			if _, body, err := ask(moving, path, upload); body != strings.Repeat("x", parts) || err != nil {
				t.Errorf("%s: %q, %v; want every byte, however long it takes", path, body, err)
			}
		})
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadAll(says); errors.Is(err, context.DeadlineExceeded) || err != nil && strings.Contains(err.Error(), "timeout") {
		t.Errorf("the silent WebSocket stayed open: %v", err)
	}
	all.Wait()
	// The log is all that is left of what was cut.
	cuts := map[string]int{}
	for line := range strings.Lines(logs.String()) {
		var said map[string]any
		if json.Unmarshal([]byte(line), &said) == nil && said["msg"] == stuckCutMessage {
			cuts[fmt.Sprint(said["path"], " ", said["bytes_out"], " ", said["phase"] == phaseWebSocketOpen.String())]++
		}
	}
	// Which, how many bytes its client got, and whether it was a WebSocket.
	if want := map[string]int{"/silent 0 false": 2, "/deaf 0 false": 1, "/stops 5 false": 1, "/socket 41 true": 1}; !maps.Equal(cuts, want) {
		t.Errorf("the log says that these were cut: %v, want %v", cuts, want)
	}
}

// How long a silent request may take in a process that leaves: five minutes, or what SUBROUTER_STUCK_AFTER says. A typing error there is
// five minutes too, and not for ever, or an update would wait for a request that is dead.
func TestWhatIsTypedForStuckAfter(t *testing.T) {
	const never = time.Hour
	for typed, want := range map[string]time.Duration{"": 5 * time.Minute, "90s": 90 * time.Second, "0": never, " Off ": never,
		"90": 5 * time.Minute, "5 minutes": 5 * time.Minute, "-90s": 5 * time.Minute} {
		t.Setenv("SUBROUTER_STUCK_AFTER", typed)
		synctest.Test(t, func(t *testing.T) {
			ctx, end := context.WithTimeout(t.Context(), never)
			defer end()
			lifecycle, came := NewLifecycle(), time.Now()
			lifecycle.BeginShutdown()
			lifecycle.TrackRequests(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })).
				ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx))
			if took := time.Since(came).Round(5 * time.Second); took != want {
				t.Errorf("with %q a silent request is cut after %v, want %v", typed, took, want)
			}
			time.Sleep(time.Second) // until nobody looks after requests any more
		})
	}
}

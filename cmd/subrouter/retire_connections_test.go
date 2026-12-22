package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// A worker that another replaces closed every idle connection at once, so a
// request already on its way over one was lost. It says on its next answer that
// the connection ends, on both listeners, and only closes what stays unused.
func TestARetiredWorkerClosesNoConnectionUnderARequest(t *testing.T) {
	if retireSignal == nil {
		t.Skip("worker retirement signal is unavailable")
	}
	release := make(chan struct{})
	lifecycle := proxy.NewLifecycle()
	handler := lifecycle.TrackRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first;")
		if r.URL.Path == "/stream" {
			_ = http.NewResponseController(w).Flush()
			<-release
		}
		_, _ = io.WriteString(w, "last")
	}))
	private, privateAddr, privateErr := startDrainTestServer(t, handler)
	public, publicAddr, _ := startDrainTestServer(t, handler)

	type client struct {
		net.Conn
		*bufio.Reader
	}
	dial := func(address string) client {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		return client{conn, bufio.NewReader(conn)}
	}
	ask := func(c client, path string) {
		if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: worker\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
	}
	answer := func(c client, what string, told bool) {
		t.Helper()
		response, err := http.ReadResponse(c.Reader, nil)
		if err != nil {
			t.Fatalf("%s got no answer: %v", what, err)
		}
		if body, err := io.ReadAll(response.Body); err != nil || string(body) != "first;last" || response.Close != told {
			t.Fatalf("%s: %q, %v, told to reconnect: %v; want the whole answer and %v", what, body, err, response.Close, told)
		}
	}
	busy := map[string]client{"a client of the private listener": dial(privateAddr), "a client of the public one": dial(publicAddr)}
	unused, streaming := dial(privateAddr), dial(publicAddr)
	for what, c := range busy {
		ask(c, "/")
		answer(c, what, false)
	}
	ask(unused, "/")
	answer(unused, "a client that then falls silent", false)
	ask(streaming, "/stream")
	if _, err := streaming.Peek(1); err != nil {
		t.Fatal(err)
	}

	defer func(before time.Duration) { retiredIdle = before }(retiredIdle)
	retiredIdle = 500 * time.Millisecond
	sigCh := make(chan os.Signal, 1)
	served := serveUntilSignalForTest(private, public, lifecycle, 10*time.Second, privateErr, sigCh)
	sigCh <- retireSignal
	<-lifecycle.Retired()
	time.Sleep(50 * time.Millisecond)
	for what, c := range busy {
		ask(c, "/")
		answer(c, what+", after the retirement", true)
	}
	if _, err := unused.ReadByte(); err != io.EOF {
		t.Fatalf("the unused connection: %v, want it closed in the end", err)
	}
	close(release)
	answer(streaming, "the stream", false)
	ask(streaming, "/")
	answer(streaming, "the stream's client", true)

	sigCh <- syscall.SIGTERM
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

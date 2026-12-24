package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// pipes is a listener in memory, so that the clock of a synctest bubble goes on when nobody has anything left to do.
type pipes chan net.Conn

func (p pipes) Accept() (net.Conn, error) {
	if conn, open := <-p; open {
		return conn, nil
	}
	return nil, net.ErrClosed
}
func (p pipes) Close() error   { close(p); return nil }
func (p pipes) Addr() net.Addr { return &net.TCPAddr{} }

// A worker that another replaces closed every idle connection at once, and later once a minute, so a request already
// on its way over one was lost. It says on its next answer that the connection ends, on both listeners, and only
// closes what stays unused. The clock here stands still while anybody works, so a round of closing falls exactly
// between an answer and the client's next request.
func TestARetiredWorkerClosesNoConnectionUnderARequest(t *testing.T) {
	if retireSignal == nil {
		t.Skip("worker retirement signal is unavailable")
	}
	synctest.Test(t, func(t *testing.T) {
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
		listen := func() (*http.Server, pipes, chan error) {
			server, listener, ended := &http.Server{Handler: handler, ConnState: lifecycle.TrackConnection}, make(pipes), make(chan error, 1)
			go func() {
				_ = server.Serve(listener)
				ended <- nil
			}()
			return server, listener, ended
		}
		private, toPrivate, privateEnded := listen()
		public, toPublic, _ := listen()

		type client struct {
			net.Conn
			*bufio.Reader
		}
		dial := func(to pipes) client {
			mine, workers := net.Pipe()
			t.Cleanup(func() { mine.Close() })
			to <- workers
			return client{mine, bufio.NewReader(mine)}
		}
		ask := func(c client, what, path string) {
			t.Helper()
			if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: worker\r\n\r\n"); err != nil {
				t.Fatalf("%s cannot ask: %v", what, err)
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
		busy := map[string]client{"a client of the private listener": dial(toPrivate), "a client of the public one": dial(toPublic)}
		unused, streaming := dial(toPrivate), dial(toPublic)
		for what, c := range busy {
			ask(c, what, "/")
			answer(c, what, false)
		}
		ask(unused, "a client that then falls silent", "/")
		answer(unused, "a client that then falls silent", false)
		ask(streaming, "the stream", "/stream")
		if _, err := streaming.Peek(1); err != nil {
			t.Fatal(err)
		}

		sigCh := make(chan os.Signal, 1)
		served := serveUntilSignalForTest(private, public, lifecycle, 10*time.Second, privateEnded, sigCh)
		sigCh <- retireSignal
		<-lifecycle.Retired()
		for what, c := range busy {
			what += ", after the retirement"
			ask(c, what, "/")
			answer(c, what, true)
		}
		time.Sleep(retiredIdle - time.Millisecond)
		close(release)
		answer(streaming, "the stream", false)
		time.Sleep(2 * time.Millisecond)
		ask(streaming, "the stream's client", "/")
		answer(streaming, "the stream's client", true)
		if _, err := unused.ReadByte(); err != io.EOF {
			t.Fatalf("the unused connection: %v, want it closed in the end", err)
		}

		sigCh <- syscall.SIGTERM
		if err := <-served; err != nil {
			t.Fatal(err)
		}
		time.Sleep(retiredIdle) // the last round is over, and the bubble can end
	})
}

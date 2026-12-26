package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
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

// How long a worker that leaves stays for whom. On sockets that it was handed it ends by itself: a while after its last answer, an
// hour and its ten minutes after the start for one that never ends, and not at all for a request that hangs for good. A stop waits for
// the answers and the Codex turns beside such a request as long as for any other. What it does by itself, as claims, ends at once.
func TestHowLongAWorkerStaysForItsAnswers(t *testing.T) {
	if retireSignal == nil {
		t.Skip("worker retirement signal is unavailable")
	}
	const patience, forGood = 10 * time.Minute, 0 // --shutdown-timeout
	for name, c := range map[string]struct {
		handed      bool
		signal      os.Signal
		answers     []time.Duration // each moves for that long, or hangs for good
		turn        time.Duration   // so long does a turn on a websocket run
		after, till time.Duration   // and then the worker is gone
	}{
		"its last answer takes half an hour": {true, retireSignal, []time.Duration{30 * time.Minute, time.Minute}, 0, 30 * time.Minute, 31 * time.Minute},
		"its last answer never ends":         {true, retireSignal, []time.Duration{24 * time.Hour}, 0, time.Hour + patience, time.Hour + patience + 2*retiredIdle},
		"its last request hangs for good":    {true, retireSignal, []time.Duration{forGood}, 0, 5 * time.Minute, 7 * time.Minute},
		"an answer beside one that hangs":    {true, retireSignal, []time.Duration{forGood, 30 * time.Minute}, 0, 30 * time.Minute, 31 * time.Minute},
		"a stop":                             {true, syscall.SIGTERM, []time.Duration{3 * time.Minute}, 0, 3 * time.Minute, 4 * time.Minute},
		"a stop beside one that hangs":       {false, syscall.SIGTERM, []time.Duration{forGood, 8 * time.Minute}, 0, 8 * time.Minute, 9 * time.Minute},
		"a stop beside a Codex turn":         {false, syscall.SIGTERM, []time.Duration{forGood}, 8 * time.Minute, 8 * time.Minute, 9 * time.Minute},
		"a stop, and a turn that never ends": {false, syscall.SIGTERM, []time.Duration{forGood}, 24 * time.Hour, patience, patience + time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			if c.handed {
				t.Setenv(handedSocketsEnv, handedPrivate)
			}
			synctest.Test(t, func(t *testing.T) {
				lifecycle, test := proxy.NewLifecycle(), make(chan struct{})
				server, listener, ended := &http.Server{ConnContext: proxy.ConnContext, ConnState: lifecycle.TrackConnection}, make(pipes), make(chan error, 1)
				server.Handler = lifecycle.TrackRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					long, _ := time.ParseDuration(r.URL.Query().Get("long"))
					if long == forGood {
						<-test // it hears nothing of its cut
						return
					}
					for began := time.Now(); time.Since(began) < long; time.Sleep(time.Second) {
						if _, err := io.WriteString(w, "x"); err != nil {
							return
						}
						_ = http.NewResponseController(w).Flush()
					}
				}))
				go func() {
					_ = server.Serve(listener)
					ended <- nil
				}()
				for _, long := range c.answers {
					mine, workers := net.Pipe()
					defer mine.Close()
					listener <- workers
					if _, err := io.WriteString(mine, "GET /?long="+long.String()+" HTTP/1.1\r\nHost: worker\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
					go func() { _, _ = io.Copy(io.Discard, mine) }()
				}
				if c.turn > 0 {
					end, _ := lifecycle.TryBeginWebSocketTurn()
					time.AfterFunc(c.turn, end)
				}
				synctest.Wait()

				began, sigCh, served := time.Now(), make(chan os.Signal, 2), make(chan error, 1)
				var claims atomic.Bool
				claims.Store(true)
				go func() {
					served <- serveUntilSignal(server, nil, lifecycle, patience, nil, ended, sigCh, func() { claims.Store(false) })
				}()
				sigCh <- c.signal
				if c.signal == retireSignal {
					sigCh <- c.signal // and once more, as when its supervisor dies meanwhile
				}
				synctest.Wait()
				if claims.Load() {
					t.Error("what the worker does by itself goes on, beside that of the next worker")
				}
				select {
				case <-served:
				case <-time.After(48 * time.Hour):
					t.Error("the worker never ends")
				}
				if stayed := time.Since(began); stayed < c.after || stayed > c.till {
					t.Errorf("the worker stayed %s, want %s to %s", stayed, c.after, c.till)
				}
				close(test)
				_ = server.Close()
				time.Sleep(48 * time.Hour) // whatever ticks is over, and the bubble can end
			})
		})
	}
}

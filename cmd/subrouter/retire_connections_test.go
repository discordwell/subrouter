package main

import (
	"bufio"
	"errors"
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

// twicePipes lets go of whoever accepts at the second close alone, as a listener may that two close at nearly the same time.
type twicePipes struct {
	pipes
	closed atomic.Bool
}

func (p *twicePipes) Close() error {
	if !p.closed.Swap(true) {
		return nil
	}
	_ = p.pipes.Close()
	return net.ErrClosed
}

// startDrainTestServer serves handler on a fresh loopback listener and returns
// the server, its address, and the channel serve's own goroutine reports on.
func startDrainTestServer(t *testing.T, handler http.Handler) (*http.Server, string, chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	t.Cleanup(func() { _ = server.Close() })
	return server, listener.Addr().String(), errCh
}

// serveUntilSignalForTest runs the serving loop the way serve does, including
// serve's deferred Close of the public server once the loop returns.
func serveUntilSignalForTest(private, public *http.Server, lifecycle *proxy.Lifecycle, timeout time.Duration, errCh chan error, sigCh chan os.Signal, stop ...func()) chan error {
	served := make(chan error, 1)
	var beside []*http.Server
	if public != nil {
		beside = append(beside, public)
	}
	go func() {
		err := serveUntilSignal(private, beside, lifecycle, timeout, nil, errCh, sigCh, stop...)
		if public != nil {
			_ = public.Close()
		}
		served <- err
	}()
	return served
}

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
// hour and its ten minutes after the start for one that never ends, and not at all for a request that hangs for good. A stop takes no
// new callers, and waits for the answers, the Codex turns and the renewals of logins beside such a request as long as for any other.
// Once it answers nobody else, an open socket gets no further turn: it would be cut. What it does by itself, as claims, ends at once.
// On 2026-09-28 a box ended 9 ms after its stop and cut every answer that went out over its public address.
func TestHowLongAWorkerStaysForItsAnswers(t *testing.T) {
	if retireSignal == nil {
		t.Skip("worker retirement signal is unavailable")
	}
	const patience, forGood = 10 * time.Minute, 0 // --shutdown-timeout
	for name, c := range map[string]struct {
		handed      bool
		signal      os.Signal
		answers     []time.Duration // each moves for that long, or hangs for good
		more        leaving
		after, till time.Duration // and then the worker is gone
	}{
		"its last answer takes half an hour":    {true, retireSignal, []time.Duration{30 * time.Minute, time.Minute}, leaving{}, 30 * time.Minute, 31 * time.Minute},
		"its last answer never ends":            {true, retireSignal, []time.Duration{24 * time.Hour}, leaving{}, time.Hour + patience, time.Hour + patience + 2*retiredIdle},
		"its last request hangs for good":       {true, retireSignal, []time.Duration{forGood}, leaving{}, 5 * time.Minute, 7 * time.Minute},
		"an answer beside one that hangs":       {true, retireSignal, []time.Duration{forGood, 30 * time.Minute}, leaving{}, 30 * time.Minute, 31 * time.Minute},
		"a stop":                                {true, syscall.SIGTERM, []time.Duration{3 * time.Minute}, leaving{}, 3 * time.Minute, 4 * time.Minute},
		"a stop, and an answer to the public":   {false, syscall.SIGTERM, []time.Duration{3 * time.Minute}, leaving{public: true}, 3 * time.Minute, 4 * time.Minute},
		"a stop beside one that hangs":          {false, syscall.SIGTERM, []time.Duration{forGood, 8 * time.Minute}, leaving{}, 8 * time.Minute, 9 * time.Minute},
		"a stop beside a Codex turn":            {false, syscall.SIGTERM, []time.Duration{forGood}, leaving{turn: 8 * time.Minute}, 8 * time.Minute, 9 * time.Minute},
		"a stop, and a turn that never ends":    {false, syscall.SIGTERM, []time.Duration{forGood}, leaving{turn: 24 * time.Hour}, patience, patience + time.Minute},
		"a stop, and a Codex turn begins later": {false, syscall.SIGTERM, []time.Duration{3 * time.Minute}, leaving{turn: 4 * time.Minute, begins: time.Minute}, 5 * time.Minute, 6 * time.Minute},
		"a stop, and a Codex that never rests":  {false, syscall.SIGTERM, []time.Duration{3 * time.Minute}, leaving{turn: 2 * time.Minute, again: true}, 4 * time.Minute, 5 * time.Minute},
		"a stop while a login is renewed":       {false, syscall.SIGTERM, []time.Duration{forGood}, leaving{renewal: 8 * time.Minute}, 8 * time.Minute, 9 * time.Minute},
		"a stop, and a renewal that never ends": {false, syscall.SIGTERM, nil, leaving{renewal: 24 * time.Hour}, patience, patience + time.Minute},
		"a renewal, on an address of its own":   {false, syscall.SIGTERM, nil, leaving{renewal: 8 * time.Minute, own: true}, 8 * time.Minute, 9 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			if c.handed {
				t.Setenv(handedSocketsEnv, handedPrivate)
			}
			synctest.Test(t, func(t *testing.T) {
				lifecycle, test := proxy.NewLifecycle(), make(chan struct{})
				handler := lifecycle.TrackRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				listen := func() (*http.Server, pipes, chan error) {
					server, listener, ended := &http.Server{Handler: handler, ConnContext: proxy.ConnContext, ConnState: lifecycle.TrackConnection}, make(pipes), make(chan error, 1)
					serve := func(on net.Listener) error {
						err := server.Serve(on)
						ended <- nil
						return err
					}
					if c.more.own {
						(&worker{server: proxy.Server{Lifecycle: lifecycle}}).serveUntilLeaving(serve, &twicePipes{pipes: listener}, "private")
					} else {
						go func() { _ = serve(listener) }()
					}
					return server, listener, ended
				}
				private, toPrivate, ended := listen()
				public, toPublic, _ := listen()
				for _, long := range c.answers {
					mine, workers := net.Pipe()
					defer mine.Close()
					map[bool]pipes{true: toPublic, false: toPrivate}[c.more.public] <- workers
					if _, err := io.WriteString(mine, "GET /?long="+long.String()+" HTTP/1.1\r\nHost: worker\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
					go func() { _, _ = io.Copy(io.Discard, mine) }()
				}
				if c.more.turn > 0 {
					var begin func()
					begin = func() {
						end, begun := lifecycle.TryBeginWebSocketTurn()
						if !begun && !lifecycle.Finished() {
							t.Error("a socket that is open gets no turn while the worker still answers others, and nobody else listens")
						}
						time.AfterFunc(c.more.turn, func() {
							end()
							if c.more.again && begun {
								begin()
							}
						})
					}
					if c.more.begins == 0 {
						begin()
					} else {
						time.AfterFunc(c.more.begins, begin)
					}
				}
				if c.more.renewal > 0 {
					lifecycle.StartBackground(func() { time.Sleep(c.more.renewal) })
				}
				synctest.Wait()

				began, sigCh := time.Now(), make(chan os.Signal, 2)
				var claims atomic.Bool
				claims.Store(true)
				served := serveUntilSignalForTest(private, public, lifecycle, patience, ended, sigCh, func() { claims.Store(false) })
				if c.more.own { // it is told to leave first, and lets go of that address by itself
					sigCh <- retireSignal
					synctest.Wait()
				}
				sigCh <- c.signal
				if c.signal == retireSignal {
					sigCh <- c.signal // and once more, as when its supervisor dies meanwhile
				}
				synctest.Wait()
				if claims.Load() {
					t.Error("what the worker does by itself goes on, beside that of the next worker")
				}
				if c.signal == syscall.SIGTERM {
					for address, callers := range map[string]pipes{"private": toPrivate, "public": toPublic} {
						select {
						case <-callers: // it is closed
						default:
							t.Errorf("a worker that was told to stop still takes callers at its %s address", address)
						}
					}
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
				_ = private.Close()
				time.Sleep(48 * time.Hour) // whatever ticks is over, and the bubble can end
			})
		})
	}
}

// leaving is what else a worker has to do as it is told to leave.
type leaving struct {
	public       bool          // its answers go out over the address beside, as those of a box to its laptops
	turn, begins time.Duration // so long does a turn on a websocket run, and so long after the signal does it begin
	again        bool          // the next turn begins as one ends
	renewal      time.Duration // so long does a login's renewal run
	own          bool          // it opened its address itself, so its shutdown closes that for a second time
}

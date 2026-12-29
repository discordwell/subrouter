package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"time"
)

// Questions of the daemon in this process to another box. They are no turns: each may
// be asked twice and changes nothing by that. So a box that is only slow is waited for,
// as long as whoever asks has the time, and one that a look does not find is not.

// AskFor is how long the daemon waits at most for what the boxes say about one turn. It is
// the minute after which a connection is given up on which a box confirms nothing.
var AskFor = silentAfter

const (
	answerMax = 256 << 10
	// askBeside is after how long without an answer a question goes out a second time, over a
	// new connection. Nine in ten answers have come by then (the laptop's log of 2026-12-28),
	// and a chat that has a place still gets the second one before it stops waiting.
	askBeside = 700 * time.Millisecond
)

// Answer is what a box said to a question.
type Answer struct {
	Status int
	Header http.Header
	Body   []byte
}

// Ask puts a question to a box and is its answer, or why there is none: the box is silent, or
// ctx has ended.
func (f *Front) Ask(ctx context.Context, b *Box, path string, question []byte) (*Answer, error) {
	for wait := firstPause; ; wait = min(2*wait, lookEvery) {
		if _, err := b.silent(); err != nil {
			return nil, err
		}
		answer, err := f.askTwice(ctx, b, path, question)
		switch {
		case err == nil:
			return answer, nil
		case ctx.Err() != nil:
			return nil, ctx.Err()
		}
		if _, silence := b.silent(); silence != nil {
			return nil, silence // a look has just found that out
		}
		if silence := f.look(ctx, b); silence != nil {
			return nil, silence
		}
		if !pause(ctx, wait) {
			return nil, ctx.Err()
		}
	}
}

// askTwice asks over a connection that is open, if there is one, since a gateway can refuse
// new ones for minutes and let open ones pass (2026-11-19). Once that has failed or has said
// nothing for askBeside, it asks over a new one too. Of a box that is still quiet then it finds
// out whether it is there.
func (f *Front) askTwice(ctx context.Context, b *Box, path string, question []byte) (*Answer, error) {
	type said struct {
		answer *Answer
		err    error
	}
	answers, looks := make(chan said, 2), make(chan error, 1)
	ask := func(over http.RoundTripper) {
		// On its own clock: to give a question up closes the connection that it is on.
		ctx, cancel := context.WithTimeout(f.life, AskFor)
		defer cancel()
		answer, err := b.put(ctx, over, path, question)
		answers <- said{answer, err}
	}
	go ask(b.transport)
	asked, failed := 1, 0
	anew := func() {
		if asked == 1 {
			asked = 2
			go ask(b.fresh)
		}
	}
	// One timer at a time: which of two a select begins with depends on where they lie in the
	// memory, and then a made-up world of internal/edge does not come out the same twice.
	step := time.After(askBeside)
	for early := true; ; {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case a := <-answers:
			if a.err == nil {
				return a.answer, nil
			}
			if failed++; failed == 2 {
				return nil, a.err
			}
			anew()
		case <-step:
			if anew(); early {
				early, step = false, time.After(quietAfter-askBeside)
				continue
			}
			step = nil
			go func() { looks <- f.look(ctx, b) }()
		case err := <-looks:
			if err != nil {
				return nil, err
			}
			step = time.After(quietAfter)
		}
	}
}

// put is one try of a question. A process that leaves gives no answer: the one that has
// taken over does, on a new connection.
func (b *Box) put(ctx context.Context, over http.RoundTripper, path string, question []byte) (*Answer, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, b.base.String()+path, bytes.NewReader(question))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+b.token)
	request.Header["Idempotency-Key"] = nil // net/http asks again by itself on a connection that was just closed
	var conn *boxConn
	request = request.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(got httptrace.GotConnInfo) { conn, _ = got.Conn.(*boxConn) }}))
	response, err := over.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if conn != nil {
		conn.noteWorker(response.Header) // or nobody could ask what became of the next turn on it
	}
	if response.Header.Get(PackedHeader) != "" {
		b.takesPacked(response.Header) // the next turn may come before a look has asked
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, answerMax))
	if err == nil && response.StatusCode == http.StatusServiceUnavailable && response.Header.Get(ReasonHeader) == ReasonDraining {
		err = errors.New(ReasonDraining)
	}
	if err != nil {
		return nil, err
	}
	return &Answer{response.StatusCode, response.Header, body}, nil
}

// Back is closed once a silent box answers again, and is nil for one that is there or that
// nobody waits for: it has been silent for longer than a lost packet explains (Down).
func (b *Box) Back() <-chan struct{} {
	over, _ := b.silent()
	if state := b.Silence().State(time.Now()); over == nil || state == Down || state == Gone {
		return nil
	}
	return over.Done()
}

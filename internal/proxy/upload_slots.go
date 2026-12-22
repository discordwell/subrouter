package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const (
	maxLargeUploads = 4
	// largeUploadMinBytes exempts ordinary requests: smaller bodies never
	// wait for a slot.
	largeUploadMinBytes = 8 << 20
	// largeUploadMaxWait is the longest a body waits for a slot. Four bodies
	// upload in seconds, so a longer wait means the holders are stuck, and
	// the body is sent without one.
	largeUploadMaxWait = 30 * time.Second
)

// uploadSlots keeps a few huge uploads from saturating the uplink. It bounds
// bandwidth, not memory: the body is already buffered when the wait starts.
type uploadSlots struct {
	slots   chan struct{}
	maxWait time.Duration
}

func newUploadSlots(slots int, maxWait time.Duration) *uploadSlots {
	return &uploadSlots{slots: make(chan struct{}, slots), maxWait: maxWait}
}

var largeUploads = newUploadSlots(maxLargeUploads, largeUploadMaxWait)

// uploadSlotTransport holds a slot while base reads a large request body. It
// wraps one physical attempt and nothing else. Around the retry layers a slot
// was lost for good whenever a layer moved the request to another account
// before anything was sent, because the replay carries a new body and nothing
// reads or closes the first (PATCHES section 151.1). An http.Transport closes
// every body it is given, on every path.
type uploadSlotTransport struct {
	base  http.RoundTripper
	slots *uploadSlots
}

func (t uploadSlotTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// A length of zero with a body is an unknown length, and counts as large.
	if req.Body == nil || req.Body == http.NoBody || (req.ContentLength > 0 && req.ContentLength < largeUploadMinBytes) {
		return t.base.RoundTrip(req)
	}
	progressOf(req.Context()).at(phaseUploadSlot, "")
	timer := time.NewTimer(t.slots.maxWait)
	defer timer.Stop()
	select {
	case t.slots.slots <- struct{}{}:
	case <-timer.C:
		slog.Warn("no upload slot came free; sending a large request without one", "waited", t.slots.maxWait.String(), "content_length", req.ContentLength)
		return t.base.RoundTrip(req)
	case <-req.Context().Done():
		_ = req.Body.Close()
		return nil, req.Context().Err()
	}
	body := &uploadSlotBody{ReadCloser: req.Body, release: sync.OnceFunc(func() { <-t.slots.slots })}
	next := *req
	next.Body = body
	response, err := t.base.RoundTrip(&next)
	// On success the transport may still be reading the body, so the slot is
	// then left to the body's end or its Close.
	if err != nil {
		_ = body.Close()
	}
	return response, err
}

// uploadSlotBody gives its slot back when the transport is done with the
// request body. The response may stream for minutes after that.
type uploadSlotBody struct {
	io.ReadCloser
	release func()
}

func (b *uploadSlotBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.release()
	}
	return n, err
}

func (b *uploadSlotBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}

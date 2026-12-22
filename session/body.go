package session

import (
	"errors"
	"io"
	"math"
	"net/http"
	"sync"
)

// ErrBodyReleased is what a read of a released Body returns.
var ErrBodyReleased = errors.New("request body was released once its turn was answered")

// Body is a request body read into memory once for a whole turn (PATCHES
// §152). Every inspection, attempt and forward of the turn reads these bytes
// and none copies them. Release drops them for all of those at once, whatever
// request, closure or stack frame still points here.
type Body struct {
	mu       sync.Mutex
	data     []byte
	size     int64
	released bool

	inspections inspectionCache
}

// NewBody takes data over; the caller must not change it afterwards.
func NewBody(data []byte) *Body {
	return &Body{data: data, size: int64(len(data))}
}

// Size is the body's length, which outlives its bytes. A nil Body is empty.
func (b *Body) Size() int64 {
	if b == nil {
		return 0
	}
	return b.size
}

// Bytes is the body itself, not a copy. Do not keep it in a variable that
// outlives the call it is for: that would hold the bytes past Release.
func (b *Body) Bytes() ([]byte, error) {
	if b == nil {
		return nil, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.released {
		return nil, ErrBodyReleased
	}
	return b.data, nil
}

// Open returns a reader of the body from its start. It is a GetBody.
func (b *Body) Open() (io.ReadCloser, error) {
	if _, err := b.Bytes(); err != nil {
		return nil, err
	}
	return b.reader(), nil
}

func (b *Body) reader() io.ReadCloser {
	if b.Size() == 0 {
		return http.NoBody
	}
	return &bodyReader{body: b}
}

// Attach makes b the body of r and of every replay of r.
func (b *Body) Attach(r *http.Request) {
	r.Body, r.GetBody, r.ContentLength = b.reader(), b.Open, b.Size()
}

// Release drops the bytes. An upload that has begun keeps them to its end: an
// upstream may answer before it has read the whole request, and cutting the
// upload would cut that answer.
func (b *Body) Release() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.data, b.released = nil, true
	b.mu.Unlock()
}

// inspect answers from what was found earlier even after a Release.
func (b *Body) inspect(contentEncoding string, want bodyField) bodyInspection {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.released {
		return b.inspections.found
	}
	return b.inspections.inspect(b.data, bodyInspectionKey{math.MaxInt64, contentEncoding}, want)
}

// BodyFrom returns the Body that rc reads, or nil when rc is not a reader of
// one or has been read from.
func BodyFrom(rc io.Reader) *Body {
	if late, ok := rc.(interface{ Kept() *Body }); ok {
		return late.Kept() // read whole by being asked
	}
	reader, ok := rc.(*bodyReader)
	if !ok {
		return nil
	}
	reader.mu.Lock()
	defer reader.mu.Unlock()
	if reader.offset > 0 {
		return nil
	}
	return reader.body
}

// bodyReader is one pass over a Body. It holds the bytes from its first read
// to its last, or to its Close, and otherwise only points at the Body.
type bodyReader struct {
	mu     sync.Mutex
	body   *Body
	data   []byte
	offset int
}

func (r *bodyReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if int64(r.offset) == r.body.size {
		return 0, io.EOF
	}
	if r.data == nil {
		data, err := r.body.Bytes()
		if err != nil {
			return 0, err
		}
		r.data = data
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	if r.offset == len(r.data) {
		r.data = nil
	}
	return n, nil
}

func (r *bodyReader) Close() error {
	r.mu.Lock()
	r.data = nil
	r.mu.Unlock()
	return nil
}

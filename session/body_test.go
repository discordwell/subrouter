package session

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAReleasedBodyFinishesTheUploadsUnderWayAndStartsNoMore(t *testing.T) {
	const sent = `{"model":"claude-opus-5-5","messages":[]}`
	body := NewBody([]byte(sent))
	r, err := http.NewRequest(http.MethodPost, "/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	body.Attach(r)
	if r.ContentLength != int64(len(sent)) {
		t.Fatalf("ContentLength = %d, want %d", r.ContentLength, len(sent))
	}
	if model := ExtractModel(r, 1<<20); model != "claude-opus-5-5" {
		t.Fatalf("model = %q", model)
	}
	if BodyFrom(r.Body) != body {
		t.Fatal("an inspected body is no longer the shared one")
	}

	begun := make([]byte, 5)
	if _, err := io.ReadFull(r.Body, begun); err != nil {
		t.Fatal(err)
	}
	unread, err := r.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	body.Release()

	// The upstream answered before it had read the whole request.
	rest, err := io.ReadAll(r.Body)
	if err != nil || string(begun)+string(rest) != sent {
		t.Fatalf("the upload under way read %q, %v; want all of %q", string(begun)+string(rest), err, sent)
	}
	if _, err := io.ReadAll(unread); !errors.Is(err, ErrBodyReleased) {
		t.Fatalf("an upload begun after the release read with error %v, want ErrBodyReleased", err)
	}
	if _, err := r.GetBody(); !errors.Is(err, ErrBodyReleased) {
		t.Fatalf("GetBody after the release: error %v, want ErrBodyReleased", err)
	}
}

func TestAKeptBodyCanBeReadAgainAfterAFailedAttemptClosedIt(t *testing.T) {
	const sent = `{"model":"m"}`
	reader, err := NewBody([]byte(sent)).Open()
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	if got, err := io.ReadAll(reader); err != nil || string(got) != sent {
		t.Fatalf("read %q, %v after a Close; want %q", got, err, sent)
	}
	var none *Body
	r, _ := http.NewRequest(http.MethodGet, "/v1/models", strings.NewReader("x"))
	none.Attach(r)
	if r.Body != http.NoBody || r.ContentLength != 0 {
		t.Fatalf("a nil Body attached %v with length %d, want no body", r.Body, r.ContentLength)
	}
}

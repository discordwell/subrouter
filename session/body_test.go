package session

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The bytes of a turn are dropped as soon as its answer begins. A provider may answer before it has read everything,
// and to cut that upload would cut its answer. Nothing else may begin to send the turn again.
func TestAReleasedBodyFinishesTheUploadsUnderWayAndStartsNoMore(t *testing.T) {
	const sent = `{"model":"claude-opus-5-5","messages":[]}`
	body := NewBody([]byte(sent))
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	r.Header.Set("Content-Type", "application/json")
	body.Attach(r)
	r.Body.Close() // as a try does that fails before it has sent anything
	if model := ExtractModel(r, 1<<20); model != "claude-opus-5-5" || BodyFrom(r.Body) != body {
		t.Fatalf("after a try that sent nothing it names %q, or is another one", model)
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
	if rest, err := io.ReadAll(r.Body); err != nil || string(begun)+string(rest) != sent {
		t.Errorf("the upload under way sent %q%q (%v)", begun, rest, err)
	}
	_, late := io.ReadAll(unread)
	if _, anew := r.GetBody(); !errors.Is(late, ErrBodyReleased) || !errors.Is(anew, ErrBodyReleased) {
		t.Errorf("uploads after the release: %v and %v", late, anew)
	}
}

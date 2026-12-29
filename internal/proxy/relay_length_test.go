package proxy

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/relay"
)

// A relay says how long a packed body is once unpacked, and the box sets that
// much memory aside before it has seen a byte. A length past what a turn may
// have is refused, and reserves nothing.
func TestARelaysLengthIsHeldToWhatATurnMayHave(t *testing.T) {
	for _, length := range []int64{replayablePostMaxBodyBytes + 1, 1 << 40, 1 << 62} {
		budget := &bodyBudget{limit: 1 << 20}
		s := Server{bodies: budget}
		reached := false
		handler := s.keepTurnBody(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:31415/v1/messages", strings.NewReader("{}"))
		r.RemoteAddr = "127.0.0.1:1"
		r.Header.Set(relay.ReachesHeader, "")
		r.Header.Set(relay.PackedHeader, relay.PackedZstd+" "+strconv.FormatInt(length, 10))
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, r)
		if answer.Code != http.StatusRequestEntityTooLarge || reached {
			t.Errorf("a body of %d bytes: answered %d, handled %v; want 413 and not handled", length, answer.Code, reached)
		}
		if kept := budget.status(); kept["kept_bytes"] != 0 || kept["turns"] != 0 {
			t.Errorf("a refused body of %d bytes keeps %v", length, kept)
		}
	}
}

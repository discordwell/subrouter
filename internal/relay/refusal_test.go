package relay

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// doorBox answers "a" or "b" and refuses the token for as many turns as it is
// told, as a box's gate does: before it reads the body.
type doorBox struct {
	name    string
	refuses atomic.Int32
	spent   atomic.Bool
	ran     atomic.Int32
}

func (b *doorBox) ServeHTTP(w http.ResponseWriter, in *http.Request) {
	switch {
	case b.refuses.Load() > 0:
		b.refuses.Add(-1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case b.spent.Load():
		http.Error(w, "no non-exhausted claude accounts available; next account frees up in 2h (retry after 7200s)", http.StatusServiceUnavailable)
	default:
		_, _ = io.Copy(io.Discard, in.Body)
		b.ran.Add(1)
		_, _ = io.WriteString(w, b.name)
	}
}

const forGood = 1 << 20

// A box that refuses the relay's token ran nothing, whether the body was sent to
// it or not. The client never reads its 401: Claude Code and Codex would take it
// for their own login's.
func TestNoClientReadsThatABoxRefusesTheToken(t *testing.T) {
	long := bytes.Repeat([]byte("x"), 1<<20)
	setUp := func(t *testing.T) (r *Relay, address string, home, other *doorBox, homeBox *Box) {
		a, b := &doorBox{name: "a"}, &doorBox{name: "b"}
		r, address = someBoxes(t, a.ServeHTTP, b.ServeHTTP)
		status, answer := sendTurn(t, address, long)
		if status != http.StatusOK {
			t.Fatalf("the first turn: %d %q", status, answer)
		}
		if answer == "a" {
			return r, address, a, b, r.boxes[0]
		}
		return r, address, b, a, r.boxes[1]
	}

	t.Run("for a moment, and the chat stays", func(t *testing.T) {
		_, address, home, other, _ := setUp(t)
		home.refuses.Store(3)
		for range 2 {
			if status, answer := sendTurn(t, address, long); status != http.StatusOK || answer != home.name {
				t.Errorf("%d %q, want its own box %q", status, answer, home.name)
			}
		}
		if other.ran.Load() != 0 || home.ran.Load() != 3 {
			t.Errorf("its box ran %d turns and the other one %d, want 3 and 0", home.ran.Load(), other.ran.Load())
		}
	})
	t.Run("for good, and the chat goes on elsewhere", func(t *testing.T) {
		_, address, home, other, homeBox := setUp(t)
		home.refuses.Store(forGood)
		homeBox.refusal.Heard(http.StatusUnauthorized, http.Header{}, time.Now().Add(-2*refusalPasses))
		began := time.Now()
		if status, answer := sendTurn(t, address, long); status != http.StatusOK || answer != other.name || time.Since(began) > 5*time.Second {
			t.Errorf("%d %q after %v, want %q at once", status, answer, time.Since(began), other.name)
		}
	})
	t.Run("everywhere", func(t *testing.T) {
		r, address, home, other, _ := setUp(t)
		home.refuses.Store(forGood)
		other.refuses.Store(forGood)
		for _, box := range r.boxes {
			box.refusal.Heard(http.StatusUnauthorized, http.Header{}, time.Now().Add(-2*refusalPasses))
		}
		wantSaid(t, r, turnAnswer(t, address, "s1", long, false))
		wantSaid(t, r, turnAnswer(t, address, "a new chat", long, false))
		wantSaid(t, r, turnAnswer(t, address, "a socket", nil, true))
	})
	t.Run("at one box, and the other has no room", func(t *testing.T) {
		r, address, home, other, homeBox := setUp(t)
		home.refuses.Store(forGood)
		other.spent.Store(true)
		homeBox.refusal.Heard(http.StatusUnauthorized, http.Header{}, time.Now().Add(-2*refusalPasses))
		for _, chat := range []string{"s1", "a new chat"} {
			got := turnAnswer(t, address, chat, long, false)
			if got.status != http.StatusServiceUnavailable || !strings.Contains(got.body, homeBox.base.Host) || !strings.Contains(got.body, "retry after 7200s") {
				t.Errorf("%s: %d %q, want a 503 with what each box says", chat, got.status, got.body)
			}
		}
		_ = r
	})
}

type turnAnswered struct {
	status int
	header http.Header
	body   string
}

func turnAnswer(t *testing.T, address, chat string, body []byte, socket bool) turnAnswered {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, address+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if socket {
		request, _ = http.NewRequest(http.MethodGet, address+"/v1/responses", nil)
		request.Header.Set("Connection", "Upgrade")
		request.Header.Set("Upgrade", "websocket")
	}
	request.Header.Set("X-Claude-Code-Session-Id", chat)
	response, err := (&http.Client{Timeout: 20 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	read, _ := io.ReadAll(response.Body)
	return turnAnswered{response.StatusCode, response.Header, string(read)}
}

// wantSaid wants an answer that the client tries again, that names each box and
// says what helps, in no word that Claude Code reads as its own login's end.
func wantSaid(t *testing.T, r *Relay, got turnAnswered) {
	t.Helper()
	if got.status != http.StatusServiceUnavailable || got.header.Get("Retry-After") == "" {
		t.Errorf("%d %q, want a 503 that is tried again", got.status, got.body)
	}
	for _, box := range r.boxes {
		if !strings.Contains(got.body, box.base.Host) {
			t.Errorf("%q does not name %s", got.body, box.base.Host)
		}
	}
	if !strings.Contains(got.body, "subrouter token mint") {
		t.Errorf("%q does not say what helps", got.body)
	}
	for _, word := range []string{"revoked", "oauth", "expired", "authentication_error", "unauthorized"} {
		if strings.Contains(strings.ToLower(got.body), word) {
			t.Errorf("%q says %q, which Claude Code takes for its own login", got.body, word)
		}
	}
}

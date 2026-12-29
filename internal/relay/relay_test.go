package relay

import (
	"bytes"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A box that takes nothing more of a turn, and answers what else it is asked, is given up after silentAfter, where the
// turn waited for as long as its client did. Only the system itself can end such a connection, so this one is real.
func TestASilentBoxIsGivenUp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs TCP_USER_TIMEOUT")
	}
	defer func(before time.Duration) { silentAfter = before }(silentAfter)
	silentAfter = time.Second
	stop := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, in *http.Request) {
		if in.Method == http.MethodPost {
			_, _ = in.Body.Read(make([]byte, 1))
			<-stop
		}
	}))
	server.StartTLS()
	defer server.Close()
	defer close(stop)
	box, err := ParseBox(server.URL+"#"+strings.Repeat("a", 64), func(string) *tls.Config { return &tls.Config{InsecureSkipVerify: true} })
	if err != nil {
		t.Fatal(err)
	}
	f := NewFront(t.Context(), func() []*Box { return []*Box{box} }, slog.New(slog.DiscardHandler))
	go f.Run()
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(bytes.Repeat([]byte("x"), 32<<20)))
	r.Header.Set("X-Claude-Code-Session-Id", "s1")
	answer, started := httptest.NewRecorder(), time.Now()
	f.ServeHTTP(answer, r)
	if took := time.Since(started); answer.Code != http.StatusBadGateway || took > 20*time.Second {
		t.Fatalf("%d %q after %v, want 502", answer.Code, answer.Body, took)
	}
}

package relay

import (
	"bytes"
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

// someBoxes is a front to boxes that answer with serve over a real network, and its
// address.
func someBoxes(t *testing.T, serve ...http.HandlerFunc) (*Front, string) {
	t.Helper()
	var boxes []*Box
	for i, serve := range serve {
		server := httptest.NewUnstartedServer(serve)
		server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
		server.StartTLS()
		t.Cleanup(server.Close)
		box, err := ParseBox(server.URL+"#"+strings.Repeat(string("ab"[i]), 64), func(string) *tls.Config { return &tls.Config{InsecureSkipVerify: true} })
		if err != nil {
			t.Fatal(err)
		}
		box.Know("token")
		boxes = append(boxes, box)
	}
	f := NewFront(t.Context(), func() []*Box { return boxes }, slog.New(slog.DiscardHandler))
	go f.Run()
	address := httptest.NewServer(f)
	t.Cleanup(address.Close)
	return f, address.URL
}

func sendTurn(t *testing.T, address string, body []byte) (status int, answer string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, address+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Claude-Code-Session-Id", "s1")
	response, err := (&http.Client{Timeout: 20 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	read, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(read)
}

// A box that takes nothing more of a turn, and answers what else it is asked, is given
// up after silentAfter, where the turn waited for as long as its client did.
func TestASilentBoxIsGivenUp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs TCP_USER_TIMEOUT")
	}
	defer func(before time.Duration) { silentAfter = before }(silentAfter)
	silentAfter = time.Second
	stop := make(chan struct{})
	defer close(stop)
	_, address := someBoxes(t, func(_ http.ResponseWriter, in *http.Request) {
		if in.Method != http.MethodPost {
			return
		}
		_, _ = in.Body.Read(make([]byte, 1))
		<-stop
	})
	started := time.Now()
	status, answer := sendTurn(t, address, bytes.Repeat([]byte("x"), 32<<20))
	if status != http.StatusBadGateway {
		t.Fatalf("%d %q after %v, want 502", status, answer, time.Since(started))
	}
}

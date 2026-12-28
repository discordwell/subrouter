package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/discordwell/subrouter/internal/pieces"
)

// What a turn waits for on the client machine's link, measured by link-cost.sh
// in a container with a delayed link. LINK_BOX runs the box's end,
// LINK_CLIENT=address the client's.

const linkTurns = 9

// TestLinkBox stands for a box: it reads the body, unpacks it, and answers.
func TestLinkBox(t *testing.T) {
	address := os.Getenv("LINK_BOX")
	if address == "" {
		t.Skip("run by link-cost.sh")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(PackedHeader, PackedPieces)
		started := time.Now()
		body := io.Reader(r.Body)
		if r.Header.Get(PackedHeader) != "" {
			unpack, err := zstd.NewReader(r.Body, zstd.WithDecoderConcurrency(1))
			if err != nil {
				t.Error(err)
				return
			}
			defer unpack.Close()
			body = unpack
		}
		n, _ := io.Copy(io.Discard, body)
		w.Header().Set("X-Upload-Ms", strconv.FormatInt(time.Since(started).Milliseconds(), 10))
		w.Header().Set("X-Upload-Bytes", strconv.FormatInt(n, 10))
		_, _ = io.WriteString(w, "ok")
	}))
	_ = srv.Listener.Close()
	srv.Listener = listener
	srv.StartTLS()
	sum := sha256.Sum256(srv.Certificate().Raw)
	if err := os.WriteFile(os.Getenv("LINK_PIN"), []byte(hex.EncodeToString(sum[:])), 0o600); err != nil {
		t.Fatal(err)
	}
	select {}
}

func TestLinkClient(t *testing.T) {
	address := os.Getenv("LINK_CLIENT")
	if address == "" {
		t.Skip("run by link-cost.sh")
	}
	pin, err := os.ReadFile(os.Getenv("LINK_PIN"))
	if err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(os.Getenv("LINK_TEXT"))
	if err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(string(text))
	body := append([]byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":`), quoted...)
	body = append(body, `}]}`...)
	pinned := func(string) *tls.Config {
		return &tls.Config{InsecureSkipVerify: true, VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if sum := sha256.Sum256(raw[0]); hex.EncodeToString(sum[:]) != string(pin) {
				return errors.New("another certificate")
			}
			return nil
		}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A relay for each way, so that each has a connection that was idle since
	// its own last turn, as an agent's is.
	relayed := func(packed bool) string {
		box, err := ParseBox("https://"+address+"#"+string(pin), pinned)
		if err != nil {
			t.Fatal(err)
		}
		box.Know("token")
		r := NewFront(ctx, func() []*Box { return []*Box{box} }, slog.New(slog.DiscardHandler))
		go r.Run()
		time.Sleep(2 * time.Second)
		box.unpacks.Store(packed)
		front := httptest.NewServer(r)
		t.Cleanup(front.Close)
		return front.URL
	}
	plain := relayed(false)
	packed := relayed(true)
	unplaced := relayed(true)

	direct := func(keepAlive bool) *http.Client {
		return &http.Client{Transport: &http.Transport{TLSClientConfig: pinned(""), DisableKeepAlives: !keepAlive, DisableCompression: true,
			// What stunnel, the tunnel before the relay, writes at once.
			WriteBufferSize: 16 << 10}}
	}
	send := func(client *http.Client, url, session string) (upload, first int) {
		request, _ := http.NewRequest(http.MethodPost, url+"/v1/messages", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Claude-Code-Session-Id", session)
		started := time.Now()
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		first = int(time.Since(started).Milliseconds())
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if got := response.Header.Get("X-Upload-Bytes"); got != strconv.Itoa(len(body)) {
			t.Fatalf("the box read %s bytes of %d", got, len(body))
		}
		upload, _ = strconv.Atoi(response.Header.Get("X-Upload-Ms"))
		return upload, first
	}
	ways := []struct {
		label  string
		client *http.Client
		url    string
		placed bool
	}{
		{"before: a new connection each turn", direct(false), "https://" + address, true},
		{"before: a connection kept open", direct(true), "https://" + address, true},
		{"relay, nothing compressed", http.DefaultClient, plain, true},
		{"relay", http.DefaultClient, packed, true},
		{"relay, the first turn of a session", http.DefaultClient, unplaced, false},
	}
	uploads, firsts := make([][]int, len(ways)), make([][]int, len(ways))
	// The ways take turns, so that what the machine or the kernel does
	// meanwhile falls on all of them. The first round opens the connections.
	for round := range linkTurns + 1 {
		for i, way := range ways {
			session := "s" + strconv.Itoa(i)
			if !way.placed {
				session += "-" + strconv.Itoa(round)
			}
			time.Sleep(2 * time.Second)
			upload, first := send(way.client, way.url, session)
			if round > 0 {
				uploads[i], firsts[i] = append(uploads[i], upload), append(firsts[i], first)
			}
		}
	}
	fmt.Printf("%s: a body of %.1f MB, %d turns each\n", os.Getenv("LINK_LABEL"), float64(len(body))/1e6, linkTurns)
	for i, way := range ways {
		slices.Sort(uploads[i])
		slices.Sort(firsts[i])
		fmt.Printf("%-36s upload %5d ms (%4d to %4d)   answer begins after %5d ms (%4d to %4d)\n", way.label,
			uploads[i][linkTurns/2], uploads[i][0], uploads[i][linkTurns-1], firsts[i][linkTurns/2], firsts[i][0], firsts[i][linkTurns-1])
	}
	started := time.Now()
	line, _ := io.ReadAll(pieces.NewParcel(pieces.Cut(body), body))
	fmt.Printf("cut and compressed to %.2f MB in %d ms\n", float64(len(line))/1e6, time.Since(started).Milliseconds())
}

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A peer allows remotePoolAdminTimeout, three seconds, for the whole usage body.
// A box of 18 accounts sends over 200 kB of it, which did not arrive in time on
// a slow network, and its accounts then took no new session (PATCHES §148).
func TestAPeerReadsTheUsageBodyCompressed(t *testing.T) {
	now := time.Now()
	usage := map[string]string{}
	for i := range 12 {
		usage[fmt.Sprintf("b-%02d", i)] = subagentUsage(now, float64(i), float64(2*i))
	}
	box := newE2EBox(t, usage)
	var sent int
	counted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := httptest.NewRecorder()
		box.server.Handler().ServeHTTP(recorder, r)
		sent = recorder.Body.Len()
		for name, values := range recorder.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(recorder.Body.Bytes())
	}))
	t.Cleanup(counted.Close)
	pool := box.newPool()
	pool.URL = mustURL(t, counted.URL)

	got := pool.AdminGet(context.Background(), remotePoolUsagePath)
	if !got.Reachable {
		t.Fatalf("the peer could not read the box: %s", got.Err)
	}
	var rows []AccountUsageStatus
	if err := json.Unmarshal(got.Body, &rows); err != nil || len(rows) != len(usage) {
		t.Fatalf("the peer read %d rows (%v), want %d", len(rows), err, len(usage))
	}
	if sent*4 > len(got.Body) {
		t.Fatalf("%d bytes went over the network for a body of %d; want under a quarter", sent, len(got.Body))
	}

	// A caller that does not ask for it, such as curl or a script, gets the
	// body as it is.
	req, err := http.NewRequest(http.MethodGet, counted.URL+remotePoolUsagePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+pool.Token)
	resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.Header.Get("Content-Encoding") != "" || !bytes.HasPrefix(body, []byte("[")) {
		t.Fatalf("a caller that takes no compression got Content-Encoding %q and %.20q", resp.Header.Get("Content-Encoding"), body)
	}
}

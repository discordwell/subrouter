package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// On 2026-12-22 every turn of 8 MiB or more hung on a box until its client
// gave up, from minutes after each start of the daemon: a large turn moved to
// another account before it was sent never gave its upload slot back, and
// there are four. Each case moves one turn more than there are slots.
func TestLargeTurnsKeepBeingServedHoweverTheyMove(t *testing.T) {
	const sessionID = "session-large"
	pinned := func(t *testing.T, f *admissionSpillFixture) *admissionSpillFixture {
		t.Helper()
		if _, err := f.store.Put("claude", sessionID, "a@example.com", ""); err != nil {
			t.Fatal(err)
		}
		return f
	}
	cases := map[string]func(t *testing.T) http.Handler{
		"spilled off a busy account": func(t *testing.T) http.Handler {
			f := pinned(t, newAdmissionSpillFixture(t))
			f.saturate("a@example.com", 1)
			return f.handler
		},
		"failed over off a paused account": func(t *testing.T) http.Handler {
			f := pinned(t, newAdmissionSpillFixture(t))
			f.control.pause(admissionKeyFor(accounts.ProviderClaude, "a@example.com", "claude-opus"), time.Now().Add(time.Hour))
			return f.handler
		},
		// The upstream refuses the first turn without reading it. The later
		// ones find the account marked and move before anything is sent.
		"refused by the provider before the body was read": func(t *testing.T) http.Handler {
			return pinned(t, newAdmissionSpillFixtureWith(t, []string{"a@example.com", "b@example.com"}, func(w http.ResponseWriter, token string) bool {
				if token != "tok-a@example.com" {
					return false
				}
				w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
				w.Header().Set("Anthropic-Ratelimit-Unified-Reset", "4102444800")
				http.Error(w, `{"type":"error","error":{"type":"rate_limit_error"}}`, http.StatusTooManyRequests)
				return true
			})).handler
		},
		"refused by a peer": func(t *testing.T) http.Handler {
			peer := newVerdictPeer(t, accounts.ProviderClaude, verdictPeerAccount{Score: crossPoolClaudeScore("p", 0.9, 30*time.Hour)})
			refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if target := r.Header.Get(remotePoolTargetAccountHeader); target != "" {
					writeTargetRefusal(w, target, selectacct.VerdictAtCap, false, nil)
					return
				}
				peer.serve(w, r)
			}))
			t.Cleanup(refusing.Close)
			laptop := newCrossPoolLaptop(t, []selectacct.Score{crossPoolClaudeScore("a", 0.9, 150*time.Hour)}, NewRemotePool(refusing.URL, "", ""))
			t.Cleanup(func() {
				if !strings.Contains(laptop.logs.String(), "remote pool target refused") {
					t.Error("calibration: the peer never refused a turn")
				}
			})
			return laptop.server.Handler()
		},
	}
	body := `{"model":"claude-opus-4-8","messages":[],"padding":"` + strings.Repeat("x", largeUploadMinBytes) + `"}`
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			h := handler(t)
			for turn := 1; turn <= maxLargeUploads+1; turn++ {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				req := httptest.NewRequest(http.MethodPost, "http://subrouter.local/v1/messages", strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Subrouter-Agent", "claude")
				req.Header.Set("X-Subrouter-Session", sessionID)
				response := httptest.NewRecorder()
				h.ServeHTTP(response, req)
				cancel()
				if response.Code != http.StatusOK {
					t.Fatalf("large turn %d: status = %d, body=%.200s", turn, response.Code, response.Body.String())
				}
			}
		})
	}
}

// A real transport closes the body on every path, so the slot comes back
// however the attempt ends.
func TestAnUploadSlotComesBackHoweverTheAttemptEnds(t *testing.T) {
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer refuses.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	stalled := make(chan struct{})
	stalls := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stalled }))
	defer stalls.Close()
	defer close(stalled)

	slots := newUploadSlots(1, time.Minute)
	base := http.DefaultTransport.(*http.Transport).Clone()
	defer base.CloseIdleConnections()
	transport := uploadSlotTransport{base: base, slots: slots}
	send := func(url string, wait time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(strings.Repeat("x", largeUploadMinBytes)))
		if err != nil {
			t.Fatal(err)
		}
		response, err := transport.RoundTrip(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
		return err
	}
	comesBack := func(after string) {
		t.Helper()
		select {
		case slots.slots <- struct{}{}:
			<-slots.slots
		case <-time.After(5 * time.Second):
			t.Fatalf("the slot was not given back after %s", after)
		}
	}

	if err := send(refuses.URL, 10*time.Second); err != nil {
		t.Logf("the refusal reached the client as %v", err)
	}
	comesBack("a 429 before the body was read")
	if err := send(gone.URL, 10*time.Second); err == nil {
		t.Fatal("calibration: a dial to a closed port succeeded")
	}
	comesBack("a failed dial")
	if err := send(stalls.URL, 100*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("calibration: err = %v, want the client's deadline", err)
	}
	comesBack("a client that left during the upload")

	slots.slots <- struct{}{}
	if err := send(refuses.URL, 50*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("calibration: err = %v, want the client's deadline", err)
	}
	<-slots.slots
	comesBack("a client that left while its turn waited for the slot")
}

// Whatever holds the slots, a large request waits for one only so long.
func TestALargePostIsSentWithoutASlotWhenNoneComesFree(t *testing.T) {
	slots := newUploadSlots(1, 20*time.Millisecond)
	slots.slots <- struct{}{} // a holder that never finishes
	transport := uploadSlotTransport{slots: slots, base: bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		_, err := io.Copy(io.Discard, req.Body)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, err
	})}
	req, err := http.NewRequest(http.MethodPost, "https://example.invalid/v1/messages", strings.NewReader(strings.Repeat("x", largeUploadMinBytes)))
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(req)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("response = %v, %v; want it sent", response, err)
	}
}

package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A daemon that drains or ends makes no turn wait. What nobody held gets the provider's own answer, whole, and no word of ours that
// the daemon is leaving.
func TestARequestThatNeverHeldAnswersItsOwnFailureDuringADrainOrShutdown(t *testing.T) {
	const refusal = `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`
	for name, enter := range map[string]func(*Lifecycle){"a drain": (*Lifecycle).Drain, "a shutdown": (*Lifecycle).BeginShutdown} {
		for _, status := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, 529} {
			lifecycle, warm := NewLifecycle(), false
			rig := newHoldRig(t, holdRigOptions{hold: waitsFor(time.Minute), lifecycle: lifecycle, upstream: func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if !warm {
					warm = true
					answerOK(w, r)
					return
				}
				w.Header().Set("Retry-After", "120")
				w.Header().Set("Request-Id", "req_upstream_123")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, refusal)
			}})
			if got, _, err := rig.turn(t, t.Context(), nil); err != nil || got.StatusCode != http.StatusOK {
				t.Fatalf("the first turn: %v, %v", got, err)
			}
			enter(lifecycle)
			got, body, err := rig.post(t, t.Context(), "/v1/messages/count_tokens", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.StatusCode != status || got.Header.Get("Retry-After") != "120" || got.Header.Get("Request-Id") != "req_upstream_123" || strings.TrimSpace(body) != refusal {
				t.Errorf("during %s a %d is answered as %d, %v, %q", name, status, got.StatusCode, got.Header, body)
			}
		}
	}
}

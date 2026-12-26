package proxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const heldUpstream503Body = `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`

func TestARequestThatNeverHeldAnswersItsOwnFailureDuringADrainOrShutdown(t *testing.T) {
	for _, state := range []struct {
		name  string
		enter func(*Lifecycle)
	}{{"drain", (*Lifecycle).Drain}, {"shutdown", (*Lifecycle).BeginShutdown}} {
		for _, status := range []int{500, 503, 504, 429, 529} {
			lifecycle := NewLifecycle()
			warm := false
			rig := newHoldRig(t, holdRigOptions{
				hold: waitsFor(time.Minute),
				upstream: func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if !warm {
						warm = true
						answerOK(w, r)
						return
					}
					w.Header().Set("Retry-After", "120")
					w.Header().Set("Request-Id", "req_upstream_123")
					w.WriteHeader(status)
					_, _ = w.Write([]byte(heldUpstream503Body))
				},
				lifecycle: lifecycle,
			})
			if resp, _, err := rig.turn(t, context.Background(), nil); err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("warming the session: %v, %v", resp, err)
			}
			state.enter(lifecycle)
			resp, body, err := rig.post(t, context.Background(), "/v1/messages/count_tokens", nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != status || resp.Header.Get("Retry-After") != "120" ||
				resp.Header.Get("Request-Id") != "req_upstream_123" || strings.TrimSpace(body) != heldUpstream503Body {
				t.Errorf("during a %s, an unheld %d answered %d, Retry-After %q, Request-Id %q, body %q; want the upstream's answer as it was",
					state.name, status, resp.StatusCode, resp.Header.Get("Retry-After"), resp.Header.Get("Request-Id"), body)
			}
			if got := rig.countLog("proxy hold ended"); got != 0 {
				t.Errorf("during a %s, an unheld %d logged %d hold ends; logs:\n%s", state.name, status, got, rig.logs.String())
			}
		}
	}
}

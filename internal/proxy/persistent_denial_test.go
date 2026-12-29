package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// Anthropic can say inside a stream, after a 200, that it has barred an account's organization. The client sees nothing of it: its
// turn is answered by another account. The story a-login-is-barred-and-can-be-renewed has the plain refusal, and what ends it.
func TestADenialInsideAStreamMovesTheTurnBeforeTheClientSeesIt(t *testing.T) {
	setAutoResetForTest(t, AutoResetOff, true)
	d := newAutoResetClaude(t, map[string]*autoResetProfile{"barred": {week: 5, turn: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"permission_error\",\"details\":{\"error_code\":\"oauth_not_allowed_for_organization\"}}}\n\n")
	}}, "spare": {week: 40}})
	d.pinSession("chat", "barred")
	if answer := d.turn("chat", opusModel, ""); answer.status != http.StatusOK || !strings.Contains(answer.body, "msg_spare") || strings.Contains(answer.body, "permission_error") {
		t.Errorf("the client gets %d %s, served by %v", answer.status, answer.body, d.servedList())
	}
	if next := d.servedBy("another chat"); next != "spare" {
		t.Errorf("the next chat goes to %s", next)
	}
}

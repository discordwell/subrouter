package transcript

import (
	"net/http"
	"testing"
)

// A transcript keeps each header that a reader needs and none that lets somebody in. A new header is kept away by a part of its
// name, so nobody has to think of this place.
func TestNoHeaderWithACredentialIsKept(t *testing.T) {
	for name, kept := range map[string]bool{
		"Authorization": false, "X-Api-Key": false, "Api-Key": false, "Cookie": false, "Set-Cookie": false, "X-Subrouter-Lease": false,
		"X-Subrouter-Admin-Token": false, "X-Of-Tomorrow-Token": false, "X-Claude-Code-Ide-Authorization": false, "X-Subrouter-User-Email": false,
		"X-Claude-Code-Session-Id": true, "Anthropic-Beta": true, "Anthropic-Ratelimit-Input-Tokens-Remaining": true, "Request-Id": true, "Chatgpt-Account-Id": true,
	} {
		if got := RedactedHeaders(http.Header{name: {"value"}})[name]; len(got) != 1 || (got[0] == "value") != kept {
			t.Errorf("%s is written as %q, want it kept: %t", name, got, kept)
		}
	}
}

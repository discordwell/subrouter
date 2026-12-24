package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The usage body goes compressed to a peer that asks for it (PATCHES §148, the
// story a-box-over-a-thin-line). A caller that does not ask, such as curl or a
// script, gets it as it is.
func TestACallerThatTakesNoCompressionGetsNone(t *testing.T) {
	usage := map[string]string{}
	for i := range 12 {
		usage[fmt.Sprintf("b-%02d", i)] = subagentUsage(time.Now(), float64(i), float64(2*i))
	}
	handler := newE2EBox(t, usage).server.Handler()
	for _, encoding := range []string{"", "gzip"} {
		req := loopbackRequest(http.MethodGet, remotePoolUsagePath, "")
		if encoding != "" {
			req.Header.Set("Accept-Encoding", encoding)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); rec.Code != http.StatusOK || got != encoding || strings.HasPrefix(rec.Body.String(), "[") != (encoding == "") {
			t.Errorf("asked with Accept-Encoding %q the answer is %d, Content-Encoding %q, %.20q", encoding, rec.Code, got, rec.Body)
		}
	}
}

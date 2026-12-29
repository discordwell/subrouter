package proxy

import (
	"io"
	"maps"
	"net/http"
	"testing"
	"time"
)

// A Fable turn that this daemon sends on as Opus is on the books as what its client asked for: after an Opus turn the cache was
// built anew because the client changed the model, and not for a reason that nobody knows.
func TestALocallyRewrittenTurnRecordsTheClientsModel(t *testing.T) {
	laptop := newE2ELaptop(t, map[string]string{"own": subagentUsage(time.Now(), 66, 100)}, nil)
	laptop.upstream.setAnswer(func(_ string, w http.ResponseWriter) bool {
		w.Header().Set("Content-Type", "application/json") // it wrote more of the cache than it read
		_, _ = io.WriteString(w, `{"type":"message","model":"`+subagentOpus+`","usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5000,"output_tokens":20}}`)
		return true
	})
	recorder := NewTokenUsageRecorder("", nil)
	laptop.server.TokenUsage = recorder
	front := newProxyTestServer(t, laptop.server.Handler())
	for i, body := range []string{`{"model":"` + subagentOpus + `","messages":[{"role":"user","content":"hi"}]}`, subagentFableTurn} {
		subagentE2ETurn(t, front.URL, "local", body, "", nil)
		awaitTokenUsageRequests(t, recorder, int64(i+1))
	}
	opus := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.Model == subagentOpus })
	if want := map[string]int64{"first": 1, "model": 1}; opus.Requests != 2 || !maps.Equal(opus.CacheRebuilds, want) {
		t.Errorf("%d turns on Opus built the cache anew for %v, want 2 for %v", opus.Requests, opus.CacheRebuilds, want)
	}
}

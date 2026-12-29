package proxy

import (
	"io"
	"maps"
	"net/http"
	"testing"
	"time"
)

// clientModelRebuild is a Claude answer naming model whose usage is a
// rebuild: it wrote more of the cache than it read.
func clientModelRebuild(model string) string {
	return `{"id":"msg","type":"message","role":"assistant","model":"` + model + `","content":[{"type":"text","text":"hi"}],` +
		`"stop_reason":"end_turn","usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5000,"output_tokens":20}}`
}

// A turn this daemon rewrites to Opus and serves itself records the Fable the
// client asked for: after an Opus turn, it rebuilds for the client's change of
// model. Recording the rewritten Opus would read other.
func TestALocallyRewrittenTurnRecordsTheClientsModel(t *testing.T) {
	laptop := newE2ELaptop(t, map[string]string{"own": subagentUsage(time.Now(), 66, 100)}, nil)
	laptop.upstream.setAnswer(func(_ string, w http.ResponseWriter) bool {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, clientModelRebuild(subagentOpus))
		return true
	})
	recorder := NewTokenUsageRecorder("", nil)
	laptop.server.TokenUsage = recorder
	front := newProxyTestServer(t, laptop.server.Handler())
	subagentE2ETurn(t, front.URL, "local", `{"model":"`+subagentOpus+`","messages":[{"role":"user","content":"hi"}]}`, "", nil)
	awaitTokenUsageRequests(t, recorder, 1)
	subagentE2ETurn(t, front.URL, "local", subagentFableTurn, "", nil)
	awaitTokenUsageRequests(t, recorder, 2)
	if lines := e2eLogLines(laptop.logs, fableRankSubstitution); len(lines) != 1 || lines[0]["stage"] != "pool_selection" {
		t.Fatalf("substitution lines %v; want the Fable turn rewritten at pool selection", lines)
	}
	opus := singleTokenUsageRow(t, recorder, func(row TokenUsageRow) bool { return row.Model == subagentOpus })
	if want := map[string]int64{"first": 1, "model": 1}; opus.Requests != 2 || !maps.Equal(opus.CacheRebuilds, want) {
		t.Fatalf("the Opus row has %d turns rebuilding for %v; want 2 for %v", opus.Requests, opus.CacheRebuilds, want)
	}
}

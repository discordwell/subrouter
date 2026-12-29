package proxy

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// Azure is paid by the token, and `sr spend` shows it. A turn is booked once, with why it went there, and also when its client
// left in the middle.
func TestEachTurnAtAzureIsBookedOnce(t *testing.T) {
	const usage = `"model":"gpt-5.3-codex","usage":{"input_tokens":2000,"output_tokens":20,"input_tokens_details":{"cached_tokens":1500}}`
	_, azure := azureCodexTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if turn, _ := io.ReadAll(r.Body); !strings.Contains(string(turn), "stream") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"response",`+usage+`}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.in_progress","response":{`+usage+"}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	server := azureCodexFallbackServer(t, azure, mustURL(t, "https://chatgpt.com/backend-api/codex"), 0)
	server.AzureCodex.CostLogPath = filepath.Join(t.TempDir(), "azure-cost.jsonl")
	daemon := httptest.NewServer(server.Handler())
	defer daemon.Close()
	for _, turn := range []string{`{"model":"gpt-5.6-codex","session_id":"a"}`, `{"model":"gpt-5.6-codex","session_id":"b","stream":true}`} {
		response, err := http.Post(daemon.URL+"/responses", "application/json", strings.NewReader(turn))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bufio.NewReader(response.Body).ReadString('}'); err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d, %v", turn, response.StatusCode, err)
		}
		response.Body.Close()
	}
	var booked AzureCodexCostSummary
	waitFor(t, "both turns on the page", func() bool {
		page := httptest.NewRecorder()
		server.Handler().ServeHTTP(page, loopbackAdminRequest(http.MethodGet, "/_subrouter/azure-codex-cost", nil))
		_ = json.Unmarshal(page.Body.Bytes(), &booked)
		return booked.Requests >= 2
	})
	one := azureCodexUsage{InputTokens: 2000, CachedTokens: 1500, OutputTokens: 20}.costUSD("gpt-5.3-codex")
	if booked.Requests != 2 || booked.CachedTokens != 3000 || booked.ByReason["no_usable_account"] != 2 || booked.ByModel["gpt-5.3-codex"].Requests != 2 || one == 0 || booked.TotalUSD != 2*one {
		t.Errorf("the page says %+v, want two turns at $%v each", booked, one)
	}
}

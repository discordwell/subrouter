package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// A Codex turn that keeps its account at capacity is sent again there for minutes, with seconds between the tries, and then its
// client gets the refusal. The minutes count from the first try, however long each takes. Where Azure or an exit can take the turn
// that comes after seconds. A client that leaves ends the wait, and is not counted among those who wait any more.
func TestATurnWaitsForRoomAtCapacityAndNotForEver(t *testing.T) {
	azure := &AzureCodexConfig{Endpoints: []AzureCodexEndpoint{{BaseURL: mustParseURL(t, "https://azure.example/openai/v1"), APIKey: "key"}}}
	exit := &CodexEgressConfig{Proxies: []*url.URL{mustParseURL(t, "http://egress.example:3128")}}
	wait := config.InForce().CapacityWait.Duration
	for name, c := range map[string]struct {
		server      Server
		takes       time.Duration // each try
		leaves      time.Duration // after so long, if it does
		least, most time.Duration
	}{
		"nobody else":                 {Server{}, 0, 0, time.Minute, wait},
		"each try takes long":         {Server{}, wait / 3, 0, wait / 2, wait * 3 / 2},
		"Azure":                       {Server{AzureCodex: azure}, 0, 0, time.Second, codexCapacityQuickBudget},
		"an exit":                     {Server{CodexEgress: exit}, 0, 0, time.Second, codexCapacityQuickBudget},
		"its client leaves meanwhile": {Server{}, 0, 20 * time.Second, 20 * time.Second, 20 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			began, tries, held := time.Now(), 0, new(atomic.Int64)
			c.server.CodexOverloadFailover, c.server.overloadHeld = &CodexOverloadFailoverConfig{}, held
			waits := codexOverloadFailoverTransport{server: &c.server, account: "a", poolModel: "gpt-6-astra", base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tries++; r.Context().Err() != nil {
					t.Errorf("%s: OpenAI is asked for a client that has left", name)
				}
				time.Sleep(c.takes)
				refusal := httptest.NewRecorder()
				codexEgressWriteOverloaded(refusal)
				return refusal.Result(), nil
			})}
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			if c.leaves > 0 {
				time.AfterFunc(c.leaves, func() {
					if held.Load() != 1 {
						t.Errorf("%s: %d turns count as waiting, want the one", name, held.Load())
					}
					leave()
				})
			}
			turn, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://chatgpt.example/responses", strings.NewReader("{}"))
			response, err := waits.RoundTrip(turn)
			if err != nil {
				t.Fatal(name, err)
			}
			response.Body.Close()
			waited := time.Since(began)
			if waited < c.least || waited > c.most || tries < 2 || tries > 6+int(waited/(5*time.Second)) || held.Load() != 0 {
				t.Errorf("%s: %d tries in %v, want a few each minute until %v; %d turns still count as waiting", name, tries, waited, c.most, held.Load())
			}
		})
	}
}

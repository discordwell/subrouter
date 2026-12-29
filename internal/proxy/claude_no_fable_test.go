package proxy

import (
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// noFablePlan is Anthropic for a setup token: it may not read its usage, and
// each model answers as given.
type noFablePlan struct {
	fable, sonnet http.Response
	asked         []string
}

func (p *noFablePlan) RoundTrip(r *http.Request) (*http.Response, error) {
	answer, body := p.sonnet, `{"error":{"type":"rate_limit_error","details":{"error_code":"credits_required"}}}`
	sent := ""
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		sent = string(raw)
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/api/oauth/usage"):
		answer, body = http.Response{StatusCode: http.StatusForbidden}, `{"error":{"type":"permission_error","details":{"error_code":"oauth_scope_insufficient"}}}`
	case strings.Contains(sent, models.Fable):
		answer = p.fable
		p.asked = append(p.asked, "fable")
	default:
		p.asked = append(p.asked, "sonnet")
	}
	if answer.Status != "" {
		body = answer.Status
	}
	if answer.Header == nil {
		answer.Header = http.Header{}
	}
	answer.Body = io.NopCloser(strings.NewReader(body))
	return &answer, nil
}

// A setup token whose plan has no Fable got no turns at all: the Fable probe is
// the only reading a setup token has, and it was refused before any limit was
// named.
func TestASetupTokenWhosePlanHasNoFableGetsItsOtherTurns(t *testing.T) {
	limits := func(status, used string) http.Header {
		header := http.Header{}
		for _, window := range []string{"5h", "7d"} {
			header.Set("anthropic-ratelimit-unified-"+window+"-status", status)
			header.Set("anthropic-ratelimit-unified-"+window+"-utilization", used)
			header.Set("anthropic-ratelimit-unified-"+window+"-reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		}
		return header
	}
	noFable := http.Response{StatusCode: http.StatusTooManyRequests}
	for name, tc := range map[string]struct {
		plan  *noFablePlan
		asked string
		opus  bool // the account takes an Opus turn
	}{
		"its week has room": {&noFablePlan{fable: noFable, sonnet: http.Response{StatusCode: 200, Header: limits("allowed", "0.1")}}, "fable sonnet", true},
		"its week is spent": {&noFablePlan{fable: noFable, sonnet: http.Response{StatusCode: 429, Header: limits("rejected", "1")}}, "fable sonnet", false},
		"nothing is known":  {&noFablePlan{fable: noFable, sonnet: http.Response{StatusCode: 529}}, "fable sonnet", false},
		"a burst, not a plan without Fable": {&noFablePlan{fable: http.Response{StatusCode: 429, Status: `{"error":{"type":"rate_limit_error"}}`},
			sonnet: http.Response{StatusCode: 200, Header: limits("allowed", "0.1")}}, "fable", false},
		// On the day that Anthropic retires the Fable that the daemon asks, no setup token had a reading (found 2026-12-28).
		"no Fable is served any more": {&noFablePlan{fable: http.Response{StatusCode: 404, Status: `{"type":"error","error":{"type":"not_found_error","message":"model"}}`},
			sonnet: http.Response{StatusCode: 200, Header: limits("allowed", "0.1")}}, strings.Repeat("fable ", len(models.Versions(models.Fable))) + "sonnet", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			ref := &AccountRef{claudeStore: agentclaude.Store{Dir: filepath.Join(t.TempDir(), "claude")}}
			account := probeAccount()
			windows, _, _ := ref.FetchUsageWindowsCached(t.Context(), &http.Client{Transport: tc.plan}, account)
			if got := strings.Join(tc.plan.asked, " "); got != tc.asked {
				t.Errorf("probed %q, want %q", got, tc.asked)
			}
			takes := func(model string) bool {
				if len(windows) == 0 {
					return false
				}
				score := scoreFromUsageWindows(accounts.ProviderClaude, account.ID, windows)
				return !selectacct.NewScheduler([]selectacct.Score{score}).ForModel(models.Pool(model)).Exhausted(accounts.ProviderClaude, account.ID)
			}
			if got := takes("claude-opus-5"); got != tc.opus {
				t.Errorf("takes an Opus turn: %v, want %v; windows %+v", got, tc.opus, windows)
			}
			if takes(models.Fable) {
				t.Errorf("takes a Fable turn, which its plan refuses; windows %+v", windows)
			}
		})
	}
}

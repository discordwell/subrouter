package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §52. A box account's Fable pool entry was published fresh:false
// under a fresh account (the scheduler stamps Fresh on the account score
// only), and the laptop's peer scoring drops a row whose entry reads stale.
// Every box account with a Fable bucket was excluded from every Fable ranking
// the laptop ran.

// claudeFableBucket is the usage endpoint's Fable bucket, which the box scores
// as the claudefable pool.
func claudeFableBucket(now time.Time, used float64, reset time.Duration) string {
	return `"seven_day_oauth_apps":{"utilization":` + strconv.FormatFloat(used, 'f', -1, 64) +
		`,"resets_at":"` + now.Add(reset).UTC().Format(time.RFC3339) + `"}`
}

// realBoxPeer serves the box's REAL usage-status (claudeUsageBox: the real
// sweep, the real publisher, the real verdicts) and records each forwarded
// turn's target, answering as that account.
type realBoxPeer struct {
	mu      sync.Mutex
	targets []string
	srv     *httptest.Server
}

func newRealBoxPeer(t *testing.T, box Server) *realBoxPeer {
	t.Helper()
	p := &realBoxPeer{}
	handler := box.Handler()
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == remotePoolUsagePath || r.URL.Path == daemonHealthPath {
			handler.ServeHTTP(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)
		target := r.Header.Get(remotePoolTargetAccountHeader)
		p.mu.Lock()
		p.targets = append(p.targets, target)
		p.mu.Unlock()
		w.Header().Set(subrouterAccountHeader, target)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_box","served_by":"`+target+`"}`)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *realBoxPeer) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

func readUsageRows(t *testing.T, box Server) []remotePoolAccountUsage {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, remotePoolUsagePath, nil)
	req.Header.Set("Authorization", "Bearer admin")
	recorder := httptest.NewRecorder()
	box.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("usage-status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var rows []remotePoolAccountUsage
	if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// End to end: a box account with Fable left, measured and published by the
// real box, must be a candidate when the laptop places a Fable session.
// Before §52 it was excluded at remotePoolNormalized.score, so a laptop with a
// usable local account kept the session local, and one with none sent it
// UNTARGETED (the last resort, the box placing it by its own rules).
func TestABoxFablePoolRowIsACandidateForALaptopFableSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		local []selectacct.Score
	}{
		// Steady local week (half left, rolling in 150h) against a box account
		// rolling in 30h with 80% left: the box account wins on pace, even
		// after local's 2x.
		{name: "local fable usable", local: []selectacct.Score{crossPoolClaudeScore("loc", 0.5, 150*time.Hour)}},
		// A zero-local-account machine: the peer chain ranks the box alone.
		{name: "no local accounts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			box, _, _ := claudeUsageBox(t, map[string]string{
				"boxfable": claudeUsageJSON(now, 10, 150*time.Minute, 20, 30*time.Hour, claudeFableBucket(now, 10, 30*time.Hour)),
			}, nil)
			// Calibration: the box's own claudefable verdict admits the
			// account, so a drop below is the freshness and nothing else.
			rows := readUsageRows(t, box)
			if len(rows) != 1 || rows[0].Normalized.Fresh == nil || !*rows[0].Normalized.Fresh {
				t.Fatalf("calibration: the box row is not published fresh: %+v", rows)
			}
			pool, ok := rows[0].Normalized.Pools[selectacct.ModelKey(agentclaude.FableFeature)]
			if !ok || pool.NewSession == nil || !pool.NewSession.Eligible {
				t.Fatalf("calibration: the box's claudefable verdict does not admit boxfable: %+v", rows[0].Normalized.Pools)
			}

			peer := newRealBoxPeer(t, box)
			laptop := newCrossPoolLaptop(t, tc.local, NewRemotePool(peer.srv.URL, "admin", ""))
			status, body := postFableTurnBody(t, laptop.server.Handler(), "s1")
			if served := servedByOf(body); status != http.StatusOK || served != "boxfable" {
				t.Fatalf("status %d served by %q (box turns %q, local %v); want boxfable, targeted",
					status, served, peer.seen(), laptop.upstream.accounts())
			}
			if targets := peer.seen(); len(targets) != 1 || targets[0] != "boxfable" {
				t.Fatalf("box turns targeted %q; want exactly one, at boxfable", targets)
			}
		})
	}
}

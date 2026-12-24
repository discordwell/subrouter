package proxy

import (
	"testing"
	"time"
)

// A peer that measured everything.
const measuredPeer = `[
  {"id":"cdx","provider":"codex","auth_checked":true,"auth_valid":true,
   "normalized":{"headroom":0.9,"short_headroom":1,"fresh":true}},
  {"id":"good","provider":"claude","auth_checked":true,"auth_valid":true,
   "normalized":{"headroom":0.75,"short_headroom":1,"fresh":true,
                 "weekly_headroom":0.5,"seconds_to_weekly_reset":100000}}
]`

func expireAdminCache(pool *RemotePool) {
	pool.admin.mu.Lock()
	defer pool.admin.mu.Unlock()
	for path, entry := range pool.admin.entries {
		entry.at = time.Time{}
		pool.admin.entries[path] = entry
	}
}

// Only an OAuth row can be unmeasured. An API-key row is never checked, so its
// auth_checked:false is the ordinary state of such a row, not a cut sweep --
// reading it as one carried a measured-dead pool as healthy.
func TestUnmeasuredIsAnOAuthVerdictOnly(t *testing.T) {
	f, tr := false, true
	cases := []struct {
		name string
		row  remotePoolAccountUsage
		want bool
	}{
		{"api-key row, unchecked", remotePoolAccountUsage{AuthMode: "apikey", AuthChecked: &f, AuthValid: &f}, false},
		{"oauth row, unchecked", remotePoolAccountUsage{AuthMode: "oauth", AuthChecked: &f, AuthValid: &f}, true},
		{"older peer, no auth_mode, unchecked", remotePoolAccountUsage{AuthChecked: &f, AuthValid: &f}, true},
		{"oauth row, checked, context error", remotePoolAccountUsage{AuthMode: "oauth", AuthChecked: &tr, AuthValid: &f, Error: "context canceled"}, true},
		{"oauth row, checked, real verdict", remotePoolAccountUsage{AuthMode: "oauth", AuthChecked: &tr, AuthValid: &f, Error: "invalid_grant"}, false},
		{"oauth row, backfilled over a cut", remotePoolAccountUsage{AuthMode: "oauth", AuthChecked: &tr, AuthValid: &tr, SweepCut: true}, true},
		{"api-key row, sweep_cut set anyway", remotePoolAccountUsage{AuthMode: "apikey", SweepCut: true}, false},
	}
	for _, c := range cases {
		if got := c.row.unmeasured(); got != c.want {
			t.Errorf("%s: unmeasured=%v, want %v", c.name, got, c.want)
		}
	}
}

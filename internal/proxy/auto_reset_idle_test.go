package proxy

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

func (f *codexClaimFake) wantConsumes(when string, want int) {
	f.t.Helper()
	if consumes, _ := f.counts(); consumes != want {
		f.t.Fatalf("%s: %d credits redeemed, want %d", when, consumes, want)
	}
}

// One claim at a time gives a pool its week back only while each of them ends. The record of a
// claim whose worker died says for good that it runs, and a Codex claim gives no Claude chat
// room: neither keeps a chat from the reset of its account (2026-12-29). A claim that sent nothing
// is tried again every ten minutes, so it may keep no account waiting on which nobody works.
func TestOnlyAClaimThatCanStillEndHoldsBackTheNext(t *testing.T) {
	other, codex := accounts.Account{ID: "other", Provider: accounts.ProviderClaude}, accounts.Account{ID: spareCodex, Provider: accounts.ProviderCodex}
	for _, c := range []struct {
		name  string
		of    accounts.Account
		claim autoResetLatch
		began time.Duration
		idle  bool // nobody works on the account, and the pool is short
		want  int  // resets used
	}{
		{"another worker claims since a minute", other, autoResetLatch{Sent: true}, time.Minute, false, 0},
		{"its worker died four minutes ago", other, autoResetLatch{Sent: true}, 4 * time.Minute, false, 1},
		{"a Codex claim runs", codex, autoResetLatch{Sent: true}, 10 * time.Second, false, 1},
		{"nobody works there, and a claim ended a minute ago", other, autoResetLatch{Sent: true, Finished: true}, time.Minute, true, 0},
		{"nobody works there, and a claim ended without having gone out", other, autoResetLatch{Finished: true}, time.Minute, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			setAutoResetForTest(t, AutoResetReal, true)
			setAutoResetWorthForTest(t, true)
			f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": {week: 95, grants: []bool{false}, usableEarly: true}, "other": {week: 100}})
			d := f.daemon(t, t.TempDir())
			f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
			ref := d.server.AccountRef
			spare, _ := proxyStoredOAuthAccount(spareCodex, "spare", time.Now().Add(time.Hour)).Account("")
			ref.replace(spare)
			ref.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasPrefix(req.Header.Get("Authorization"), "Bearer tok-") {
					return f.anthropic(req)
				}
				return nil, errors.New("OpenAI is not asked here")
			})}
			c.claim.Provider, c.claim.Account, c.claim.Meters, c.claim.StartedAt = c.of.Provider, c.of.ID, []autoResetMeter{autoResetWeek}, time.Now().Add(-c.began)
			d.server.saveAutoResetLatch(autoResetKey(c.of), c.claim)
			if c.idle {
				f.set("other", func(p *claudeClaimProfile) { p.week = 21 })
				ref.SetUsageHistory(claudeWeekBurns(t, map[string]float64{"other": 2.1}))
				d.measure()
				d.passAt(0)
			} else {
				d.pinSession("conversation", "held")
				if answer := d.turn("conversation", opusModel); (answer.status == http.StatusOK) != (c.want == 1) {
					t.Errorf("the turn got %d %.200s", answer.status, answer.body)
				}
			}
			if claims, _ := f.counts(); claims != c.want {
				t.Errorf("%d resets used, want %d: %+v", claims, c.want, d.decision("held"))
			}
		})
	}
}

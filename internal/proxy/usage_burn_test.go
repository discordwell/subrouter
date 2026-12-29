package proxy

import (
	"cmp"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
)

// PATCHES §92.2: burn per account, the pool figure and its trend, and the
// route that serves them.

const burnDay = 24 * time.Hour

// weekShare is the used fraction a meter spends in d at burn 1.
func weekShare(d time.Duration) float64 { return d.Hours() / (7 * 24) }

// seedSeries writes one reading every 10 minutes from from ago to to ago,
// with the windows windows gives for each.
func seedSeries(h *UsageHistory, account accounts.Account, now time.Time, from, to time.Duration,
	windows func(ago time.Duration, at time.Time) []accounts.UsageWindow) {
	for ago := from; ago >= to; ago -= 10 * time.Minute {
		at := now.Add(-ago)
		h.observe(account, windows(ago, at), at)
	}
}

// codexRising is a Codex week whose used fraction is used(ago), rolling at
// roll(ago).
func codexRising(used func(ago time.Duration) float64, roll func(ago time.Duration) time.Time) func(time.Duration, time.Time) []accounts.UsageWindow {
	return func(ago time.Duration, at time.Time) []accounts.UsageWindow {
		return codexWeekRead(used(ago)*100, int64(roll(ago).Sub(at)/time.Second), at)
	}
}

func fixedRoll(roll time.Time) func(time.Duration) time.Time {
	return func(time.Duration) time.Time { return roll }
}

// line rises from base at from ago by rate weeks of budget per week.
func line(base, rate float64, from time.Duration) func(time.Duration) float64 {
	return func(ago time.Duration) float64 { return base + rate*weekShare(from-ago) }
}

func burnHistory(t *testing.T, now time.Time) *UsageHistory {
	t.Helper()
	h, _, _ := testUsageHistory(t, withUsageHistoryClock(func() time.Time { return now }))
	return h
}

// burnReport is the route as a loopback reader gets it.
func burnReport(t *testing.T, server Server) UsageBurnReport {
	t.Helper()
	status, body := burnRoute(t, server)
	if status != http.StatusOK {
		t.Fatalf("%s = %d: %s", UsageBurnPath, status, body)
	}
	var report UsageBurnReport
	if err := json.Unmarshal(body, &report); err != nil {
		t.Fatalf("%s did not decode: %v\n%s", UsageBurnPath, err, body)
	}
	return report
}

func burnRoute(t *testing.T, server Server) (int, []byte) {
	t.Helper()
	srv := httptest.NewServer(server.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + UsageBurnPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func poolMeter(t *testing.T, report UsageBurnReport, provider, meter string) UsagePoolMeter {
	t.Helper()
	for _, m := range report.Meters {
		if m.Provider == provider && m.Meter == meter {
			return m
		}
	}
	t.Fatalf("the report has no %s %s meter: %+v", provider, meter, report.Meters)
	return UsagePoolMeter{}
}

// Burn is what of a week goes in a while, by the pace at which it would just last, and the pool uses its resets by it. A week
// that rolls, or that a claim gives back, is no use and undoes none. An account at its limit spends nothing, and says for how
// long it could not, or a spent pool would read as one with time. Too short a history says nothing.
func TestBurnIsWhatGoesOfAWeek(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	roll, span := now.Add(3*burnDay), 30*time.Hour+50*time.Minute
	since := func(at time.Duration, before, after func(time.Duration) float64) func(time.Duration) float64 {
		return func(ago time.Duration) float64 {
			if ago > at {
				return before(ago)
			}
			return after(ago)
		}
	}
	rolls := func(ago time.Duration) time.Time { // 12 hours ago
		if ago > 12*time.Hour {
			return now.Add(-12*time.Hour - 5*time.Minute)
		}
		return now.Add(-12*time.Hour - 5*time.Minute + 7*burnDay)
	}
	const none = -1
	for name, c := range map[string]struct {
		used    func(time.Duration) float64
		rolls   func(time.Duration) time.Time
		from    time.Duration
		claimed time.Duration
		burn    [3]float64 // in the last hour, in six and in 24
		spent   float64    // of the 24 hours
	}{
		"steady":                              {used: line(0.20, 1, span), burn: [3]float64{1, 1, 1}},
		"twice as fast":                       {used: line(0.20, 2, span), burn: [3]float64{2, 2, 2}},
		"not used":                            {used: line(0.40, 0, span)},
		"rolled":                              {used: since(12*time.Hour, line(0.80, 1, span), line(0, 1, 12*time.Hour)), rolls: rolls, burn: [3]float64{1, 1, 1}},
		"rolled, and at once more was used":   {used: since(12*time.Hour, line(0.05, 1, span), line(0.60, 1, 12*time.Hour)), rolls: rolls, burn: [3]float64{1, 1, 1}},
		"given back by a claim six hours ago": {used: since(6*time.Hour-time.Minute, line(0.80, 1, span), line(0.05, 1, 6*time.Hour)), claimed: 6 * time.Hour, burn: [3]float64{1, 1, 1}},
		"spent all the time":                  {used: line(1, 0, span), spent: 1},
		"spent since twelve hours":            {used: func(ago time.Duration) float64 { return min(1, line(1-weekShare(span-12*time.Hour), 1, span)(ago)) }, burn: [3]float64{0, 0, 0.5}, spent: 0.53},
		"watched for eleven hours":            {used: line(0.20, 1, 11*time.Hour), from: 11 * time.Hour, burn: [3]float64{1, 1, none}},
	} {
		t.Run(name, func(t *testing.T) {
			h, account := burnHistory(t, now), accounts.Account{ID: "a", Provider: accounts.ProviderCodex}
			if c.rolls == nil {
				c.rolls = fixedRoll(roll)
			}
			from := cmp.Or(c.from, span)
			seedSeries(h, account, now, from, c.claimed, codexRising(c.used, c.rolls))
			if c.claimed > 0 {
				h.finishClaim(h.startClaim(account, "codex_rate_limits", now.Add(-c.claimed+time.Minute)), "redeemed", true)
				seedSeries(h, account, now, c.claimed-10*time.Minute, 0, codexRising(c.used, c.rolls))
			}
			week := h.accountBurn("codex", "a", now)[usageMeterWeek]
			for i, window := range []string{"1h", "6h", "24h"} {
				got := float64(none)
				if week[window].Burn != nil {
					got = *week[window].Burn
				}
				if math.Abs(got-c.burn[i]) > 0.03 {
					t.Errorf("over %s it burns %.3f, want %.1f", window, got, c.burn[i])
				}
			}
			if math.Abs(week["24h"].AtLimit-c.spent) > 0.01 {
				t.Errorf("it was at its limit for %.3f of a day, want %.2f", week["24h"].AtLimit, c.spent)
			}
		})
	}
}

// What a pool that spends so needs, by the page: resets, when those that can still spend do so as fast as a week lasts. An
// account at its limit is none of them, though it burns nothing.
func TestAPoolNeedsItsResetsByWhoCanStillSpend(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const span = 49 * time.Hour
	spent, rising := line(1, 0, span), func(ago time.Duration) float64 {
		return line(0.10, 0.6, span)(ago) + 0.3*max(0, weekShare(6*time.Hour-ago))
	}
	for name, c := range map[string]struct {
		used []func(time.Duration) float64
		want ResetNeed
	}{
		"one that is slower than its week":        {[]func(time.Duration) float64{line(0.10, 0.9, span)}, ResetNeedNo},
		"one that was slower, and gets faster":    {[]func(time.Duration) float64{rising}, ResetNeedYes},
		"one that is spent, and one that is fast": {[]func(time.Duration) float64{spent, line(0.10, 1.1, span)}, ResetNeedYes},
		"one that is spent, and one that is slow": {[]func(time.Duration) float64{spent, line(0.10, 0.7, span)}, ResetNeedNo},
		"two, one of which is new and fast": {[]func(time.Duration) float64{line(0.10, 0.9, span), func(ago time.Duration) float64 {
			if ago > 7*time.Hour {
				return math.NaN() // which says nothing
			}
			return line(0.10, 1.2, span)(ago)
		}}, ResetNeedNo},
		"none that can spend": {[]func(time.Duration) float64{spent, spent}, ResetNeedYes},
	} {
		h, ref := burnHistory(t, now), &AccountRef{}
		for i, used := range c.used {
			ref.accounts = append(ref.accounts, accounts.Account{ID: strconv.Itoa(i), Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth})
			seedSeries(h, ref.accounts[i], now, span, 0, codexRising(used, fixedRoll(now.Add(3*burnDay))))
		}
		other := accounts.Account{ID: "other", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}
		ref.accounts = append(ref.accounts, other)
		seedSeries(h, other, now, span, 0, func(ago time.Duration, _ time.Time) []accounts.UsageWindow {
			return claudeWeek(100*line(0.10, 0.95, span)(ago), now.Add(3*burnDay))
		})
		ref.SetUsageHistory(h)
		burnReport(t, Server{AccountRef: ref}) // after a yes the bar is lower, for the pool that needs them
		report := burnReport(t, Server{AccountRef: ref})
		if need := poolMeter(t, report, "codex", usageMeterWeek).Need; need == nil || need.Answer != c.want {
			t.Errorf("%s: %+v, want %s", name, need, c.want)
		}
		if need := poolMeter(t, report, "claude", usageMeterWeek).Need; need == nil || need.Answer != ResetNeedNo {
			t.Errorf("%s: the pool of the other provider needs %+v", name, need)
		}
	}
}

// The pool is the accounts of this machine and of its boxes. One that two of them hold counts once, and as it is known here; one
// whose history is short does not count; and a box that says nothing of burn, or has said nothing for a while, is named.
func TestThePoolBurnsAsItsAccountsDoWhereverTheyAre(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	daemon := func(rates map[string]float64) *unstartedCodexDaemon {
		readings := map[string][2]float64{}
		for id := range rates {
			readings[id] = [2]float64{20, 300000}
		}
		d, h := newUnstartedCodexDaemon(t, readings), burnHistory(t, now)
		d.server.AccountRef.SetUsageHistory(h)
		for id, rate := range rates {
			from := 49 * time.Hour
			if id == "new@example.com" {
				from = 11 * time.Hour
			}
			used := line(0.10, rate, from)
			if id == "rising@example.com" { // at its pace until a day ago, and then twice as fast
				used = func(ago time.Duration) float64 { return line(0.10, 1, from)(ago) + max(0, weekShare(burnDay-ago)) }
			}
			seedSeries(h, accounts.Account{ID: id, Provider: accounts.ProviderCodex}, now, from, 0, codexRising(used, fixedRoll(now.Add(3*burnDay))))
		}
		return d
	}
	box, old := daemon(map[string]float64{"rising@example.com": 1, "both@example.com": 0}), codexBox(t, codexWeekScore("old@example.com", 50, 400000))
	link := named("box", boxOf(config.Box{Address: box.proxy.URL}))
	mac := daemon(map[string]float64{"both@example.com": 1, "new@example.com": 0})
	mac.server.PeerSet = boxes(link, named("old", old.pool))
	look := func() (week UsagePoolMeter, unread []string) {
		report := burnReport(t, mac.server)
		for _, peer := range report.Peers {
			if !peer.Counted && peer.Reason != "" {
				unread = append(unread, peer.Name)
			}
		}
		return poolMeter(t, report, "codex", usageMeterWeek), unread
	}
	near := func(got *float64, want float64) bool { return got != nil && math.Abs(*got-want) < 0.01 }
	week, unread := look()
	if day, six := week.Windows["24h"], week.Windows["6h"]; !near(day.Burn, 1.5) || day.Accounts != 2 || day.NotEnoughHistory != 1 || !near(six.Burn, 1) || six.Accounts != 3 || !near(week.Trend["24h"].Change, 0.5) {
		t.Errorf("the pool burns %+v in a day and %+v in six hours, and changes by %+v", day, six, week.Trend["24h"])
	}
	if !slices.Equal(unread, []string{"old"}) || len(week.Accounts) != 3 || week.Need == nil || week.Need.Answer != ResetNeedYes {
		t.Errorf("not counted: %v. The pool has %+v, and needs %+v", unread, week.Accounts, week.Need)
	}
	box.proxy.Close()
	link.pageAges(20 * time.Minute)
	if week, unread := look(); len(week.Accounts) != 2 || !slices.Equal(unread, []string{"box", "old"}) {
		t.Errorf("20 minutes after the last word of the box the pool has %+v, and not counted are %v", week.Accounts, unread)
	}
}

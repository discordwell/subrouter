//go:build edge

package edge

import "time"

// Found on 2026-12-23: a claim in a reset's last hour that Anthropic answers with a 500 was never tried again, though each
// reading after it still showed the reset.
var claudeFails = []Scenario{
	{"anthropic-fails-in-the-last-hour-of-a-reset", virtual, func(s *Stage) {
		fails := ClaimAnswer{Status: 500}
		replaced := answered(false, true, "500, and a minute later the daemon is updated", "1 0", fails)
		replaced.meanwhile = func(m *Machine) { m.claimed(func() { m.deploy() }) }
		restarted := answered(false, true, "500, and a minute later the daemon is restarted", "1 0", fails)
		restarted.meanwhile = func(m *Machine) { m.claimed(func() { m.restart() }) }
		late := answered(false, true, "500 though it was used, and the usage page shows the old figures for five minutes", "1 0", ClaimAnswer{Status: 500, Lost: true})
		late.hold[0].Behind = 5 * time.Minute
		s.fates([]fate{
			answered(false, true, "500 once", "1 0", fails),
			answered(false, true, "500 three times", "1 0", fails, fails, fails),
			replaced, restarted,
			answered(false, true, "500 though it was used", "1 0", ClaimAnswer{Status: 500, Lost: true}),
			answered(false, true, "with a connection that closes, though it was used", "1 0", ClaimAnswer{Lost: true}),
			late,
		})
	}},
}

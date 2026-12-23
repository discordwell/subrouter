//go:build edge

package edge

import "time"

// Found on 2026-12-23: OpenAI refuses one claim of a credit in its last hour, and no other followed.
var openaiRefuses = []Scenario{
	{"openai-refuses-in-the-last-hour-of-a-credit", virtual, func(s *Stage) {
		busy := ClaimAnswer{Status: 429}
		restarted := answered(true, true, "429, and a minute later the daemon is restarted", "1 0", busy)
		restarted.meanwhile = func(m *Machine) { m.claimed(func() { m.restart(); m.settle() }) }
		late := answered(true, true, "500 though it was used, and the usage page shows the old figures for five minutes", "1 0", ClaimAnswer{Status: 500, Lost: true})
		late.hold[0].Behind = 5 * time.Minute
		s.fates([]fate{
			answered(true, true, "429, and to come again in 20 seconds", "1 0", ClaimAnswer{Status: 429, After: 20 * time.Second}),
			answered(true, true, "429 three times", "1 0", busy, busy, busy),
			answered(true, true, "409", "1 0", ClaimAnswer{Status: 409}),
			restarted,
			answered(true, true, "500 once", "1 0", ClaimAnswer{Status: 500}),
			answered(true, true, "500 though it was used", "1 0", ClaimAnswer{Status: 500, Lost: true}),
			answered(true, true, "with a connection that closes, though it was used", "1 0", ClaimAnswer{Lost: true}),
			late,
		})
	}},
}

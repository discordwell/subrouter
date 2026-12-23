//go:build edge

package edge

// Found on 2026-12-23: sr codex list shows an account by its address, and sr codex reset did not know it by that.
var byAddress = []Scenario{
	{"he-names-a-codex-account-by-its-address", virtual, func(s *Stage) {
		s.byHand([]hand{{words: "Codex, and the week is used up", commands: "a@example.com", hold: &Account{Week: 100, Codex: true}}})
	}},
}

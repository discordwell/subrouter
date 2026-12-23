//go:build edge

package edge

import "time"

// Found on 2026-12-23: the answer to a claim by hand got lost, the command said that a retry sends the same request again, and
// the retry used the account's next reset, on a week of which nothing was used.
var sentTwice = []Scenario{
	{"he-sends-a-claim-again-whose-answer-was-lost", virtual, func(s *Stage) {
		lost := []ClaimAnswer{{Lost: true}}
		s.byHand([]hand{
			{words: "at once", commands: "a; a", hold: &Account{Week: 100, NextClaims: lost}},
			{words: "a quarter of an hour later", commands: "a; wait; a", hold: &Account{Week: 100, NextClaims: lost}},
			{words: "after a restart of the daemon", commands: "a; restart; a", hold: &Account{Week: 100, NextClaims: lost}},
			{words: "at once, and Anthropic had answered 500 though it was used", commands: "a; a", hold: &Account{Week: 100, NextClaims: []ClaimAnswer{{Status: 500, Lost: true}}}},
			{words: "at once, and the usage page shows the old figures for five minutes", commands: "a; a", hold: &Account{Week: 100, NextClaims: lost, Behind: 5 * time.Minute}},
			{words: "at once, for Codex", commands: "a; a", hold: &Account{Week: 100, Codex: true, NextClaims: lost}},
			{words: "a quarter of an hour later, for Codex", commands: "a; wait; a", hold: &Account{Week: 100, Codex: true, NextClaims: lost}},
		})
	}},
}

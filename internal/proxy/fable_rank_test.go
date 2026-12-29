package proxy

import (
	"net/http"
	"testing"
	"time"
)

const fableRankSubstitution = "substituting claude opus for exhausted fable pool"

// A turn of Fable goes to whoever has Fable left, here or on a box, before it becomes one of Opus: when the chat begins, when a
// subagent begins, and when the account that it is on refuses it in the middle. Until 2026-11-29 the laptop looked for Opus as
// soon as its own accounts had no Fable, and that led for Opus which had none either (PATCHES §116). The chat then stays there.
func TestFableIsLookedForOnAllMachinesBeforeOpus(t *testing.T) {
	type pool map[string][3]float64 // of each account: the week and the Fable that is used, in percent, and the hours to go
	noFable, box := [3]float64{66, 100, 160}, pool{"spent": {10, 100, 50}, "fable": {50, 20, 70}}
	for _, row := range []struct {
		name     string
		own, box pool
		agent    string
		refuses  string // from the second turn on
		begins   string
		goes     string
	}{
		{"a chat begins", pool{"own": noFable}, box, "", "", "fable", "fable"},
		{"a subagent begins", pool{"own": noFable}, box, subagentAgentA, "", "fable", "fable"},
		{"its account on the box refuses", pool{"own": noFable}, pool{"first": {0, 50, 50}, "fable": {50, 80, 70}}, "", "first", "first", "fable"},
		{"its account on the box refuses, and Fable is left here", pool{"own": noFable, "here": {50, 80, 160}}, pool{"first": {0, 50, 40}}, "", "first", "first", "here"},
		{"its account here refuses", pool{"own": {50, 50, 90}}, pool{"spent": {10, 100, 50}, "fable": {50, 20, 100}}, "", "own", "own", "fable"},
		{"there is no box", pool{"own": noFable}, nil, "", "", "own", "own"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			reads := func(accounts pool) map[string]string {
				pages := map[string]string{}
				for name, used := range accounts {
					rolls := time.Duration(used[2]) * time.Hour
					pages[name] = claudeUsageJSON(time.Now(), 5, 3*time.Hour, used[0], rolls, claudeFableBucket(time.Now(), used[1], rolls))
				}
				return pages
			}
			laptop := newE2ELaptop(t, reads(row.own), nil)
			providers := []*e2eUpstream{laptop.upstream}
			if row.box != nil {
				box := newE2EBox(t, reads(row.box))
				laptop.server.PeerSet, providers = boxes(named("box", box.newPool())), append(providers, box.upstream)
				e2ePrime(t, laptop.server.firstPeer())
			}
			front := newProxyTestServer(t, laptop.server.Handler())
			for turn, want := range []string{row.begins, row.goes, row.goes} {
				if turn == 1 && row.refuses != "" {
					for _, provider := range providers {
						provider.setAnswer(func(account string, w http.ResponseWriter) bool {
							if account == row.refuses {
								e2eRejected(w)
							}
							return account == row.refuses
						})
					}
				}
				if got := subagentE2ETurn(t, front.URL, subagentParent, subagentFableTurn, row.agent, nil); got.ServedBy != want {
					t.Fatalf("turn %d is served by %+v, want %s", turn, got, want)
				}
			}
			if became := len(e2eLogLines(laptop.logs, fableRankSubstitution)) > 0; became != (row.box == nil) {
				t.Errorf("it became Opus: %v", became)
			}
		})
	}
}

//go:build !windows

package main

import (
	"os"
	"strings"
	"sync"
	"testing"
)

// The owner, 2026-12-29, about the way back: "I don't think we agreed that we shouldn't need it." So it is played with the programs that
// the machines really run, which know nothing of what a newer build wants to hear: ops/deploy/tests/way-back.sh names them, oldest first,
// with this build at the end. Two boxes and a machine whose supervisor may be of an older build yet (a Mac's, until the next login) go
// from each to the next, all back by one, and forward again, while an agent works on each.
func TestTheWayBackThroughRealBuilds(t *testing.T) {
	builds := strings.Fields(os.Getenv("WAY_BACK"))
	if len(builds) < 2 {
		t.Skip("WAY_BACK names no real builds: ops/deploy/tests/way-back.sh")
	}
	bin, provider, holds := t.TempDir(), friendlyProvider(t).URL, os.Getenv("WAY_BACK_SUPERVISOR")
	machines := map[string]*updatedMachine{}
	for _, name := range []string{"one", "two", "here"} {
		of := machineOf{provider: provider, real: builds[0]}
		if name == "here" {
			of.holds = holds
		}
		machines[name] = updatable(t, of)
		machines[name].agent(t)
	}
	each := func(does func(name string, m *updatedMachine)) {
		t.Helper()
		var all sync.WaitGroup
		for name, m := range machines {
			all.Go(func() { does(name, m) })
		}
		if all.Wait(); t.Failed() {
			t.FailNow()
		}
	}
	have := func(when string, serves, before int) {
		t.Helper()
		each(func(name string, m *updatedMachine) {
			if m.serving(t) == 0 || identityOfFile(m.program) != identityOfFile(builds[serves]) || identityOfFile(m.program+".previous") != identityOfFile(builds[before]) {
				t.Errorf("%s: on %s serves %s, and the build before is %s; want %s and %s", when, name, versionOf(t.Context(), m.program), versionOf(t.Context(), m.program+".previous"),
					versionOf(t.Context(), builds[serves]), versionOf(t.Context(), builds[before]))
			}
		})
	}
	last := len(builds) - 1
	for i, build := range builds[1:] {
		each(func(name string, m *updatedMachine) { // as --everywhere does it: by the build that comes
			command := m.command("update", build)
			if name != "here" || holds == "" { // with that supervisor the sr that is there does it, as on a laptop
				command.Args[3] = build
			}
			said, err := command.CombinedOutput()
			if t.Logf("%s, to build %d: %s", name, i+1, said); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
	have("after the last update", last, last-1)
	previous := asFleet(t, bin, machines)
	t.Log(previous(true))
	have("after sr update --everywhere previous", last-1, last)
	t.Log(previous(true))
	have("after the same again", last, last-1)
}

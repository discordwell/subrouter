package main

import (
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/session"
)

// A restart kills a daemon that is still draining after a while (systemd's
// TimeoutStopSec), so what the daemon knows must be on the file from the stop
// signal on, and not first when it has drained (PATCHES §154.3).
func TestARestartThatKillsADrainingDaemonLosesNoSession(t *testing.T) {
	for name, leave := range map[string]func(*proxy.Lifecycle){
		"stopped": (*proxy.Lifecycle).BeginShutdown,
		"retired": (*proxy.Lifecycle).Retire,
	} {
		t.Run(name, func(t *testing.T) {
			// No time passes in the bubble, so the timer saves nothing here.
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "sessions.json")
				open := func() *session.Store {
					store, err := session.NewStore(path)
					if err != nil {
						t.Fatal(err)
					}
					return store
				}
				store, lifecycle := open(), proxy.NewLifecycle()
				finish := saveSessionsBehind(store, lifecycle.Leaving(), slog.New(slog.DiscardHandler))
				defer finish()
				place := func(id string) {
					t.Helper()
					if _, err := store.Put("claude", id, "account", ""); err != nil {
						t.Fatal(err)
					}
				}
				onFile := func(id string) bool {
					_, ok := open().Get("claude", id)
					return ok
				}
				place("before the signal")
				if onFile("before the signal") {
					t.Fatal("calibration: a serving daemon saved a placement at once")
				}
				leave(lifecycle)
				synctest.Wait()
				place("while it drains")
				for _, id := range []string{"before the signal", "while it drains"} {
					if !onFile(id) {
						t.Errorf("the session placed %s is not on the file", id)
					}
				}
			})
		})
	}
}

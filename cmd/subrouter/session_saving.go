package main

import (
	"log/slog"

	"github.com/discordwell/subrouter/session"
)

// saveSessionsBehind has store save on a timer while the daemon serves, and
// each change at once from when it starts to leave: a restart may kill it while
// it drains, and its successor reads the same file. finish, for the end of
// serve, saves what is left and returns when nothing touches the file any more.
func saveSessionsBehind(store *session.Store, leaving <-chan struct{}, logger *slog.Logger) (finish func()) {
	store.SaveBehind()
	save := func() {
		if err := store.SaveAtOnce(); err != nil {
			logger.Error("sessions not saved on leaving", "error", err)
		}
	}
	ended, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-leaving:
			save()
		case <-ended:
		}
	}()
	return func() {
		close(ended)
		<-done
		save()
	}
}

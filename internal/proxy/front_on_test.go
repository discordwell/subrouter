//go:build subrouter_front

package proxy

import (
	"context"
	"log/slog"
	"testing"

	"github.com/discordwell/subrouter/internal/relay"
)

func newCarrier(t testing.TB, boxes []*relay.Box, token string) carrier {
	for _, box := range boxes {
		box.Know(token)
	}
	f := relay.NewFront(t.Context(), func() []*relay.Box { return boxes }, slog.New(slog.DiscardHandler))
	f.Moves = true
	return carrier{f, &f.Patience, func(context.Context) { f.Run() }}
}

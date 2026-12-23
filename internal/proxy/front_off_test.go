//go:build !subrouter_front

package proxy

import (
	"log/slog"
	"testing"

	"github.com/discordwell/subrouter/internal/relay"
)

func leaveOutTheOldWay() {}

func newCarrier(t testing.TB, boxes []*relay.Box, token string) carrier {
	r, err := relay.New(boxes, token, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return carrier{r, &r.Patience, r.KeepWarm}
}

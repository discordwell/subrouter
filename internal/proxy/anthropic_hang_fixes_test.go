package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// A provider that takes a request and never says a word held the turn, and its place among the uploads, for ever (#268).
// There is no limit for the whole answer, since that streams.
func TestAProviderThatTakesATurnAndSaysNothingIsGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := NewOutboundTransport()
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			here, provider := net.Pipe()
			go func() { _, _ = io.Copy(io.Discard, provider) }()
			return here, nil
		}
		asked, giveUp := context.WithTimeout(t.Context(), time.Hour)
		defer giveUp()
		request, _ := http.NewRequestWithContext(asked, "POST", "http://provider.example/v1/messages", http.NoBody)
		if _, err := transport.RoundTrip(request); err == nil || asked.Err() != nil {
			t.Errorf("an hour later it still waits: %v", err)
		}
	})
}

// A sweep of the usage pages that panics is not the last one. The scores of a daemon were frozen from then on (#268).
func TestTheSweepAfterOneThatPanicsStillRuns(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	if err := store.SaveStored(proxyStoredOAuthAccount("acct@example.com", "acct", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	pool, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	sweeps := 0
	server := Server{AccountRef: NewAccountRef(store, pool, nil), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), UsageScoreTTL: time.Nanosecond}
	server.ScoreAccounts = func(context.Context, []accounts.Account) ([]selectacct.Score, int) {
		if sweeps++; sweeps == 1 {
			panic("boom")
		}
		return nil, 0
	}
	for range 2 {
		func() {
			defer func() { _ = recover() }()
			server.SchedulerRef.SetUpdatedAt(time.Time{})
			server.refreshUsageScoresIfStale(t.Context())
		}()
	}
	if sweeps != 2 {
		t.Errorf("%d sweeps, want one after the panic", sweeps)
	}
}

package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

func publishReading(ref *selectacct.SchedulerRef, score selectacct.Score) {
	ref.Set(ref.RefreshSeed().WithScore(score))
}

func admitTurn(t *testing.T, gate *admissionControl, sessionID, account string) func() {
	t.Helper()
	lease, err := gate.acquireFor(context.Background(), opusKey(account), admissionSessionKey{agent: "claude", session: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	return lease.release
}

func (b *targetBox) roomyVerdict() selectacct.NewSessionVerdict {
	return b.server.selectionScheduler("", "").NewSessionVerdict(accounts.ProviderClaude, "roomy", time.Now())
}

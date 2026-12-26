package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

func publishReading(ref *selectacct.SchedulerRef, score selectacct.Score) {
	ref.Set(ref.RefreshSeed().WithScore(score))
}

func (b *targetBox) roomyVerdict() selectacct.NewSessionVerdict {
	return b.server.selectionScheduler("", "").NewSessionVerdict(accounts.ProviderClaude, "roomy", time.Now())
}

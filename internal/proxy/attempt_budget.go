package proxy

import (
	"sync/atomic"
)

// attemptBudget bounds the retries a single client request may spend across
// nested retry transports. Both transports draw from the same budget, so their
// retry loops cannot multiply into one full allowance per layer.
type attemptBudget struct {
	remaining atomic.Int64
	// quotaRemaining is the Claude subscription quota failover allowance.
	// Header-confirmed quota 429s are cheap account switches and may use the
	// whole pool, while transport and overload retries keep the request-wide
	// bounded budget above.
	quotaRemaining atomic.Int64
	// claudeTransient429Rerouted records the one alternate account already
	// used for a transient Claude throttle. It is request-wide so nested
	// transport replays cannot fan one burst out across the whole pool.
	claudeTransient429Rerouted atomic.Bool
	// claudeThirdPartyKeyOnly records that Anthropic refused this client on a
	// subscription account (claude_third_party.go). Request-wide so an outer
	// replay cannot send the request back to an OAuth account.
	claudeThirdPartyKeyOnly atomic.Bool
}

func newAttemptBudgetWithQuota(retries, quotaRetries int) *attemptBudget {
	budget := &attemptBudget{}
	budget.remaining.Store(int64(retries))
	budget.quotaRemaining.Store(int64(quotaRetries))
	return budget
}

// consume claims one retry. It returns false once the budget is spent, which
// tells the caller to stop retrying. A nil budget leaves standalone transport
// tests and explicitly unbounded call sites unchanged; request wiring supplies
// a budget whenever a POST body can be replayed.
func (b *attemptBudget) consume() bool {
	if b == nil {
		return true
	}
	for {
		remaining := b.remaining.Load()
		if remaining <= 0 {
			return false
		}
		if b.remaining.CompareAndSwap(remaining, remaining-1) {
			return true
		}
	}
}

func (b *attemptBudget) consumeQuota() bool {
	if b == nil {
		return true
	}
	for {
		remaining := b.quotaRemaining.Load()
		if remaining <= 0 {
			return false
		}
		if b.quotaRemaining.CompareAndSwap(remaining, remaining-1) {
			return true
		}
	}
}

package proxy

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// codexCapacityReasonModelCapacity is the X-Subrouter-Reason and traffic
// error class of a capacity failure returned to the client.
const codexCapacityReasonModelCapacity = "model_capacity"

// codexCapacityMarks is every live Codex capacity mark.
func (s Server) codexCapacityMarks() []selectacct.CapacityMarkInfo {
	if s.SchedulerRef == nil {
		return nil
	}
	all := s.SchedulerRef.CapacityMarkList()
	out := all[:0]
	for _, mark := range all {
		if accountProviderFor(mark.Provider) == accounts.ProviderCodex {
			out = append(out, mark)
		}
	}
	return out
}

// AccountCapacityMark is one live capacity mark on an account in
// usage-status.
type AccountCapacityMark struct {
	Pool      string `json:"pool"`
	Failures  int    `json:"failures"`
	ExpiresAt string `json:"expires_at"`
	Reason    string `json:"reason,omitempty"`
}

// withCodexCapacityMarks attaches each Codex account's live capacity marks.
// The input may be the shared cached snapshot, so it is copied, not mutated.
func (s Server) withCodexCapacityMarks(statuses []AccountUsageStatus) []AccountUsageStatus {
	marks := s.codexCapacityMarks()
	if len(marks) == 0 {
		return statuses
	}
	sort.Slice(marks, func(i, j int) bool {
		left, right := selectacct.CapacityPoolKey(marks[i].Model, marks[i].Tier), selectacct.CapacityPoolKey(marks[j].Model, marks[j].Tier)
		if left != right {
			return left < right
		}
		return marks[i].Until.Before(marks[j].Until)
	})
	byAccount := make(map[string][]AccountCapacityMark)
	for _, mark := range marks {
		key := selectacct.ScoreKey(accounts.ProviderCodex, mark.AccountID)
		byAccount[key] = append(byAccount[key], AccountCapacityMark{
			Pool:      selectacct.CapacityPoolKey(mark.Model, mark.Tier),
			Failures:  mark.Failures,
			ExpiresAt: mark.Until.UTC().Format(time.RFC3339),
			Reason:    mark.Reason,
		})
	}
	out := append([]AccountUsageStatus(nil), statuses...)
	for i := range out {
		if provider := accountProviderFor(out[i].Provider); provider != "" && provider != accounts.ProviderCodex {
			continue
		}
		out[i].CapacityMarks = byAccount[selectacct.ScoreKey(accounts.ProviderCodex, out[i].ID)]
	}
	return out
}

// codexCapacitySoonestExpiry is when the first live mark in the (model,
// tier) pool expires, zero when the pool has none.
func (s Server) codexCapacitySoonestExpiry(model, tier string) time.Time {
	modelKey, tierKey := selectacct.ModelKey(model), selectacct.NormalizeServiceTier(tier)
	var soonest time.Time
	for _, mark := range s.codexCapacityMarks() {
		if mark.Model != modelKey || mark.Tier != tierKey {
			continue
		}
		if soonest.IsZero() || mark.Until.Before(soonest) {
			soonest = mark.Until
		}
	}
	return soonest
}

// codexCapacityRetryAfterSeconds is the Retry-After for an exhausted
// capacity failure: whole seconds until the pool's soonest mark expires,
// clamped to 1..60, or 5 when no mark is known.
func codexCapacityRetryAfterSeconds(until, now time.Time) int {
	if until.IsZero() {
		return 5
	}
	seconds := int(math.Ceil(until.Sub(now).Seconds()))
	return min(max(seconds, 1), 60)
}

// labelCodexCapacityExhausted marks a capacity failure the retry ladder is
// returning to the client: X-Subrouter-Reason, a Retry-After from the
// pool's marks, and the traffic error class. Status and body are unchanged.
func (s *Server) labelCodexCapacityExhausted(ctx context.Context, response *http.Response, model, tier string) {
	if s == nil {
		return
	}
	markTrafficErrorClass(ctx, codexCapacityReasonModelCapacity)
	if response == nil {
		return
	}
	if response.Header == nil {
		response.Header = make(http.Header)
	}
	response.Header.Set(subrouterReasonHeader, codexCapacityReasonModelCapacity)
	response.Header.Set("Retry-After", strconv.Itoa(codexCapacityRetryAfterSeconds(s.codexCapacitySoonestExpiry(model, tier), time.Now())))
}

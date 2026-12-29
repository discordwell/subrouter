package proxy

import (
	"cmp"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// codexCapacityReasonModelCapacity is the X-Subrouter-Reason of a capacity
// failure returned to the client.
const codexCapacityReasonModelCapacity = "model_capacity"

// codexCapacitySteps is what was done about turns for which OpenAI had no room, by the names of the traffic page.
var codexCapacitySteps = [...]string{triedThereAgain: "same_account_retries", triedElsewhere: "account_switches", givenUp: "exhausted", marked: "marks"}

const (
	triedThereAgain = iota
	triedElsewhere
	givenUp
	marked
)

// codexCapacityRecord counts them since the start, for every copy of a Server.
type codexCapacityRecord struct {
	counts [len(codexCapacitySteps)]atomic.Uint64
	events historyFile[CodexCapacityEvent]
}

func (c *codexCapacityRecord) count(step int) {
	if c != nil {
		c.counts[step].Add(1)
	}
}

// codexCapacityTraffic is what the traffic page says of it. It hides which account a mark is on.
type codexCapacityTraffic struct {
	Marks    []codexCapacityTrafficMark `json:"marks"`
	Counters map[string]uint64          `json:"counters"`
}

type codexCapacityTrafficMark struct {
	AccountHash string `json:"account_hash"`
	AccountCapacityMark
}

// codexCapacityMarksShown bounds the marks on the page.
const codexCapacityMarksShown = 64

func (s Server) codexCapacityTraffic() *codexCapacityTraffic {
	out := &codexCapacityTraffic{Marks: []codexCapacityTrafficMark{}, Counters: map[string]uint64{}}
	if c := s.codexCapacity; c != nil {
		for step, name := range codexCapacitySteps {
			out.Counters[name] = c.counts[step].Load()
		}
	}
	for _, mark := range s.codexCapacityMarks() {
		if len(out.Marks) < codexCapacityMarksShown {
			out.Marks = append(out.Marks, codexCapacityTrafficMark{admissionAccountHash(mark.AccountID), shownCapacityMark(mark)})
		}
	}
	return out
}

// codexCapacityMarks is every live Codex capacity mark, by pool and then by which ends first.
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
	slices.SortFunc(out, func(a, b selectacct.CapacityMarkInfo) int {
		return cmp.Or(cmp.Compare(selectacct.CapacityPoolKey(a.Model, a.Tier), selectacct.CapacityPoolKey(b.Model, b.Tier)), a.Until.Compare(b.Until), cmp.Compare(a.AccountID, b.AccountID))
	})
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

func shownCapacityMark(mark selectacct.CapacityMarkInfo) AccountCapacityMark {
	return AccountCapacityMark{Pool: selectacct.CapacityPoolKey(mark.Model, mark.Tier), Failures: mark.Failures, ExpiresAt: mark.Until.UTC().Format(time.RFC3339), Reason: mark.Reason}
}

// withCodexCapacityMarks attaches each Codex account's live capacity marks.
// The input may be the shared cached snapshot, so it is copied, not mutated.
func (s Server) withCodexCapacityMarks(statuses []AccountUsageStatus) []AccountUsageStatus {
	marks := s.codexCapacityMarks()
	if len(marks) == 0 {
		return statuses
	}
	byAccount := make(map[string][]AccountCapacityMark)
	for _, mark := range marks {
		key := selectacct.ScoreKey(accounts.ProviderCodex, mark.AccountID)
		byAccount[key] = append(byAccount[key], shownCapacityMark(mark))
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
// pool's marks. Status and body are unchanged.
func (s *Server) labelCodexCapacityExhausted(response *http.Response, model, tier string) {
	if s == nil {
		return
	}
	if response == nil {
		return
	}
	if response.Header == nil {
		response.Header = make(http.Header)
	}
	s.codexCapacity.count(givenUp)
	response.Header.Set(subrouterReasonHeader, codexCapacityReasonModelCapacity)
	response.Header.Set("Retry-After", strconv.Itoa(codexCapacityRetryAfterSeconds(s.codexCapacitySoonestExpiry(model, tier), time.Now())))
}

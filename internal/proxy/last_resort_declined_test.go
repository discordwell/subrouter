package proxy

import (
	"net/http"
	"testing"
	"time"

	"github.com/discordwell/subrouter/selectacct"
)

// A box whose own pool is spent says so with a 503. The other box is asked
// then: its only account takes no new session by its own verdict, and still
// serves a turn that nobody else can.
func TestLastResortMovesOnWhenABoxHasNothingLeft(t *testing.T) {
	now := time.Now()
	spent := e2eUsage(now, 0, 4*time.Hour, 100, 60*time.Hour)
	for _, budget := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			b       string
			live    int
			verdict string
			local   string // what the laptop has read of its own account
		}{
			{"at its cap, own account known as spent", e2eUsage(now, 10, 150*time.Minute, 96, 16*time.Hour), 1, selectacct.VerdictAtCap, spent},
			{"at its cap, own account refused in the turn", e2eUsage(now, 10, 150*time.Minute, 96, 16*time.Hour), 1, selectacct.VerdictAtCap, e2eUsage(now, 20, 3*time.Hour, 20, 90*time.Hour)},
			{"five hours nearly used, own account known as spent", e2eUsage(now, 97, 2*time.Hour, 40, 80*time.Hour), 0, "", spent},
			{"five hours nearly used, own account refused in the turn", e2eUsage(now, 97, 2*time.Hour, 40, 80*time.Hour), 0, "", e2eUsage(now, 20, 3*time.Hour, 20, 90*time.Hour)},
		} {
			t.Run(map[bool]string{true: "budget/", false: "pace/"}[budget]+tc.name, func(t *testing.T) {
				before := BudgetRouting()
				SetBudgetRouting(budget)
				t.Cleanup(func() { SetBudgetRouting(before) })
				a := newE2EBox(t, map[string]string{"a-spent": spent})
				b := newE2EBox(t, map[string]string{"b-left": tc.b})
				laptop := newE2ELaptop(t, map[string]string{"own": tc.local}, nil)
				laptop.upstream.setAnswer(func(_ string, w http.ResponseWriter) bool { e2eRejected(w); return true })
				e2eMeasure(t, a.server)
				e2eMeasure(t, b.server)
				for range tc.live {
					defer b.live(t, "b-left")()
				}
				e2eTwoPeers(t, laptop, a, b, true)
				verdict := b.verdict("b-left")
				t.Logf("box A %s, box B %+v", a.verdict("a-spent").Reason, verdict)
				if verdict.Eligible || tc.verdict != "" && verdict.Reason != tc.verdict {
					t.Fatalf("calibration: box B's verdict %+v", verdict)
				}

				got := laptop.turn(t, "s1")
				if got.Status != http.StatusOK || got.ServedBy != "b-left" || len(a.seen()) > 1 || len(b.seen()) != 1 {
					t.Errorf("status %d reason %q retry-after %q served by %q; box A saw %+v, box B %+v; want box B's account after one try at each",
						got.Status, got.Header.Get(subrouterReasonHeader), got.Header.Get("Retry-After"), got.ServedBy, a.seen(), b.seen())
				}
			})
		}
	}
}

// With nothing left on either box each is asked once, and the client reads that the pool is spent.
func TestLastResortAsksEachSpentBoxOnce(t *testing.T) {
	now := time.Now()
	spent := e2eUsage(now, 0, 4*time.Hour, 100, 60*time.Hour)
	a, b := newE2EBox(t, map[string]string{"a-spent": spent}), newE2EBox(t, map[string]string{"b-spent": spent})
	laptop := newE2ELaptop(t, map[string]string{"own": spent}, nil)
	e2eTwoPeers(t, laptop, a, b, true)
	got := laptop.turn(t, "s1")
	if got.Status != http.StatusServiceUnavailable || got.Header.Get(subrouterReasonHeader) != "pool_exhausted" || len(a.seen()) != 1 || len(b.seen()) != 1 {
		t.Fatalf("status %d reason %q; box A saw %+v, box B %+v; want a pool-exhausted 503 after one try at each", got.Status, got.Header.Get(subrouterReasonHeader), a.seen(), b.seen())
	}
}

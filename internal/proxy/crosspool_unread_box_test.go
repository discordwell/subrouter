package proxy

import (
	"net/http"
	"testing"
	"time"
)

// A box whose usage nobody has read can only be sent a turn untargeted, and it
// places that by its own rules, past what an account can pay for. So it may take
// a new session, and not a turn that an account here can serve: one forced off
// its account mid-turn, or one of a cold chat whose own account is still the best
// here (crossPoolRanking.targetedOnly).
func TestABoxNobodyHasReadTakesOnlyWhatIsPlacedAnew(t *testing.T) {
	const ours, spent = "ours", "spent"
	for _, c := range []struct {
		name, pin, servedBy string
		idle                time.Duration
	}{
		{"a new session", "", "theirs", 0},
		{"forced off its account mid-turn", spent, ours, time.Minute},
		{"cold, on the best account here", ours, ours, warmSessionIdleTTL + time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			now := time.Now()
			box := newE2EBox(t, map[string]string{"theirs": e2eUsage(now, 5, 3*time.Hour, 10, 90*time.Hour)})
			box.older = true
			t.Cleanup(box.srv.CloseClientConnections) // the read of its usage, which would hold up the end
			e2eMeasure(t, box.server)
			box.usageDelay = time.Minute
			usage := map[string]string{ours: e2eUsage(now, 5, 3*time.Hour, 80, 60*time.Hour)} // pays for one session
			if c.pin == spent {
				usage[spent] = e2eUsage(now, 5, 3*time.Hour, 50, 60*time.Hour)
			}
			laptop := newE2ELaptop(t, usage, box.newPool().WithName("box"))
			if _, err := laptop.store.Put("claude", "busy", ours, ""); err != nil {
				t.Fatal(err)
			}
			defer laptop.active.Begin("claude", "busy")()
			if c.pin != "" {
				if _, err := laptop.store.Put("claude", "s1", c.pin, ""); err != nil {
					t.Fatal(err)
				}
				markIdle(laptop.active, "s1", c.idle)
			}
			laptop.upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
				if account == spent {
					e2eRejected(w)
				}
				return account == spent
			})
			if got := laptop.turn(t, "s1"); got.Status != http.StatusOK || got.ServedBy != c.servedBy {
				t.Fatalf("status %d served by %q, the box saw %+v; want %s; decisions %v", got.Status, got.ServedBy, box.seen(), c.servedBy, laptop.decisions())
			}
		})
	}
}

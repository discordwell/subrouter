package proxy

import (
	"net/http"
	"testing"
	"time"
)

// A box sends one turn of an account at a time here, and that one takes long. The turn of another chat, which its laptop
// sent there, does not stand until the laptop gives the box up and holds it for minutes: it is served elsewhere, and the
// chat goes on where it was.
func TestATurnThatWaitsLongAtABoxsGateIsServedElsewhere(t *testing.T) {
	rankOnBudget(t)
	was := forwardedGateWait
	forwardedGateWait = 200 * time.Millisecond
	t.Cleanup(func() { forwardedGateWait = was })
	now := time.Now()
	box := newE2EBox(t, map[string]string{"boxed": e2eUsage(now, 0, 4*time.Hour, 10, 20*time.Hour)})
	limits := defaultAdmissionLimits()
	limits.Limit = 1
	box.server.AccountRef.sharedAdmission().setLimits(limits)
	peer := box.newPool()
	laptop := newE2ELaptop(t, map[string]string{"own": e2eUsage(now, 0, 4*time.Hour, 60, 140*time.Hour)}, peer)
	e2ePrime(t, peer)
	for _, chat := range []string{"long", "waits"} {
		if got := laptop.turn(t, chat); got.ServedBy != "boxed" {
			t.Fatalf("calibration: %s is served by %q, want the box's account", chat, got.ServedBy)
		}
	}

	begun, ends := make(chan struct{}, 8), make(chan struct{})
	box.upstream.setAnswer(func(string, http.ResponseWriter) bool {
		begun <- struct{}{}
		<-ends
		return false
	})
	turn := func(chat string) chan e2eResult {
		answered := make(chan e2eResult, 1)
		go func() { answered <- laptop.turn(t, chat) }()
		return answered
	}
	long := turn("long")
	<-begun
	select {
	case got := <-turn("waits"):
		if got.Status != http.StatusOK || got.ServedBy != "own" {
			t.Errorf("the turn that waited got %d from %q, want an answer from the laptop's own account", got.Status, got.ServedBy)
		}
	case <-time.After(10 * time.Second):
		t.Error("the turn still waits for the box, which sent it to nobody")
	}
	close(ends)
	if got := <-long; got.Status != http.StatusOK || got.ServedBy != "boxed" {
		t.Errorf("the long turn got %d from %q", got.Status, got.ServedBy)
	}
	if got := laptop.turn(t, "waits"); got.ServedBy != "boxed" {
		t.Errorf("the chat that had waited goes on at %q, want its account on the box", got.ServedBy)
	}
}

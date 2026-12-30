package proxy

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// These daemons read their accounts as a real one does (crosspool_e2e_test.go). burn has 22% of its week left for eight hours:
// it goes first, and takes four chats. The others take fourteen each, in this order.
func burstUsage(now time.Time) map[string]string {
	return map[string]string{
		"burn": e2eUsage(now, 5, 3*time.Hour, 78, 8*time.Hour),
		"s1":   e2eUsage(now, 5, 3*time.Hour, 20, 100*time.Hour),
		"s2":   e2eUsage(now, 5, 3*time.Hour, 30, 140*time.Hour),
		"s3":   e2eUsage(now, 5, 3*time.Hour, 40, 160*time.Hour),
	}
}

const burstSize = 20

// inRankOrder says whether the chats that burn did not take went to the others in their order.
func inRankOrder(counts map[string]int) bool {
	return counts["s1"] > 0 && counts["s1"] >= counts["s2"] && counts["s2"] >= counts["s3"] &&
		counts["burn"]+counts["s1"]+counts["s2"]+counts["s3"] == burstSize
}

// burst is the first turn of n new chats, all sent at the same instant.
type burst struct {
	wg      sync.WaitGroup
	results []e2eResult
	errs    []error
}

func startBurst(url, prefix string, n int) *burst { return startBurstOf(url, prefix, e2eModelTurn, n) }

func startBurstOf(url, prefix, turn string, n int) *burst {
	b := &burst{results: make([]e2eResult, n), errs: make([]error, n)}
	start := make(chan struct{})
	for i := range n {
		b.wg.Go(func() {
			<-start
			for range 5 { // its agent sends a turn again that met two accounts at their number
				b.results[i], b.errs[i] = e2eDoBody(context.Background(), url, prefix+strconv.Itoa(i), turn, nil)
				if b.results[i].Status != http.StatusServiceUnavailable {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
		})
	}
	close(start)
	return b
}

// served waits until every turn is answered, and says how many by each account.
func (b *burst) served(t *testing.T) map[string]int {
	t.Helper()
	b.wg.Wait()
	served := map[string]int{}
	for i, got := range b.results {
		if b.errs[i] != nil || got.Status != http.StatusOK {
			t.Fatalf("turn %d: %+v %v; want answered 200", i, got, b.errs[i])
		}
		served[got.ServedBy]++
	}
	return served
}

// inFlightHandler counts the requests its handler is still serving, so a
// test can wait for a turn to end on the daemon, not only at its client.
type inFlightHandler struct {
	next http.Handler
	mu   sync.Mutex
	n    int
}

func (h *inFlightHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.add(1)
	defer h.add(-1)
	h.next.ServeHTTP(w, r)
}

func (h *inFlightHandler) add(n int) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n += n
	return h.n
}

func (h *inFlightHandler) await(t testing.TB, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); h.add(0) != n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d requests in flight on the daemon after 10 s, want %d", h.add(0), n)
		}
	}
}

// placing is a daemon that counts chats on its accounts, and whose provider answers when the test lets it.
type placing struct {
	t      *testing.T
	counts Server       // the daemon whose accounts they are
	said   *e2eUpstream // its provider
	box    *e2eBox      // the same daemon, if it is a box
	urls   []string     // where chats come: to itself, or to laptops without an account before it
	letGo  func()
}

func newPlacing(t *testing.T, usage map[string]string, laptops int) *placing {
	p := &placing{t: t}
	if laptops == 0 {
		server, _, upstream, _ := e2eMeasuredServer(t, usage)
		server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
		e2eMeasure(t, server)
		p.counts, p.said, p.urls = server, upstream, []string{newProxyTestServer(t, server.Handler()).URL}
	} else {
		p.before(newE2EBox(t, usage), laptops)
	}
	p.hold()
	return p
}

func (p *placing) before(box *e2eBox, laptops int) {
	p.counts, p.said, p.box = box.server, box.upstream, box
	for range laptops {
		laptop := newE2ELaptop(p.t, nil, named("box", box.newPool()))
		e2ePrime(p.t, laptop.server.firstPeer())
		p.urls = append(p.urls, newProxyTestServer(p.t, laptop.server.Handler()).URL)
	}
}

// hold has the provider answer nobody from now on, until letGo.
func (p *placing) hold() {
	gate := make(chan struct{})
	p.letGo = sync.OnceFunc(func() { close(gate) })
	p.t.Cleanup(p.letGo)
	p.said.setAnswer(func(string, http.ResponseWriter) bool { <-gate; return false })
}

func (p *placing) live() map[string]int {
	live := map[string]int{}
	for _, account := range []string{"burn", "s1", "s2", "s3"} {
		if n := liveOn(p.counts, account); n > 0 {
			live[account] = n
		}
	}
	return live
}

// settles waits until n chats are counted and nothing has moved for a moment.
func (p *placing) settles(n int, still time.Duration) map[string]int {
	p.t.Helper()
	was, since := p.live(), time.Now()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		now, sum := p.live(), 0
		for _, on := range now {
			sum += on
		}
		if !maps.Equal(now, was) {
			was, since = now, time.Now()
		}
		if sum == n && time.Since(since) >= still {
			return now
		}
	}
	p.letGo()
	p.t.Fatalf("in the end %v chats are counted, want %d", was, n)
	return nil
}

// Twenty chats that begin in one instant take no more of the account that goes first than it has room for, and the others in
// their order: here, through a box, which has to refuse none of them, from two machines that cannot see each other, and where
// each turn chooses twice, since no Fable is left and it goes on as Opus. Until 2026-11-29 a chat counted only once its request
// was under way, and all twenty went to the first account (PATCHES §117). When they have ended nothing of them is counted.
func TestABurstTakesOnlyWhatAnAccountHasRoomFor(t *testing.T) {
	noFable := func(now time.Time) map[string]string {
		usage := burstUsage(now)
		for name, page := range usage {
			usage[name] = strings.TrimSuffix(page, "}") + "," + claudeFableBucket(now, 100, 8*time.Hour) + "}"
		}
		return usage
	}
	for _, row := range []struct {
		name    string
		usage   func(time.Time) map[string]string
		turn    string
		laptops int
		still   time.Duration // a turn that chooses twice is counted twice, one after the other
	}{
		{"on its own accounts", burstUsage, e2eModelTurn, 0, 0},
		{"through a box", burstUsage, e2eModelTurn, 1, 0},
		{"from two machines", burstUsage, e2eModelTurn, 2, 0},
		{"as Opus", noFable, strings.Replace(e2eModelTurn, "claude-opus-4-8", subagentFable, 1), 0, 500 * time.Millisecond},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			p := newPlacing(t, row.usage(time.Now()), row.laptops)
			var bursts []*burst
			for i, url := range p.urls {
				bursts = append(bursts, startBurstOf(url, strconv.Itoa(i)+"-", row.turn, burstSize/len(p.urls)))
			}
			counted, served := p.settles(burstSize, row.still), map[string]int{}
			p.letGo()
			for _, b := range bursts {
				for account, n := range b.served(t) {
					served[account] += n
				}
			}
			if counted["burn"] != 4 || !inRankOrder(counted) && row.laptops < 2 || served["burn"] != 4 {
				t.Errorf("counted on %v and served by %v, want four on burn and the others in their order", counted, served)
			}
			if row.laptops == 1 && slices.ContainsFunc(p.box.seen(), func(turn e2eBoxTurn) bool { return turn.Refused != "" }) {
				t.Errorf("the box had to refuse some: %+v", p.box.seen())
			}
			// A box counts a chat that it took and that did not come after all for placedAwaits, and between two machines
			// such chats are many.
			if row.laptops == 2 {
				return
			}
			if row.laptops == 0 {
				p.settles(0, 0)
			}
			if got, err := e2eDoBody(t.Context(), p.urls[0], "next", row.turn, nil); err != nil || got.ServedBy != "burn" {
				t.Errorf("the next chat goes to %+v %v, want burn", got, err)
			}
		})
	}
}

// A chat counts once, on the account that serves its turn, and for as long as that turn lasts: neither again when its request is
// under way, nor when a box says that it has it, which on a slow line comes late (until 2026-12-28 it counted twice meanwhile),
// and not where it was placed first, when that account refuses it or too many turns wait there. So burn, with three chats or
// with two again, has room for a fourth, and a chat that lives there comes back to it though it is full.
func TestAChatCountsOnceWhereItsTurnIs(t *testing.T) {
	begins := func(p *placing, chat string) (answer <-chan e2eResult, leave func()) {
		ctx, leave := context.WithCancel(p.t.Context())
		out := make(chan e2eResult, 1)
		go func() {
			got, _ := e2eDoBody(ctx, p.urls[0], chat, e2eModelTurn, nil)
			out <- got
		}()
		return out, leave
	}
	for _, row := range []struct {
		name    string
		laptops int
		late    bool // the box's word that it has the third one comes late
	}{{"on its own accounts", 0, false}, {"through a box", 1, false}, {"through a box on a slow line", 1, true}} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			var p *placing
			line := make(chan struct{})
			through := sync.OnceFunc(func() { close(line) })
			t.Cleanup(through)
			third := func() {}
			if row.laptops == 0 {
				p = newPlacing(t, burstUsage(time.Now()), 0)
				p.letGo()
				p.said.setAnswer(nil)
				for i := range 6 { // one after the other: each finds burn as the first did
					if got, err := e2eDoBody(t.Context(), p.urls[0], "warm-"+strconv.Itoa(i), e2eModelTurn, nil); err != nil || got.ServedBy != "burn" {
						t.Fatalf("chat %d of those one after the other: %+v %v", i, got, err)
					}
				}
			} else {
				box := newE2EBox(t, burstUsage(time.Now()))
				p = &placing{t: t}
				p.before(box, 1)
				if row.late {
					third = func() { box.mu.Lock(); box.line = line; box.mu.Unlock() }
				}
			}
			p.hold()
			asked := len(p.said.accounts())
			under := func(n int) { // the turns of n chats are under way
				waitFor(t, "the provider to be asked", func() bool { return len(p.said.accounts()) == asked+n })
			}
			var leaves []func()
			for i := range 4 {
				if i == 2 {
					under(2)
					third()
				}
				_, leave := begins(p, strconv.Itoa(i))
				leaves = append(leaves, leave)
				if on := p.settles(i+1, 0); on["burn"] != i+1 {
					t.Fatalf("chat %d: they are counted on %v, want all on burn", i, on)
				}
			}
			through()
			under(4)
			leaves[0]()
			leaves[1]()
			p.settles(2, 0)
			answer, _ := begins(p, "next")
			if on := p.settles(3, 0); on["burn"] != 3 {
				t.Errorf("two have left and one has come, and they are counted on %v", on)
			}
			begins(p, "full")
			p.settles(4, 0)
			if row.laptops == 0 {
				warm, _ := begins(p, "warm-0")
				if on := p.settles(5, 0); on["burn"] != 5 {
					t.Errorf("burn is full, and one of its own chats goes on: they are counted on %v", on)
				}
				answer = warm
			}
			p.letGo()
			if got := <-answer; got.ServedBy != "burn" {
				t.Errorf("served by %+v, want burn", got)
			}
		})
	}
	// The box hears what one chat asks only once the turns of three others are under way there, and counts them. The laptop, which
	// had asked before they were taken, must not count them on top. Until 2026-12-30 it did, and a burst left room unused.
	t.Run("through a box that hears a question late", func(t *testing.T) {
		t.Parallel()
		box := newE2EBox(t, burstUsage(time.Now()))
		p := &placing{t: t}
		p.before(box, 1)
		p.hold()
		asks, heard := make(chan struct{}, 1), make(chan struct{})
		through := sync.OnceFunc(func() { close(heard) })
		t.Cleanup(through)
		box.mu.Lock()
		box.hears = func() {
			select {
			case asks <- struct{}{}:
				<-heard
			default:
			}
		}
		box.mu.Unlock()
		asked := len(p.said.accounts())
		begins(p, "asks first")
		waitFor(t, "the first question", func() bool { return len(asks) == 1 })
		for i := range 3 {
			begins(p, strconv.Itoa(i))
		}
		waitFor(t, "three turns to be under way", func() bool { return len(p.said.accounts()) >= asked+3 })
		through()
		if on := p.settles(4, 0); on["burn"] != 4 {
			t.Errorf("they are counted on %v, want all four on burn", on)
		}
	})
	now := time.Now()
	usage := func(week float64, rolls time.Duration) string { return e2eUsage(now, 5, 3*time.Hour, week, rolls) }
	for why, spent := range map[string]bool{"its first account is spent": true, "too many wait for its first account": false} {
		t.Run(why, func(t *testing.T) {
			p := newPlacing(t, map[string]string{"burn": usage(20, 100*time.Hour), "s1": usage(30, 140*time.Hour)}, 0)
			if gate := p.counts.AccountRef.sharedAdmission(); !spent {
				(&admissionSpillFixture{control: gate}).saturate("burn", gate.limits.SpillQueue)
			}
			gate := make(chan struct{})
			p.said.setAnswer(func(account string, w http.ResponseWriter) bool {
				if account == "burn" {
					e2eRejected(w)
					return true
				}
				<-gate
				return false
			})
			answer, _ := begins(p, "moves")
			waitFor(t, "s1 to be asked", func() bool { return slices.Contains(p.said.accounts(), "s1") })
			if on := p.live(); !maps.Equal(on, map[string]int{"s1": 1}) || slices.Contains(p.said.accounts(), "burn") != spent {
				t.Errorf("it is counted on %v, and %v were asked", on, p.said.accounts())
			}
			close(gate)
			if got := <-answer; got.ServedBy != "s1" {
				t.Errorf("served by %+v", got)
			}
		})
	}
	for refused, serves := range map[string]string{"burn": "s1", "burn s1 s2": "own"} {
		t.Run("a box refuses it on "+refused, func(t *testing.T) {
			offers := map[string]string{"s1": usage(20, 100*time.Hour)}
			for i, full := range strings.Fields(refused) { // each takes one chat, and has it by the time that this one comes
				offers[full] = usage(95, time.Duration(10+i)*time.Hour)
			}
			box := newE2EBox(t, offers)
			box.fillsAfterOffers(t, strings.Fields(refused)...)
			own := newE2ELaptop(t, map[string]string{"own": usage(20, 150*time.Hour)}, named("box", box.newPool()))
			e2ePrime(t, own.server.firstPeer())
			p := &placing{t: t, counts: box.server, said: box.upstream, urls: []string{newProxyTestServer(t, own.server.Handler()).URL}}
			if serves == "own" {
				p.counts, p.said = own.server, own.upstream
			}
			p.hold()
			answer, _ := begins(p, "moves")
			waitFor(t, "its turn to be served", func() bool { return len(p.said.accounts()) == 1 })
			if n := liveOn(p.counts, serves); n != 1 {
				t.Errorf("%s counts %d chats, want this one", serves, n)
			}
			p.letGo()
			if got := <-answer; got.ServedBy != serves {
				t.Errorf("served by %+v, want %s", got, serves)
			}
		})
	}
}

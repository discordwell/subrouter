//go:build !windows

package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

const policyPath = "/api/claude_code/policy_limits"

// policyDaemon is a daemon at the Claude socket. It has the socket's lock, as the supervisor does, answers policy_limits as the test
// has it, and keeps the header of each request for it.
type policyDaemon struct {
	listener net.Listener
	mu       sync.Mutex
	status   int
	body     string
	asked    []http.Header
	held     chan struct{} // when set, no answer goes out until it is closed
}

func startPolicyDaemon(t *testing.T, f *standbyFixture) *policyDaemon {
	t.Helper()
	leased, err := openLeasedClaudeSocket(f.socket)
	if err != nil {
		t.Fatal(err)
	}
	d := &policyDaemon{listener: leased, status: http.StatusOK, body: "the first"}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != policyPath {
			return // the stand-in's own look at the path
		}
		d.mu.Lock()
		d.asked = append(d.asked, r.Header.Clone())
		status, body, held := d.status, d.body, d.held
		d.mu.Unlock()
		if held != nil {
			<-held
		}
		for name, value := range map[string]string{"Etag": `"policy-1"`, "Request-Id": "req_test", "X-Claude-Code-Signature": "test.signature", "Set-Cookie": "test=1", "X-Subrouter-Account": "identity"} {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})}
	go func() { _ = server.Serve(leased) }()
	t.Cleanup(func() { _ = server.Close() })
	return d
}

func (d *policyDaemon) answers(status int, body string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status, d.body = status, body
}

func (d *policyDaemon) asks() []http.Header {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.asked)
}

// policy is what a session that begins asks for: its policy_limits, on the account of a pin or on any. The connection of one that has
// to wait ends after a while.
func (f *standbyFixture) policy(pin string) pathAnswer {
	header := map[string]string{"If-None-Match": `"policy-0"`}
	if pin != "" {
		header["X-Subrouter-Account"] = pin
	}
	answered := make(chan pathAnswer, 1)
	go func() { answered <- askThePath(f.socket, http.MethodGet, policyPath, "", header) }()
	select {
	case answer := <-answered:
		return answer
	case <-time.After(10 * time.Second):
		return pathAnswer{body: "it waits"}
	}
}

// has checks that a session gets the copy of the daemon's answer: whole, with what a client reads of its head, and with nothing that
// says whose it is.
func (f *standbyFixture) has(t *testing.T, body, when string) {
	t.Helper()
	for _, pin := range []string{"", "pinned-account"} {
		answer := f.policy(pin)
		if h := answer.header; answer.status != http.StatusOK || answer.from != "" || answer.body != body || h.Get("Etag") != `"policy-1"` || h.Get("Request-Id") != "req_test" ||
			h.Get("X-Claude-Code-Signature") != "test.signature" || h.Get("Set-Cookie")+h.Get("X-Subrouter-Account") != "" {
			t.Fatalf("%s, with the pin %q, it gets %s with %v; want %q", when, pin, answer, h, body)
		}
	}
}

func (f *standbyFixture) copyOf(t *testing.T, at time.Time) {
	t.Helper()
	f.until(t, "it has a copy", func() bool {
		view, err := f.view()
		return err == nil && view.PolicyCopy.Held && view.PolicyCopy.SavedAt.Equal(at)
	})
}

// A session asks for its policy_limits as it begins, and does not begin without an answer. So the stand-in keeps the daemon's last one,
// for a day and over its own restart, and gives that at once, also while other requests wait and to a session with a pin, which no
// box could answer. An older one is no answer: a box is asked, and one with a pin is refused.
func TestASessionBeginsWithTheDaemonsPolicyWhileTheDaemonIsAway(t *testing.T) {
	box := startStandbyBox(t, "box-one")
	f := newStandbyFixture(t, box)
	supervisor, daemon := startFakeSupervisor(t, f, "serving"), startPolicyDaemon(t, f)
	stop := f.startStandby(t)
	f.copyOf(t, f.clock.Now())
	for _, name := range []string{"X-Claude-Code-Session-Id", "X-Subrouter-Session", "Authorization"} { // a chat that the daemon would count
		if got := daemon.asks()[0].Get(name); got != "" {
			t.Errorf("it asked with %s %q", name, got)
		}
	}
	if info, err := os.Stat(filepath.Join(f.stateDir, standbyPolicyFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the copy is open to others: %v, %v", info, err)
	}
	stop()
	_ = daemon.listener.Close()
	supervisor.say("yielded")
	f.startStandby(t)
	f.becomes(t, "holding")
	f.has(t, "the first", "while others wait")
	f.clock.advance(standbyPolicyMaxAge - time.Second)
	f.has(t, "the first", "a second before the copy is a day old")
	if turns := box.seen(); len(turns) > 0 {
		t.Errorf("a box was asked for %+v", turns)
	}
	if view, err := f.health(); err != nil || view.PolicyCopy.AgeSeconds == nil || *view.PolicyCopy.AgeSeconds != int64(standbyPolicyMaxAge/time.Second)-1 {
		t.Errorf("the health says of the copy %+v (%v)", view.PolicyCopy, err)
	}
	f.clock.advance(time.Second)
	if answer := f.policy("pinned-account"); answer.status != http.StatusServiceUnavailable || answer.header.Get("X-Subrouter-Reason") != "standby_pinned_account" || len(box.seen()) > 0 {
		t.Errorf("a day old, one with a pin gets %s", answer)
	}
	if answer := f.policy(""); answer.from != box.name || len(box.seen()) != 1 || box.seen()[0].Path != policyPath {
		t.Errorf("a day old, one without gets %s, and the box saw %+v", answer, box.seen())
	}
}

// The stand-in asks the daemon each half hour and no more often. The next good answer takes the place of the copy, and an error does not.
func TestThePolicyIsAskedForEachHalfHour(t *testing.T) {
	f := newStandbyFixture(t, startStandbyBox(t, "box-one"))
	supervisor, daemon := startFakeSupervisor(t, f, "serving"), startPolicyDaemon(t, f)
	f.startStandby(t)
	first := f.clock.Now()
	f.copyOf(t, first)
	daemon.answers(http.StatusInternalServerError, "later")
	f.clock.advance(standbyPolicyEvery - time.Minute)
	time.Sleep(20 * f.config().StatusEvery)
	if n := len(daemon.asks()); n != 1 {
		t.Errorf("before half an hour was over it had asked %d times", n)
	}
	f.clock.advance(time.Minute)
	f.until(t, "it hears an error", func() bool { return f.logs.has("did not answer policy_limits with a 200") })
	f.copyOf(t, first)
	daemon.answers(http.StatusOK, "the second")
	f.clock.advance(standbyPolicyEvery)
	f.copyOf(t, f.clock.Now())
	if n := len(daemon.asks()); n != 3 {
		t.Errorf("in an hour it asked %d times", n)
	}
	_ = daemon.listener.Close()
	supervisor.say("yielded")
	f.becomes(t, "holding")
	f.has(t, "the second", "after an error and another answer")
}

// Only the daemon's own answer is kept: nobody else at the path is asked, and one that comes back after the stand-in took the path may
// be its own copy or a box's.
func TestOnlyTheDaemonsPolicyIsKept(t *testing.T) {
	for word, becomes := range map[string]string{"older serving": "disarmed supervisor_without_marker", "displaced": "armed"} {
		f := newStandbyFixture(t, startStandbyBox(t, "box-one"))
		startFakeSupervisor(t, f, word)
		other := startPolicyDaemon(t, f)
		f.startStandby(t)
		f.becomes(t, becomes)
		time.Sleep(20 * f.config().StatusEvery)
		if view, _ := f.view(); len(other.asks()) > 0 || view.PolicyCopy.Held {
			t.Errorf("beside a supervisor that says %q it asked %d times, and has a copy: %t", word, len(other.asks()), view.PolicyCopy.Held)
		}
	}
	f := newStandbyFixture(t, startStandbyBox(t, "box-one"))
	supervisor, daemon := startFakeSupervisor(t, f, "serving"), startPolicyDaemon(t, f)
	daemon.held = make(chan struct{})
	release := sync.OnceFunc(func() { close(daemon.held) })
	t.Cleanup(release)
	f.startStandby(t)
	f.until(t, "it asks", func() bool { return len(daemon.asks()) == 1 })
	_ = daemon.listener.Close()
	supervisor.say("yielded")
	f.becomes(t, "holding")
	release()
	f.until(t, "the late answer is there", func() bool { return f.logs.has("a policy_limits answer is dropped") })
	if view, _ := f.view(); view.PolicyCopy.Held {
		t.Errorf("a late answer was kept: %+v", view.PolicyCopy)
	}
	f.clock.advance(standbyHold)
	f.becomes(t, "serving")
	if answer := f.policy("pinned-account"); answer.status != http.StatusServiceUnavailable {
		t.Errorf("with no copy one with a pin gets %s", answer)
	}
}

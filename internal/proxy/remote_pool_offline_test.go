package proxy

import (
	"testing"
	"time"
	"unsafe"

	"github.com/discordwell/subrouter/session"
)

// PATCHES §54: a breaker that opens while this machine itself is offline
// keeps every hold on the peer, in memory and on disk. Nothing here names an
// API §54 added, so each test runs unchanged against the code before it (and
// fails there).

// holdsKeptMessage is the line an opening that keeps the holds logs
// (ops/PATCHES.md §54 quotes it).
const holdsKeptMessage = "remote pool breaker opened; holds kept: outage not attributed to the peer"

// sleptThrough is at as a Mac process reads the clock after the machine slept
// for d: the wall clock moved on, the monotonic clock did not (darwin's stops
// during sleep). time.Time is {wall uint64; ext int64; loc *Location}, and with
// a monotonic reading ext is that reading; the calibration below fails loudly
// if the layout ever changes.
func sleptThrough(t *testing.T, at time.Time, d time.Duration) time.Time {
	t.Helper()
	woke := at.Add(d)
	(*struct {
		wall uint64
		ext  int64
		loc  *time.Location
	})(unsafe.Pointer(&woke)).ext -= int64(d)
	if woke.Sub(at) != 0 || woke.Round(0).Sub(at.Round(0)) != d {
		t.Fatalf("calibration: could not build a time %v later on the wall clock only (monotonic %v, wall %v)",
			d, woke.Sub(at), woke.Round(0).Sub(at.Round(0)))
	}
	return woke
}

// Risk 4 of §54: holds compared their deadline on the monotonic clock, which
// stops while a Mac sleeps. A hold set before a two-hour lid-close was still
// live on waking, so the session's next turn went targeted to a peer account
// whose one-hour cache had gone cold. The idle bound must include sleep, as it
// does across a restart (the file stores the wall clock).
func TestAHoldLapsesAcrossALongSleep(t *testing.T) {
	pool := NewRemotePool("http://box.example:31416", "", "")
	key := session.ScopedSessionKey("claude", "s1")
	ttl := remotePoolDelegationTTLFor("claude")
	set := time.Now()
	pool.delegations.set(key, set, ttl, "peer-acct", pool.name())

	if !pool.delegations.active(key, sleptThrough(t, set, ttl/2)) {
		t.Fatal("calibration: a hold lapsed inside its idle bound")
	}
	if pool.delegations.active(key, sleptThrough(t, set, ttl+time.Hour)) {
		t.Fatalf("a hold set %v before the machine slept for %v was still live on waking", ttl, ttl+time.Hour)
	}

	// The touch that restarts the idle clock at the end of a turn, and the
	// pre-claim, are the same deadline.
	pool.delegations.set(key, set, ttl, "peer-acct", pool.name())
	pool.delegations.touch(key, set, ttl)
	if pool.delegations.active(key, sleptThrough(t, set, ttl+time.Hour)) {
		t.Fatal("a touched hold was still live after a sleep longer than its idle bound")
	}
	claimed := session.ScopedSessionKey("claude", "s2")
	pool.delegations.claim(claimed, set, ttl, pool.name())
	if pool.delegations.active(claimed, sleptThrough(t, set, ttl+time.Hour)) {
		t.Fatal("a pre-claim was still live after a sleep longer than its idle bound")
	}
}

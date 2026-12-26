package relay

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"
)

// The rules for where a turn goes, held against every case that there is: what
// each of three boxes said, where the chat lives, and what kind of request it is.
func TestWhereATurnGoesNext(t *testing.T) {
	here, a, b := hereBox(), &Box{Name: "a", Pin: "a"}, &Box{Name: "b", Pin: "b"}
	boxes := []*Box{here, a, b}
	words := []ending{unasked, refused, later, silent, gone, notOurs}
	yes := []bool{false, true}
	cases := 0
	for i := range len(words) * len(words) * len(words) {
		said := map[*Box]word{here: {ending: words[i%6]}, a: {ending: words[i/6%6]}, b: {ending: words[i/36]}}
		if e := said[here].ending; e == silent || e == gone || e == notOurs {
			continue // the daemon in this process is there
		}
		is := func(box *Box, any ...ending) bool { return slices.Contains(any, said[box].ending) }
		for _, home := range []*Box{nil, here, a} {
			for _, expects := range []*Box{nil, home, b} {
				for flags := range 32 {
					loose, pinned := yes[flags&1], yes[flags>>1&1]
					cold := []time.Duration{0, 0, time.Second, lasts}[flags>>2&3] // for how long, in this turn
					noOther := yes[flags>>4]                                      // the daemon here knows no other box for a lost chat
					cases++
					turn := &turn{boxes: boxes, home: home, expects: expects, loose: loose, round: round{said: said, noOther: noOther}}
					if pinned {
						turn.key.pin = "x"
					}
					if cold > 0 {
						turn.lost = time.Now().Add(-cold)
					}
					ask, wait := turn.next()
					broken := func(rule string) {
						t.Helper()
						name := func(b *Box) string {
							if b == nil {
								return "nobody"
							}
							return b.Name
						}
						if t.Failed() {
							return // one is enough to read
						}
						t.Errorf("%s: here %v, a %v, b %v, lives on %s, expected by %s, cold for %v, no other box %v, loose %v, pinned %v: asks %s and waits for %d",
							rule, said[here], said[a], said[b], name(home), name(expects), cold, noOther, loose, pinned, name(ask), len(wait))
					}
					away := home != nil && !loose && is(home, later, silent, gone, notOurs)
					lost := away && cold > 0 && !pinned
					if ask != nil && (!is(ask, unasked) && !(ask == here && !noOther && lost) || len(wait) > 0) {
						broken("a box is asked once a round, and nobody waits meanwhile")
					}
					if expects != nil && is(expects, unasked) {
						if ask != expects {
							broken("the box that expects the turn is asked first")
						}
						continue
					}
					if home != nil && is(home, unasked) {
						if ask != home {
							broken("a chat goes home first")
						}
						continue
					}
					if away && !lost && is(home, notOurs) {
						if ask != nil || wait != nil {
							broken("another certificate is no outage")
						}
						continue
					}
					if away && !lost {
						if ask != nil || len(wait) != 1 || wait[0] != home {
							broken("a chat waits for its box and for no other, until its cache is gone or that box has no room")
						}
						continue
					}
					others := slices.DeleteFunc(slices.Clone(boxes), func(box *Box) bool { return box == home })
					some := func(any ...ending) bool {
						return slices.ContainsFunc(others, func(box *Box) bool { return is(box, any...) })
					}
					switch first := some(silent) || some(later) && cold < lasts; {
					case !lost && some(unasked):
						if ask == nil {
							broken("a turn that may go anywhere goes on at once")
						}
					case lost && !noOther && slices.ContainsFunc(others, func(box *Box) bool { return box != here && is(box, unasked) }):
						if ask != here {
							broken("the daemon here says which other box takes a lost chat")
						}
					case lost && is(here, unasked):
						if first != (ask == nil) || first != (len(wait) > 0) || ask != nil && ask != here {
							broken("this machine takes a lost chat last (2026-11-19), once no other box can be back in a moment")
						}
					case lost && some(unasked):
						if ask == nil {
							broken("everybody who may have room is asked")
						}
					case some(later, silent) || home != nil && is(home, later, silent):
						if ask != nil || len(wait) == 0 {
							broken("a turn waits while a box may still have room")
						}
						for _, box := range boxes {
							if is(box, later, silent, gone) != slices.Contains(wait, box) {
								broken("it is called by each box that can come back")
							}
						}
					default:
						if ask != nil || wait != nil {
							broken("when all have refused, nobody waits")
						}
					}
				}
			}
		}
	}
	for _, said := range words {
		turn := &turn{boxes: boxes, home: b, expects: b, doubt: &sending{box: a}, round: round{said: map[*Box]word{a: {ending: said}}}}
		ask, wait := turn.next()
		if said == unasked && ask != a || said != unasked && (ask != nil || len(wait) != 1 || wait[0] != a) {
			t.Errorf("a may be running the turn, and is %v: it asks %v and waits for %d", said, ask, len(wait))
		}
	}
	if cases < 20000 {
		t.Error(fmt.Sprint("only ", cases, " cases"))
	}
}

func hereBox() *Box { return &Box{Name: "here", Pin: "here", Here: http.NotFoundHandler()} }

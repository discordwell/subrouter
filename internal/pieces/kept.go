package pieces

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"slices"
	"sync"
	"time"
)

// keeps is as long as the provider's cache of a chat can live. After that the whole
// chat goes again by itself (the owner, 2026-12-23).
const keeps = time.Hour

// quickLine is the bytes a second at which the longest chat crosses in seconds. A
// hundred rented machines on such lines would else push out the chats of the one
// machine that needs minutes for each.
const quickLine = 8 << 20

const quickFrom = 1 << 20 // a shorter send says nothing about its line

// Kept is the long bodies that a box was sent lately, in memory alone. It is a help
// and never the only copy: what is not here is asked for.
type Kept struct {
	mu     sync.Mutex
	pieces map[key]place
	bodies []*long         // the oldest first
	quick  map[string]bool // callers whose last long send came at quickLine or more
	left   bool            // the process is leaving, so no chat comes back to it
	clock  *time.Timer
}

type key struct {
	caller string // nobody learns what another one has sent
	name   Name
}

type place struct {
	in *long
	at int
}

// long is one body. Its turn reads the same bytes.
type long struct {
	data  []byte    // nil once it is gone and no turn uses it, whoever still points here
	from  string    // its caller
	came  time.Time // the wall clock's: a Mac's other one stops while it sleeps
	holds []key
	use   int  // how many of its bytes the names point to
	had   int  // how many they ever did: of a body on its way few are here yet
	open  bool // its turn has no answer yet, so the turn pays for its room
	gone  bool
}

// Coming is a body whose pieces are on their way.
type Coming struct {
	Lacks set // what the box says to the front

	kept *Kept
	list *List
	at   []int
	body *long
}

// Begin sets a body up from what is here.
func (k *Kept) Begin(caller string, list *List) *Coming {
	c := &Coming{Lacks: list.none(), kept: k, list: list, body: &long{from: caller, open: true, came: time.Now().Round(0)}}
	size, from := 0, make([][]byte, len(list.Pieces))
	k.mu.Lock()
	k.forget()
	for i, p := range list.Pieces {
		if at := k.pieces[key{caller, p.Name}]; at.in != nil && at.at+p.Size <= len(at.in.data) {
			from[i] = at.in.data[at.at : at.at+p.Size]
		}
		c.at, size = append(c.at, size), size+p.Size
	}
	if k.pieces == nil {
		k.pieces = map[key]place{}
	}
	if c.body.gone = k.left; !k.left {
		if k.bodies = append(k.bodies, c.body); k.clock == nil {
			k.watch()
		}
	}
	k.mu.Unlock()
	c.body.data = make([]byte, size)
	for i := range from {
		if from[i] == nil {
			c.Lacks.put(i)
		} else {
			copy(c.body.data[c.at[i]:], from[i])
			c.here(i)
		}
	}
	return c
}

// Read takes in what crosses. A piece stays from the moment that it is there, also
// when the line breaks behind it, so the next try is asked for the rest. The body is
// the client's own, to the byte, or an error.
func (c *Coming) Read(from io.Reader) ([]byte, error) {
	head, follow := make([]byte, 8), c.list.none()
	if _, err := io.ReadFull(from, head); err != nil {
		return nil, err
	}
	if binary.LittleEndian.Uint32(head) != skipped || int(binary.LittleEndian.Uint32(head[4:])) != len(follow) {
		return nil, ErrNotAsNamed
	}
	if _, err := io.ReadFull(from, follow); err != nil {
		return nil, err
	}
	unpack, err := Unpack(from)
	if err != nil {
		return nil, err
	}
	defer unpack.Close()
	c.kept.mu.Lock()
	data := c.body.data
	c.kept.mu.Unlock()
	if data == nil {
		return nil, errOver
	}
	began, crossed := time.Now(), 0
	for i, p := range c.list.Pieces {
		if follow.has(i) {
			crossed += p.Size
		}
		switch {
		case follow.has(i) && c.Lacks.has(i):
			if _, err := io.ReadFull(unpack, data[c.at[i]:c.at[i]+p.Size]); err != nil {
				return nil, noEOF(err)
			}
			c.Lacks.del(i)
			c.here(i)
		case follow.has(i): // the front did not hear in time. Others may be reading that piece now
			if _, err := io.CopyN(io.Discard, unpack, int64(p.Size)); err != nil {
				return nil, noEOF(err)
			}
		}
	}
	rest, err := io.Copy(io.Discard, io.LimitReader(unpack, 1))
	if err != nil {
		return nil, err
	}
	if rest > 0 || slices.Max(c.Lacks) > 0 || sha256.Sum256(data) != c.list.Sum {
		c.kept.mu.Lock()
		defer c.kept.mu.Unlock()
		c.kept.drop(c.body) // with all that it took from others, so the next try gets all of it
		return nil, ErrNotAsNamed
	}
	if crossed >= quickFrom {
		c.kept.mu.Lock()
		defer c.kept.mu.Unlock()
		if c.kept.quick == nil {
			c.kept.quick = map[string]bool{}
		}
		c.kept.quick[c.body.from] = float64(crossed) >= quickLine*time.Since(began).Seconds()
	}
	return data, nil
}

// errOver: the turn ended, and its body went, before any of it was read.
var errOver = errors.New("the turn is over")

func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// here points a piece's name at this body.
func (c *Coming) here(i int) {
	k, name, size := c.kept, key{c.body.from, c.list.Pieces[i].Name}, c.list.Pieces[i].Size
	k.mu.Lock()
	defer k.mu.Unlock()
	old := k.pieces[name].in
	if old == c.body || c.body.gone {
		return
	}
	k.pieces[name] = place{c.body, c.at[i]}
	c.body.holds, c.body.use, c.body.had = append(c.body.holds, name), c.body.use+size, c.body.had+size
	if old != nil {
		old.use -= size
		k.spare(old)
	}
}

// spare drops a body when others hold half of what it had. One that is still on its
// way stays, whatever others have taken of it.
func (k *Kept) spare(l *long) {
	if !l.open && l.use*2 <= l.had {
		k.drop(l)
	}
}

func (k *Kept) drop(goes ...*long) {
	for _, l := range goes {
		for _, name := range l.holds {
			if k.pieces[name].in == l {
				delete(k.pieces, name)
			}
		}
		if l.gone = true; !l.open {
			l.data = nil
		}
	}
	k.bodies = slices.DeleteFunc(k.bodies, func(l *long) bool { return l.gone })
}

// Close says that the turn has its answer. From now on the body is only a help, and its
// bytes go when Kept drops it: the answer can take an hour, and its turn holds c for as
// long.
func (c *Coming) Close() {
	c.kept.mu.Lock()
	defer c.kept.mu.Unlock()
	if c.body.open = false; c.body.gone {
		c.body.data = nil
	} else {
		c.kept.spare(c.body)
	}
}

// forget drops what came over an hour ago, and watch does so when it is due.
func (k *Kept) forget() {
	for len(k.bodies) > 0 && time.Now().Round(0).Sub(k.bodies[0].came) >= keeps {
		k.drop(k.bodies[0])
	}
}

func (k *Kept) watch() {
	k.clock = nil
	k.forget()
	maps.DeleteFunc(k.quick, func(from string, _ bool) bool {
		return !slices.ContainsFunc(k.bodies, func(l *long) bool { return l.from == from })
	})
	if len(k.bodies) > 0 {
		due := keeps - time.Now().Round(0).Sub(k.bodies[0].came)
		k.clock = time.AfterFunc(min(due, time.Minute), func() { k.mu.Lock(); defer k.mu.Unlock(); k.watch() })
	}
}

// Leave drops what no turn uses, and from now on nothing stays behind its turn.
func (k *Kept) Leave() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.left = true
	k.drop(k.bodies...)
}

// Shrink drops bodies until what is only a help takes no more than room: first those
// that would not fit alone, then those that would come again in seconds, and of each kind
// the oldest first.
func (k *Kept) Shrink(room int64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	over, goes := k.bytes()-max(room, 0), []*long(nil)
	for _, next := range []func(*long) bool{
		func(l *long) bool { return int64(len(l.data)) > room },
		func(l *long) bool { return k.quick[l.from] },
		func(*long) bool { return true },
	} {
		for _, l := range k.bodies {
			if over > 0 && !l.open && !l.gone && next(l) {
				l.gone, goes, over = true, append(goes, l), over-int64(len(l.data))
			}
		}
	}
	k.drop(goes...)
}

// Bytes is what the bodies here take beside the turns that still use them.
func (k *Kept) Bytes() int64 { k.mu.Lock(); defer k.mu.Unlock(); return k.bytes() }

func (k *Kept) bytes() (n int64) {
	for _, l := range k.bodies {
		if !l.open {
			n += int64(len(l.data))
		}
	}
	return n
}

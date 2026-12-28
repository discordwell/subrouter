package pieces

import (
	"bytes"
	"encoding/base64"
	"io"
	"math/rand/v2"
	"testing"
	"testing/synctest"
	"time"
)

func textOf(seed uint64, size int) []byte {
	raw, random := make([]byte, size*3/4), rand.New(rand.NewPCG(seed, 1))
	for i := range raw {
		raw[i] = byte(random.Uint32())
	}
	return []byte(base64.StdEncoding.EncodeToString(raw))
}

func init() { _, _ = io.ReadAll(NewParcel(Cut(textOf(0, 100)), textOf(0, 100))) } // the packer is one for the process

func carry(t *testing.T, k *Kept, caller string, body []byte) (sent int64) {
	t.Helper()
	list := Parse(Cut(body).String(), int64(len(body)))
	coming, p := k.Begin(caller, list), NewParcel(list, body)
	defer coming.Close()
	p.Hear(coming.Lacks.String())
	line, _ := io.ReadAll(p)
	if got, err := coming.Read(bytes.NewReader(line)); err != nil || !bytes.Equal(got, body) {
		t.Error(caller, "has other bytes, or", err)
	}
	return int64(len(line))
}

func TestNobodyLearnsWhatAnotherOneHasSent(t *testing.T) {
	k, body := &Kept{}, textOf(1, 2<<20)
	for i, caller := range []string{"ann", "bob", "ann"} {
		if sent := carry(t, k, caller, body); (sent < 1000) != (i == 2) {
			t.Error("turn", i, "of", caller, "sent", sent)
		}
	}
}

func TestTheOldestGoesFirstAndNeverOneThatATurnUses(t *testing.T) {
	k := &Kept{}
	used := k.Begin("ann", Cut(textOf(9, 1<<20)))
	for seed := range uint64(4) {
		carry(t, k, "ann", textOf(seed, 1<<20))
	}
	k.Shrink(2 << 20)
	if n := k.Bytes(); n != 2<<20 || len(k.bodies) != 3 || k.bodies[0] != used.body {
		t.Error("it keeps", n, "bytes in", len(k.bodies), "bodies")
	}
	if sent := carry(t, k, "ann", textOf(3, 1<<20)); sent > 1000 {
		t.Error("the newest was dropped:", sent)
	}
}

// A chat for which there is no room is not kept, and pushes out nobody else's.
func TestAChatWithoutRoomPushesOutNobody(t *testing.T) {
	k := &Kept{}
	carry(t, k, "ann", textOf(1, 1<<20))
	carry(t, k, "ann", textOf(2, 4<<20))
	k.Shrink(3 << 20)
	if again := carry(t, k, "ann", textOf(1, 1<<20)); again > 1000 || k.Bytes() != 1<<20 {
		t.Error("the small chat crossed again with", again, "bytes, and", k.Bytes(), "are kept")
	}
}

// The room of a box is for whom it helps. What a machine on a quick line sent goes
// before the older chat of one that needs a minute for it.
func TestWhatComesQuicklyGoesFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, chat := &Kept{}, textOf(1, 2<<20)
		send := func(caller string, body []byte, line time.Duration) (sent int) {
			list := Cut(body)
			coming, p := k.Begin(caller, list), NewParcel(list, body)
			defer coming.Close()
			p.Hear(coming.Lacks.String())
			all, _ := io.ReadAll(p)
			half := len(all) / 2
			from := io.MultiReader(bytes.NewReader(all[:half]), pausing(line), bytes.NewReader(all[half:]))
			if got, err := coming.Read(from); err != nil || !bytes.Equal(got, body) {
				t.Error(caller, err)
			}
			return len(all)
		}
		send("laptop", chat, 6*time.Second)
		send("laptop", chat, 10*time.Millisecond) // nearly nothing crosses, which says nothing about its line
		for seed := range uint64(5) {
			send("rented", textOf(10+seed, 1<<20), 10*time.Millisecond)
		}
		k.Shrink(3 << 20)
		if again := send("laptop", chat, 0); again > 1000 || k.Bytes() > 3<<20 {
			t.Error("the laptop's chat crossed again with", again, "bytes, and", k.Bytes(), "are kept")
		}
	})
}

type pausing time.Duration

func (p pausing) Read([]byte) (int, error) { time.Sleep(time.Duration(p)); return 0, io.EOF }

// Agents of one session have the same tools. While a long chat is on its way another
// agent's comes and takes those pieces over. The long one's line breaks later.
func TestAnotherChatDoesNotUndoAnUploadUnderWay(t *testing.T) {
	for _, percent := range []int{1, 30} {
		k, tools := &Kept{}, textOf(9, 128<<10)
		carry(t, k, "ann", append(textOf(1, 1<<20), tools...))
		body := append(textOf(2, 8<<20), tools...)
		list := Cut(body)
		long, p := k.Begin("ann", list), NewParcel(list, body)
		p.Hear(long.Lacks.String())
		line, _ := io.ReadAll(p)
		read, write := io.Pipe()
		done := make(chan error)
		go func() { _, err := long.Read(read); done <- err }()
		_, _ = write.Write(line[:len(line)*percent/100])
		carry(t, k, "ann", append(textOf(3, 1<<20), tools...))
		_, _ = write.Write(line[len(line)*percent/100 : len(line)*9/10])
		_ = write.Close()
		if err := <-done; err != io.ErrUnexpectedEOF {
			t.Error(err)
		}
		long.Close()
		if sent := carry(t, k, "ann", body); sent > int64(len(line))/6 {
			t.Error("the other came at", percent, "%, nine tenths had come, and the next try sent", sent, "of", len(line))
		}
	}
}

func TestAProcessThatLeavesKeepsNothing(t *testing.T) {
	k, body := &Kept{}, textOf(1, 1<<20)
	list := Cut(body)
	open := k.Begin("ann", list)
	carry(t, k, "ann", textOf(2, 1<<20))
	k.Leave()
	if got, err := open.Read(NewParcel(list, body)); err != nil || !bytes.Equal(got, body) {
		t.Error("the turn that was open has lost its body:", err)
	}
	open.Close()
	carry(t, k, "ann", body)
	if k.Bytes() != 0 || len(k.bodies)+len(k.pieces) != 0 {
		t.Error("it keeps", k.Bytes())
	}
}

// A Mac's clock for timers stands still while it sleeps, and the one on the wall goes on.
func TestAnHourOfSleepCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, body := &Kept{}, textOf(1, 1<<20)
		sleeps := func() {
			k.mu.Lock()
			defer k.mu.Unlock()
			k.bodies[0].came = k.bodies[0].came.Add(-time.Hour)
		}
		carry(t, k, "ann", body)
		sleeps()
		if sent := carry(t, k, "ann", body); sent < 1<<19 {
			t.Error("it used a body of over an hour ago")
		}
		sleeps()
		time.Sleep(time.Minute + time.Second)
		if k.Bytes() != 0 {
			t.Error("a minute after it woke up it still keeps", k.Bytes())
		}
	})
}

func TestAnHourAndNoLonger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := &Kept{}
		for range 2 { // also after a time in which nothing was kept
			carry(t, k, "ann", textOf(1, 1<<20))
			time.Sleep(time.Hour - time.Second)
			if k.Bytes() != 1<<20 {
				t.Error("it is gone too early")
			}
			time.Sleep(2 * time.Second)
			if k.Bytes() != 0 || len(k.pieces)+len(k.quick) != 0 {
				t.Error("it is still here")
			}
			time.Sleep(time.Hour)
		}
	})
}

func TestABodyThatIsNotAsNamedIsNotServed(t *testing.T) {
	body := textOf(1, 2<<20)
	other := bytes.Clone(body)
	other[1<<20]++
	list := Cut(body)
	for what, p := range map[string]*Parcel{
		"another byte":   NewParcel(list, other),
		"a piece is not": NewParcel(list, body),
	} {
		if some := list.all(); what == "a piece is not" {
			some.del(3)
			p.Hear(some.String())
		}
		k := &Kept{}
		if _, err := k.Begin("ann", list).Read(p); err != ErrNotAsNamed || len(k.bodies)+len(k.pieces) > 0 {
			t.Error(what, err, len(k.bodies))
		}
	}
	if Parse(list.String(), int64(len(body))-1) != nil || Parse(list.String()[:40], 0) != nil || Parse("?", 1) != nil {
		t.Error("a list of another length was taken")
	}
}

// Two turns of one chat at once: each has its own bytes.
func TestTwoAtOnce(t *testing.T) {
	k, body := &Kept{}, textOf(1, 1<<20)
	list := Cut(body)
	var has [][]byte
	for _, c := range []*Coming{k.Begin("ann", list), k.Begin("ann", list)} {
		got, err := c.Read(NewParcel(list, body))
		if has = append(has, got); err != nil || !bytes.Equal(got, body) {
			t.Fatal(err)
		}
		c.Close()
	}
	if &has[0][0] == &has[1][0] || k.Bytes() != 1<<20 {
		t.Error("it keeps", k.Bytes())
	}
}

func BenchmarkCut(b *testing.B) {
	body := textOf(1, 30<<20)
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		Cut(body)
	}
}

func BenchmarkJoin(b *testing.B) {
	k, body := &Kept{}, textOf(1, 30<<20)
	list := Cut(body)
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		coming, p := k.Begin("ann", list), NewParcel(list, body)
		p.Hear(coming.Lacks.String())
		if _, err := coming.Read(p); err != nil {
			b.Fatal(err)
		}
		coming.Close()
	}
}

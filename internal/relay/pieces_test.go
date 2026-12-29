package relay

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/pieces"
)

// keeper reads a body as the daemon does (proxy.lateBody).
type keeper struct {
	*pieces.Kept
	crossed []int  // bytes on the line, one for each try
	got     []byte // the last whole body
	late    time.Duration
	older   bool        // it went back to a build that knows no pieces
	mute    bool        // it reads where it may not write to the front
	each    func(n int) // called while a try's bytes come
	unnamed int         // tries whose pieces had no names
	length  int64       // of the last try, as net/http was told it
}

type countedBody struct {
	io.Reader
	n    int
	each func(int)
}

func (c *countedBody) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p[:min(len(p), 16<<10)])
	if c.n += n; c.each != nil {
		c.each(c.n)
	}
	return n, err
}

func (b *keeper) serve(w http.ResponseWriter, r *http.Request) {
	time.Sleep(b.late)
	b.length = r.ContentLength
	size, _ := strconv.ParseInt(strings.TrimPrefix(r.Header.Get(PackedHeader), "zstd "), 10, 64)
	line := &countedBody{Reader: r.Body, each: b.each}
	defer func() { b.crossed = append(b.crossed, line.n) }()
	var body []byte
	var err error
	if list := pieces.Parse(r.Header.Get(PiecesHeader), size); list != nil && !b.older {
		coming := b.Begin(r.Header.Get("Authorization"), list)
		defer coming.Close()
		if r.Header.Get("Expect") != "" && !b.mute {
			w.Header().Set(LacksHeader, coming.Lacks.String())
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del(LacksHeader)
		}
		body, err = coming.Read(line)
	} else if size == 0 {
		body, err = io.ReadAll(line)
	} else if unpack, unpackErr := pieces.Unpack(line); unpackErr == nil {
		b.unnamed++
		body, err = io.ReadAll(unpack)
		unpack.Close()
	}
	if err != nil {
		if err == pieces.ErrNotAsNamed {
			w.Header().Set(AgainHeader, NotAsNamed)
		}
		http.Error(w, err.Error(), 502)
		return
	}
	_, _ = io.Copy(io.Discard, r.Body)
	b.got = body
	_, _ = io.WriteString(w, "a")
}

// noise is a picture in base64, as far as a packer can tell.
var noise = func() string {
	raw := make([]byte, 6<<20)
	random := rand.New(rand.NewPCG(1, 2))
	for i := range raw {
		raw[i] = byte(random.Uint32())
	}
	return base64.StdEncoding.EncodeToString(raw)
}()

// chatOf is a body as Claude Code writes it: what is new stands behind the old
// messages, and the end is another one in each request.
func chatOf(model, messages, request string) string {
	return fmt.Sprintf(`{"model":%q,"messages":%q,"system":%q,"tools":%q}`, model, messages, request, strings.Repeat("tools ", 10<<10))
}

func inKeepersWorld(t *testing.T, play func(w *world, a *keeper, send func(body string) answer)) {
	inOneWorld(t, "a", []string{"a"}, func(w *world) {
		a := &keeper{Kept: &pieces.Kept{}}
		w.box("a").says(a.serve)
		play(w, a, func(body string) answer {
			r := w.request(w.Context(), "s")
			r.Body, r.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
			at := time.Now()
			response, err := w.client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			text, _ := io.ReadAll(response.Body)
			synctest.Wait()
			if response.StatusCode == 200 && !bytes.Equal(a.got, []byte(body)) {
				t.Errorf("the box has %d bytes, and not the %d that the client sent", len(a.got), len(body))
			}
			return answer{response.StatusCode, string(text), time.Since(at), response.Header}
		})
	})
}

const mb = 1 << 20

func TestOnlyWhatIsNewInAChatCrosses(t *testing.T) {
	inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
		for i, step := range []struct {
			what, body  string
			least, most int
		}{
			{"the first time, pictures packed", chatOf("m", noise[:4*mb], "1"), 3 * mb, 4 * mb * 8 / 10},
			{"one message more", chatOf("m", noise[:4*mb]+"and more", "2"), 0, 200 << 10},
			{"the same again", chatOf("m", noise[:4*mb]+"and more", "2"), 0, 100},
			{"another model", chatOf("n", noise[:4*mb]+"and more", "3"), 0, 200 << 10},
			{"old pictures dropped", chatOf("n", noise[mb:4*mb]+"and more", "4"), 0, 300 << 10},
			{"a change in the middle", chatOf("n", noise[mb:2*mb]+"changed"+noise[2*mb:4*mb], "5"), 0, 300 << 10},
		} {
			time.Sleep(10 * minute)
			got := send(step.body)
			t.Logf("%s: %d bytes of %d", step.what, a.crossed[i], len(step.body))
			if got.code != 200 || a.crossed[i] > step.most || a.crossed[i] < step.least {
				t.Error(step.what, got, a.crossed[i])
			}
		}
		if n := a.Bytes(); n == 0 || n > 5*mb {
			t.Error("of one chat it keeps", n)
		}
		time.Sleep(time.Hour + second)
		if n := a.Bytes(); n != 0 {
			t.Error("an hour later it keeps", n)
		}
		if got := send(chatOf("n", noise[:4*mb], "6")); got.code != 200 || got.took > second || a.crossed[6] < 3*mb {
			t.Error("nothing is kept, so all of it goes at once:", got, a.crossed)
		}
	})
}

// A turn below the length that is worth a question goes at once. Its pieces are
// known all the same when the whole chat comes.
func TestAShortTurnGoesUnaskedAndIsFoundAgain(t *testing.T) {
	inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
		w.livesOn("s", "a")
		send(noise[:200<<10])
		if send(chatOf("m", noise[:200<<10]+noise[mb:2*mb], "1")); a.crossed[1] < 100<<10 || a.crossed[2] > 850_000 {
			t.Error(a.crossed)
		}
	})
}

func TestAnUploadThatBreaksOffGoesOnWhereItWas(t *testing.T) {
	for what, c := range map[string]struct {
		anew   bool // on a connection on which the box had not spoken yet, 2026-12-27
		breaks func(w *world)
	}{
		"it breaks":                 {false, func(w *world) { w.box("a").cut(syscall.ECONNRESET) }},
		"it dies":                   {false, func(w *world) { w.box("a").cut(nil) }},
		"it breaks when it was new": {true, func(w *world) { w.box("a").cut(syscall.ECONNRESET) }},
	} {
		t.Run(what, func(t *testing.T) {
			inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
				if !c.anew {
					w.livesOn("s", "a")
				}
				broke := false
				a.each = func(n int) {
					if n > 2*mb && !broke {
						broke = true
						c.breaks(w)
					}
				}
				got := send(chatOf("m", noise[:4*mb], "1"))
				t.Log(a.crossed, got.took)
				if n := len(a.crossed); got.code != 200 || a.crossed[n-1] > 3*mb/2 || got.took > 2*askAfter {
					t.Error(got, a.crossed)
				}
			})
		})
	}
}

// The client is told of nothing while each try brings something, also when the box hears
// later than the front that the line has broken. Asked in between, it says that the turn is
// still coming. Until 2026-12-29 it said that it ran, and the client was told to retry.
func TestALineThatBreaksAgainAndAgainStillBringsAll(t *testing.T) {
	for _, later := range []time.Duration{0, 2 * second} {
		t.Run(later.String(), func(t *testing.T) {
			inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
				w.livesOn("s", "a")
				broke := map[int]bool{}
				a.each = func(n int) {
					if try := len(a.crossed); n > 700<<10 && !broke[try] {
						broke[try] = true
						w.box("a").cut(syscall.ECONNRESET)
						time.Sleep(later)
					}
				}
				if got := send(chatOf("m", noise[:5*mb], "1")); got.code != 200 || len(broke) < 4 {
					t.Error(got, a.crossed)
				}
			})
		})
	}
}

func TestALineThatBringsNothingIsNotTriedForEver(t *testing.T) {
	inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
		w.livesOn("s", "a")
		a.each = func(int) { w.box("a").cut(syscall.ECONNRESET) }
		if got := send(chatOf("m", noise[:4*mb], "1")); got.code != 502 || len(a.crossed) > 4 {
			t.Error(got, a.crossed)
		}
	})
}

// Whatever a box does not say, it gets a body that it can read.
func TestABoxThatDoesNotSayWhatItLacksGetsAllOfIt(t *testing.T) {
	for what, is := range map[string]keeper{"an older build": {older: true}, "it may not write": {mute: true}} {
		t.Run(what, func(t *testing.T) {
			inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
				if a.older, a.mute = is.older, is.mute; is.older {
					w.box("a").packs = PackedZstd // it went back just now, and the front does not know
				}
				for range 2 {
					got := send(chatOf("m", noise[:4*mb], "1"))
					last := a.crossed[len(a.crossed)-1]
					// A try that breaks off does so before a byte of the body has left.
					half := slices.ContainsFunc(a.crossed, func(n int) bool { return n > 0 && n < 3*mb })
					if got.code != 200 || got.took > second || half || last == 0 || len(a.crossed) > 4 {
						t.Error(got, a.crossed)
					}
					if is.older && a.length != int64(last) { // it would tell the provider so
						t.Error("of", last, "bytes the older box is told", a.length)
					}
				}
			})
		})
	}
}

func TestNothingLeavesBeforeTheBoxAsks(t *testing.T) {
	inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
		send(chatOf("m", noise[:4*mb], "1"))
		a.late = time.Minute
		if got := send(chatOf("m", noise[:4*mb], "2")); got.code != 200 || a.crossed[1] > 200<<10 {
			t.Error(got, a.crossed)
		}
	})
}

// The line breaks while the box still chooses. Nothing has left, so the front sends
// the turn again, and the agent hears nothing of it.
func TestALineThatBreaksBeforeTheBoxAsksCostsNothing(t *testing.T) {
	inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
		w.livesOn("s", "a")
		a.late = time.Minute
		time.AfterFunc(30*second, func() { a.late = 0; w.box("a").cut(syscall.ECONNRESET) })
		if got := send(chatOf("m", noise[:4*mb], "1")); got.code != 200 {
			t.Error(got, a.crossed)
		}
	})
}

func TestAWrongByteIsNotServedAndTheTurnGoesAgain(t *testing.T) {
	inKeepersWorld(t, func(w *world, a *keeper, send func(string) answer) {
		send(chatOf("m", noise[:4*mb], "1"))
		a.got[mb] ^= 1 // the bytes that it keeps
		got := send(chatOf("m", noise[:4*mb], "2"))
		t.Log(a.crossed, got.took, a.unnamed)
		if got.code != 200 || len(a.crossed) != 3 || a.unnamed != 1 {
			t.Error(got, a.crossed, a.unnamed)
		}
	})
}

// Its upload broke, and the box says that it does not have the turn. Then the box has no
// account for it any more. Nothing holds the turn there, so another box serves it.
func TestATurnThatBrokeOffIsFreeOnceItsBoxRefuses(t *testing.T) {
	inWorld(t, "a b", func(w *world) {
		w.livesOn("s", "a")
		tries := 0
		w.box("a").says(func(rw http.ResponseWriter, r *http.Request) {
			if tries++; tries > 1 {
				refuses(ReasonExhausted)(rw, r)
				return
			}
			_, _ = r.Body.Read(make([]byte, 1))
			w.box("a").cut(syscall.ECONNRESET)
		})
		if got := w.ask("s"); got.text != "b" || got.took > minute || tries != 2 {
			t.Error(got, "after", tries, "tries at its box")
		}
	})
}

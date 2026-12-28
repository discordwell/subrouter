// Package pieces carries a long body to a box without what the box still has of
// it. The front cuts the body where its own content says, about every 40 KB, and
// names each piece by its hash. The box says which it lacks, and only those cross.
// So a picture that was sent once is found again wherever it stands, and an upload
// that broke off goes on where it was.
package pieces

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"slices"
)

// Name is the first half of the SHA-256 of a piece.
type Name [16]byte

type Piece struct {
	Name Name
	Size int
}

// List says what a body is made of, in its order. Sum is the whole body's SHA-256.
type List struct {
	Sum    [sha256.Size]byte
	Pieces []Piece
}

const (
	sizeMin = 8 << 10
	sizeMax = 128 << 10
	cutMask = uint64(1<<15-1) << 49 // one place in 32,768 ends a piece
)

// gear is random numbers, and the same ones in every build: with others no cut
// would fall where the last build cut.
var gear = func() (g [256]uint64) {
	for i, x := 0, uint64(0x9E3779B97F4A7C15); i < len(g); i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		g[i] = x * 0x2545F4914F6CDD1D
	}
	return g
}()

func Cut(body []byte) *List {
	list := &List{Sum: sha256.Sum256(body)}
	for len(body) > 0 {
		end, last := min(sizeMin, len(body)), min(sizeMax, len(body))
		for hash := uint64(0); end < last; {
			hash = hash<<1 + gear[body[end]]
			end++
			if hash&cutMask == 0 {
				break
			}
		}
		sum := sha256.Sum256(body[:end])
		list.Pieces = append(list.Pieces, Piece{Name(sum[:]), end})
		body = body[end:]
	}
	return list
}

func (l *List) String() string {
	raw := slices.Clone(l.Sum[:])
	for _, p := range l.Pieces {
		raw = binary.BigEndian.AppendUint32(append(raw, p.Name[:]...), uint32(p.Size))
	}
	return base64.RawStdEncoding.EncodeToString(raw)
}

// Parse is nil unless text is the list of a body of size bytes.
func Parse(text string, size int64) *List {
	raw, err := base64.RawStdEncoding.DecodeString(text)
	if err != nil || len(raw) <= sha256.Size || (len(raw)-sha256.Size)%20 != 0 {
		return nil
	}
	l := &List{Sum: [sha256.Size]byte(raw)}
	for raw = raw[sha256.Size:]; len(raw) > 0; raw = raw[20:] {
		p := Piece{Name(raw), int(binary.BigEndian.Uint32(raw[16:]))}
		if p.Size < 1 || p.Size > sizeMax {
			return nil
		}
		l.Pieces, size = append(l.Pieces, p), size-int64(p.Size)
	}
	if size != 0 {
		return nil
	}
	return l
}

// set is some of a body's pieces, one bit for each.
type set []byte

func (l *List) none() set    { return make(set, (len(l.Pieces)+7)/8) }
func (s set) has(i int) bool { return s[i/8]&(1<<(i%8)) != 0 }
func (s set) put(i int)      { s[i/8] |= 1 << (i % 8) }
func (s set) del(i int)      { s[i/8] &^= 1 << (i % 8) }
func (s set) String() string { return base64.RawStdEncoding.EncodeToString(s) }
func (l *List) all() (s set) {
	s = l.none()
	for i := range l.Pieces {
		s.put(i)
	}
	return s
}

// skipped begins a frame that zstd skips, with the set of the pieces that follow
// it. So a body of which everything crosses is one that any build can unpack.
const skipped = 0x184D2A50

var ErrNotAsNamed = errors.New("the body is not the one that its front has named")

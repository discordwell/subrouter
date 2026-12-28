package pieces

import (
	"encoding/base64"
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/zstd"
)

var packer = sync.OnceValue(func() *zstd.Encoder {
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(2), zstd.WithWindowSize(1<<20),
		zstd.WithAllLitEntropyCompression(true)) // else a picture, and most of a long chat is pictures, crosses at its full size
	if err != nil {
		panic(err) // the options are constant
	}
	return encoder
})

const frameMax = 1 << 20

// Parcel is a body on its way to a box. It is packed when the box asks for it: what
// the box lacks is known then.
type Parcel struct {
	Lacks atomic.Int64 // how many of its bytes the box said that it lacks

	list  *List
	body  []byte
	lacks atomic.Pointer[set] // what the box said. Nil: nothing, so it gets all of it
	wants set                 // what crosses, settled by the first Read
	i, at int                 // the next piece, and where it begins
	out   []byte              // packed, and not handed out yet
}

func NewParcel(list *List, body []byte) *Parcel { return &Parcel{list: list, body: body} }

// Hear is told what the box says that it lacks. It has to come before the box asks
// for the body: Read never waits, or a line that breaks would leave net/http waiting
// for it for ever.
func (p *Parcel) Hear(lacks string) {
	said, err := base64.RawStdEncoding.DecodeString(lacks)
	if said := set(said); err == nil && len(said) == len(p.list.none()) {
		for i, piece := range p.list.Pieces {
			if said.has(i) {
				p.Lacks.Add(int64(piece.Size))
			}
		}
		p.lacks.Store(&said)
	}
}

func (p *Parcel) Read(to []byte) (int, error) {
	if p.wants == nil {
		if p.wants = p.list.all(); p.lacks.Load() != nil {
			p.wants = *p.lacks.Load()
		}
		p.out = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, skipped), uint32(len(p.wants)))
		p.out = append(p.out, p.wants...)
	}
	if len(p.out) == 0 {
		if p.out = p.pack(); len(p.out) == 0 {
			p.body = nil // the answer goes on for minutes
			return 0, io.EOF
		}
	}
	n := copy(to, p.out)
	p.out = p.out[n:]
	return n, nil
}

// pack is the next run of pieces that have to cross.
func (p *Parcel) pack() []byte {
	for ; p.i < len(p.list.Pieces) && !p.wants.has(p.i); p.i++ {
		p.at += p.list.Pieces[p.i].Size
	}
	from := p.at
	for ; p.i < len(p.list.Pieces) && p.wants.has(p.i) && p.at-from < frameMax; p.i++ {
		p.at += p.list.Pieces[p.i].Size
	}
	if p.at == from {
		return nil
	}
	return packer().EncodeAll(p.body[from:p.at], nil)
}

func (p *Parcel) Close() error { return nil }

// Unpack reads what a front has packed.
func Unpack(from io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(from, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(8<<20))
}

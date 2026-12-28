package relay

import (
	"bytes"
	"net/http"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// A turn is mostly the conversation so far, as JSON, and the client's side of
// the link sends it. Packed, it is a fraction of the bytes. The box unpacks it
// before it reads anything, so the provider is sent the client's own bytes.

var packer = sync.OnceValue(func() *zstd.Encoder {
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(2), zstd.WithWindowSize(1<<20),
		zstd.WithAllLitEntropyCompression(true)) // else a picture, and most of a long chat is pictures, crosses at its full size
	if err != nil {
		panic(err) // the options are constant
	}
	return encoder
})

// pack is body compressed, or nil when that is not worth it.
func pack(header http.Header, body []byte) []byte {
	if len(body) < bodyCompressMin || header.Get("Content-Encoding") != "" {
		return nil
	}
	packed := packer().EncodeAll(body, make([]byte, 0, len(body)/3))
	if len(packed) > len(body)*9/10 {
		return nil
	}
	return bytes.Clone(packed) // it is kept until the answer, without the room that it did not need
}

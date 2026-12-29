package ledger

import (
	"math"

	"github.com/discordwell/subrouter/internal/models"
)

// USD is dollars by kind of token.
type USD struct {
	New    float64 `json:"uncached_input"`
	Read   float64 `json:"cache_read"`
	Write  float64 `json:"cache_write"`
	Output float64 `json:"output"`
	Total  float64 `json:"total"`
}

func (u *USD) Add(other USD) {
	u.New += other.New
	u.Read += other.Read
	u.Write += other.Write
	u.Output += other.Output
	u.Total += other.Total
}

// Cents rounds each figure to the cent.
func (u USD) Cents() *USD {
	round := func(v float64) float64 { return math.Round(v*100) / 100 }
	return &USD{round(u.New), round(u.Read), round(u.Write), round(u.Output), round(u.Total)}
}

// Cost is what the tokens cost at p. A cache write of which the provider did not say how long it lasts costs the long price: the
// main threads of Claude Code that come through here write for an hour (PATCHES §21).
func (t Tokens) Cost(p models.Price) USD {
	usd := USD{
		New:    float64(t.New) * p.New / 1e6,
		Read:   float64(t.Read) * p.Read / 1e6,
		Write:  (float64(t.Write5m)*p.ShortWrite + float64(t.Write1h+t.WriteUnsplit)*p.LongWrite) / 1e6,
		Output: float64(t.Output) * p.Output / 1e6,
	}
	usd.Total = usd.New + usd.Read + usd.Write + usd.Output
	return usd
}

// Again is what it cost at p to send tokens anew that a cache had held, the short ones for a short time, over what reading them
// there would have cost. A provider that names no cache writes took them as new input.
func (t Tokens) Again(p models.Price, tokens, short int64) float64 {
	long := p.LongWrite
	if t.Write5m+t.Write1h+t.WriteUnsplit == 0 {
		long = p.New
	}
	return (float64(short)*(p.ShortWrite-p.Read) + float64(tokens-short)*(long-p.Read)) / 1e6
}

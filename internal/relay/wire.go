package relay

// What a relay and a box say to each other. The box's half is
// internal/proxy/handover.go. Every name starts with X-Subrouter-, so none
// reaches a provider (PATCHES §101).
const (
	// ReachesHeader lists the boxes the relay can send this turn to, as
	// certificate pins separated by commas. Empty, it is a relay's still.
	ReachesHeader = "X-Subrouter-Relay"
	// GoToHeader on a 421 names the box to send the turn to, by its pin.
	GoToHeader = "X-Subrouter-Go-To"
	// PackedHeader says that the relay compressed the body, and how long the
	// client's was: "zstd 4194304". On a box's readiness answer it says that a
	// body may come so.
	PackedHeader = "X-Subrouter-Packed"
	PackedZstd   = "zstd"
	// ReasonHeader with ReasonDraining on a 503: the box is stopping, and has
	// not taken the turn.
	ReasonHeader   = "X-Subrouter-Reason"
	ReasonDraining = "draining"
	// A box names the pool that an answer of a provider came from, and says when
	// it is about the account that it was told to use.
	poolHeader          = "X-Subrouter-Pool"
	targetRefusedHeader = "X-Subrouter-Target-Refused"
)

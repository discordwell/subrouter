package relay

// What a front, or a relay, and a box say to each other. The box's half is
// internal/proxy/handover.go. Every name starts with X-Subrouter-, so none
// reaches a provider (PATCHES §101).
const (
	// ReachesHeader lists the boxes that this turn can be sent on to, as
	// certificate pins separated by commas. Empty, it is a relay's still.
	ReachesHeader = "X-Subrouter-Relay"
	// GoToHeader on a 421 names the box to send the turn to, by its pin. With
	// ReasonPlaced the session was only just given a place there; without, it
	// lives there.
	GoToHeader = "X-Subrouter-Go-To"
	// FrontHeader says that a front brings this turn and does its waiting, so the
	// box answers with AgainHeader where it would wait or have others help. With
	// FrontDecides a daemon that sees more accounts than the box stands behind the
	// front: the box refuses rather than make do with a smaller model.
	FrontHeader  = "X-Subrouter-Front"
	FrontDecides = "decides"
	// LeftHeader says that the chat has left the box that this one may know it on:
	// that box is gone, or has no account for it.
	LeftHeader = "X-Subrouter-Left"
	// HideHeader says that the client behind the front may not learn which
	// accounts there are.
	HideHeader = "X-Subrouter-Hide-Accounts"
	// AgainHeader on an answer: nothing ran, and the same turn may be served
	// later. Its value is the reason.
	AgainHeader = "X-Subrouter-Again"
	// PackedHeader says that the relay compressed the body, and how long the
	// client's was: "zstd 4194304". On a box's readiness answer it says that a
	// body may come so.
	PackedHeader = "X-Subrouter-Packed"
	PackedZstd   = "zstd"
	// ReasonHeader is why a box itself answered. ReasonDraining on a 503: it is
	// stopping, and has not taken the turn.
	ReasonHeader   = "X-Subrouter-Reason"
	ReasonDraining = "draining"
	ReasonPlaced   = "session_placed_on_another_box"
	// ReasonNotHeld on a 503: the account that the client pinned is not on this
	// box.
	ReasonNotHeld = "account_not_found"
	// The rest are refusals by a box that has no account for this turn. Another
	// box may have one.
	ReasonExhausted     = "pool_exhausted"
	ReasonNoAccount     = "account_selection"
	ReasonLoginRefused  = "login_refused"
	ReasonLoginUnusable = "login_unusable"
	ReasonAccountLimit  = "account_limit"
	// ReasonPaused: the account has met too many requests at once and rests.
	ReasonPaused = "admission_paused"
	// A box names the pool that an answer of a provider came from, and says when
	// it is about the account that it was told to use.
	poolHeader          = "X-Subrouter-Pool"
	targetRefusedHeader = "X-Subrouter-Target-Refused"
)

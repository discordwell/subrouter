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
	// GoBehind there is the daemon behind a front that says FrontDecides: the chat has
	// to leave its account, for the reason in ReasonHeader, and that daemon sees more
	// accounts than the box.
	GoBehind = "behind"
	// FrontHeader says that a front brings this turn and does its waiting, so the
	// box answers with AgainHeader where it would wait or have others help. With
	// FrontDecides a daemon that sees more accounts than the box stands behind the
	// front: the box refuses rather than make do with a smaller model, and has that
	// daemon place a chat anew that has to leave its account (GoBehind).
	FrontHeader  = "X-Subrouter-Front"
	FrontDecides = "decides"
	// LeftHeader says that the chat has left the box that this one may know it on, and
	// why: that box's own reason, or LeftSilent.
	LeftHeader = "X-Subrouter-Left"
	LeftSilent = "peer_down"
	// HideHeader says that the client behind the front may not learn which
	// accounts there are.
	HideHeader = "X-Subrouter-Hide-Accounts"
	// AgainHeader on an answer: nothing ran, and the same turn may be served
	// later. Its value is the reason.
	AgainHeader = "X-Subrouter-Again"
	// AgainInHeader beside it is in how long, when the box knows: an account rests for
	// so long. A Go duration.
	AgainInHeader = "X-Subrouter-Again-In"
	// AgainOnlyHereHeader beside it: a provider may be running the turn. The box tries it
	// again on the same account, and no other box may have it.
	AgainOnlyHereHeader = "X-Subrouter-Again-Only-Here"
	// PutOffHeader on a turn: for how long its account has put it off by now (ReasonPaused),
	// a Go duration. After a minute its box lets the chat go where there is room.
	PutOffHeader = "X-Subrouter-Put-Off"
	// TookHeader on an answer says for what the turn waited at the box until its first byte
	// (proxy.requestProgress), for the front's line in the log. On a turn it asks for that: a
	// front that does not would pass the answer's on to its client.
	TookHeader = "X-Subrouter-Took"
	// NotAsNamed is one: the body was not the one that its list names.
	NotAsNamed = "not_as_named"
	// AsHeader is the model as which the daemon that placed a chat has it served, since the
	// one that its agent asks for is used up everywhere it sees. It stands on the 421 that
	// names the box, and the front tells the box with each turn. The front keeps it with the
	// chat's place, and has that daemon look at each turn first: the model may be back.
	AsHeader = "X-Subrouter-As"
	// PackedHeader says that the relay compressed the body, and how long the
	// client's was: "zstd 4194304". On a box's readiness answer it says that a
	// body may come so.
	PackedHeader = "X-Subrouter-Packed"
	PackedZstd   = "zstd"
	// PackedPieces on that answer: the body may come in pieces, without a length. A build
	// that does not say so would send it on to the provider as one of unknown length.
	PackedPieces = "zstd, pieces"
	// PiecesHeader names the pieces of a long body (pieces.List). LacksHeader on a
	// 103 is which of them the box lacks, said before it asks for the body. An older
	// box says nothing, and gets all of them.
	PiecesHeader = "X-Subrouter-Pieces"
	LacksHeader  = "X-Subrouter-Lacks"
	// ReasonHeader is why a box itself answered. ReasonDraining on a 503: it is
	// stopping, and has not taken the turn.
	ReasonHeader   = "X-Subrouter-Reason"
	ReasonDraining = "draining"
	ReasonPlaced   = "session_placed_on_another_box"
	// ReasonNotHeld on a 503: the account that the client pinned is not on this
	// box.
	ReasonNotHeld = "account_not_found"
	// ReasonNoOtherBox on a 503: the daemon in the front's process knows no other box
	// with room for a chat that lost its own (Carried.Others).
	ReasonNoOtherBox = "no_other_box"
	// The rest are refusals by a box that has no account for this turn. Another
	// box may have one.
	ReasonExhausted     = "pool_exhausted"
	ReasonNoAccount     = "account_selection"
	ReasonLoginRefused  = "login_refused"
	ReasonLoginUnusable = "login_unusable"
	ReasonAccountLimit  = "account_limit"
	// ReasonRefused: the provider's 403, which may be about this request alone. Another box
	// is asked, nobody waits for one, and if none serves it the client reads the first 403.
	ReasonRefused = "request_refused"
	// ReasonPaused: the account has met too many requests at once and rests.
	ReasonPaused = "admission_paused"
	// A box names the pool that an answer of a provider came from, and says when
	// it is about the account that it was told to use.
	PoolHeader          = "X-Subrouter-Pool"
	PeerHeader          = "X-Subrouter-Peer" // the box to which the daemon here passed the turn on
	TargetRefusedHeader = "X-Subrouter-Target-Refused"
	// AccountHeader: the account that answered.
	AccountHeader = "X-Subrouter-Account"
	// NoRetryHeader: the client wants one try alone.
	NoRetryHeader = "X-Subrouter-No-Retry"
)

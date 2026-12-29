package proxy

// Switchboard: the pool board at /_subrouter/pool.
//
// WHY IT LIVES ON THE LOCAL DAEMON AND NOWHERE ELSE
//
// authorizeAdmin accepts loopback or a bearer token. Browsers do not send
// Authorization on a top-level navigation, there is no cookie or query-param
// fallback, there is no CORS anywhere in this tree, and a preflight OPTIONS
// would be answered 405 by every admin handler's method check. So a board
// served FROM the box is unreachable by browser, and a board that fetches the
// box FROM the browser is blocked twice over. Exactly one topology works:
// served from the local daemon, with the peer fetched server-side through the
// already-configured RemotePool. That also means the peer token never reaches
// the page: RemotePool.usageForDecision gives the bytes of the peer's page alone.
//
// WHAT THIS FILE REFUSES TO DO
//
// It does not re-implement eligibility. State comes from the scheduler's own
// exported verdicts (UsableForNewSession, Exhausted)
// and the ordering column comes from Scheduler.Explain, which shares its
// comparator with Pick. A board with a private copy of those rules is a second
// router that drifts from the first one silently, and a check written from the
// same misunderstanding agrees with itself.
//
// It also does not pass provider vocabulary through. accounts.UsageWindow and
// accounts.CreditsInfo carry NO json tags, so upstream rows marshal as `Name`,
// `UsedPercent`, `LimitWindowSeconds`, `ResetAfterSeconds`, `Feature`. A page
// written against `used_percent` would render every account at a silent zero.
// Everything is re-projected into poolRow with explicit snake_case tags, so the
// trap is unreachable from the front end by construction.

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

//go:embed pool_ui.html
var poolPageHTML string

// poolNameLocal is this daemon among the pools of a row. A box goes by its name.
const poolNameLocal = "local"

// Row states. Ordered here roughly worst-to-best for the legend's sake.
const (
	// poolStateUnknown is an account the scheduler has never scored, or whose
	// score is a carried seed rather than a measurement. withNormalizedUsage
	// omits the normalized block for exactly this case, deliberately, because
	// publishing an optimistic default "would assert capacity nobody measured".
	// The board honours that: unknown is never painted as healthy and is never
	// offered as a pin target. Absence is not health.
	poolStateUnknown = "unknown"
	// poolStateWeek is the weekly/bottleneck window at zero.
	poolStateWeek = "week"
	// poolStateShort is the 5h window at zero. Claude-only in practice: a
	// weekly-only Codex account aliases its short headroom to the weekly level.
	poolStateShort = "short"
	// poolStateBurn is not exhausted, but takes no new session now: the 5% floor of
	// the 5h window, its burn projection, the owner's reserve, a login that is
	// refused, or as many sessions as it can pay for. A routing preference,
	// NOT an exhaustion: a pin to a burn account holds unless the owner's hard
	// holdout evicts it (Scheduler.Evicted); a pin to an exhausted one is
	// erased on the next turn.
	poolStateBurn = "burn"
	// poolStatePristine is an account whose weekly window has not started
	// (Score.WeeklyUnstarted): its tumbling fuse has never been lit, so
	// nothing is at risk yet. Its daemon sends one tiny request itself to
	// start its clock (PATCHES §90), and the router gives it the next new
	// session.
	poolStatePristine = "pristine"
	poolStateOK       = "ok"
)

// Fuse readings for a tumbling weekly window.
const (
	poolFusePristine = "pristine"
	poolFuseRunning  = "running"
)

// poolBoard is the whole snapshot. One struct, one JSON document, one render.
type poolBoard struct {
	GeneratedAt time.Time     `json:"generated_at"`
	Local       poolPanel     `json:"local"`
	Boxes       []poolPanel   `json:"boxes"`
	Rows        []poolRow     `json:"rows"`
	Spill       []poolSpill   `json:"spill"`
	Rollup      poolRollup    `json:"rollup"`
	Sessions    []poolSession `json:"sessions"`
	// ScopedModel names the model pool this board's ORDERING was computed
	// against, empty for the account-wide view. It is published because the
	// rank column is only interpretable next to it: with a model pool active,
	// routing ranks on that pool's window and an unscoped board will name a
	// different winner while looking equally authoritative. That mismatch went
	// undiagnosed for an afternoon precisely because the board never said which
	// question it was answering.
	ScopedModel string `json:"scoped_model,omitempty"`
}

// poolRollup counts DISTINCT accounts, not loaded instances.
//
// An account loaded on two daemons is ONE upstream meter seen twice: both
// read the same weekly clock from the same provider, so summing or averaging
// them reports capacity that does not exist. Accounts is therefore the deduped
// figure and Instances is the raw one.
type poolRollup struct {
	Accounts     int `json:"accounts"`
	Instances    int `json:"instances"`
	Shared       int `json:"shared"`
	OrphanedPins int `json:"orphaned_pins"`
}

// poolPanel is one daemon's header: this one's, or a box's.
type poolPanel struct {
	Name string `json:"name"`
	// Label is the host as configured, never a token or a full URL with
	// credentials in it.
	Label     string `json:"label"`
	Reachable bool   `json:"reachable"`
	// AsOf is when this panel's data was actually measured. On a failed peer
	// read it keeps the ORIGINAL timestamp of the retained payload, so the
	// board can say "40s old" instead of implying it is current.
	AsOf time.Time `json:"as_of"`
	// Draining, ActiveProxyRequests and StartedAt are this daemon's own alone.
	Draining            bool   `json:"draining,omitempty"`
	ActiveProxyRequests *int64 `json:"active_proxy_requests,omitempty"`
	StartedAt           string `json:"started_at,omitempty"`
	Error               string `json:"error,omitempty"`
	// Ready counts the accounts that the scheduler would give a NEW session on
	// that daemon, of Total.
	Ready int `json:"ready"`
	Total int `json:"total"`
	// Pins is this daemon's chats that are on an account there.
	Pins int `json:"pins"`
}

// poolWindow is one provider window, re-tagged. See the file header for why
// nothing upstream is passed through raw.
type poolWindow struct {
	Name          string  `json:"name"`
	Feature       string  `json:"feature,omitempty"`
	UsedPercent   float64 `json:"used_percent"`
	WindowSeconds int64   `json:"window_seconds"`
	ResetSeconds  int64   `json:"reset_seconds"`
	// Binding marks the window that sets this account's headroom -- the one
	// actually refusing traffic. Without it a reader has to guess why an
	// account reading headroom 0 also reads short_headroom 1.
	Binding bool `json:"binding"`
}

// poolFuse models a tumbling weekly window.
//
// A Codex weekly window does not run until the account is first used; from then
// it counts down at 1s/s to zero regardless of spend, and whatever is left is
// forfeited at the roll. So PRISTINE (clock never started, nothing at risk) and
// RUNNING (lit, budget burning down on a timer) are completely different
// operational states that read identically on a headroom meter -- both say
// "100% left". This is the distinction the board exists to show.
type poolFuse struct {
	State string `json:"state"`
	// Elapsed is the fraction of the window the CLOCK has consumed.
	Elapsed float64 `json:"elapsed"`
	// Spent is the fraction of the BUDGET consumed.
	Spent float64 `json:"spent"`
	// Forfeit is the gap between them, clamped at zero: budget that can no
	// longer be spent at an even pace, because the time it needed is gone. This
	// is the number no meter shows, and it is the whole point of a tumbling
	// window. It is a pace statement, not a certainty -- spending faster than
	// even pace for the rest of the window still recovers some of it.
	Forfeit      float64 `json:"forfeit"`
	ResetSeconds int64   `json:"reset_seconds"`
	// WindowSeconds is the full length; Elapsed is derived as
	// (WindowSeconds-ResetSeconds)/WindowSeconds.
	WindowSeconds int64 `json:"window_seconds"`
}

// poolRow is one DISTINCT account, keyed by (provider, id) across both daemons.
type poolRow struct {
	Key      string `json:"key"`
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Email    string `json:"email,omitempty"`
	// Pools lists the daemons holding this account, "local" and the boxes by
	// name. Two entries means one subscription loaded twice, NOT two
	// subscriptions.
	Pools  []string `json:"pools"`
	Shared bool     `json:"shared"`

	AuthMode  string `json:"auth_mode"`
	AuthValid bool   `json:"auth_valid"`
	// Active marks the daemon's currently-SELECTED account. Deliberately not
	// rendered as "enabled": it is absent on every other row, and treating it
	// as availability collapses the pool to whichever account is serving.
	ActiveOn []string `json:"active_on,omitempty"`

	// Measured is false when the scheduler holds no score at all. Fresh is
	// false when the score is a carried seed. Either one renders unknown.
	Measured bool `json:"measured"`
	Fresh    bool `json:"fresh"`

	State     string `json:"state"`
	StateNote string `json:"state_note"`
	// BindingWindow names the window setting Headroom -- the cheapest possible
	// answer to "headroom says 0 but short_headroom says 1, so which is it?".
	BindingWindow string `json:"binding_window,omitempty"`

	ShortLeft    *float64  `json:"short_left,omitempty"`
	ShortResetS  *int64    `json:"short_reset_s,omitempty"`
	ShortWindowS *int64    `json:"short_window_s,omitempty"`
	WeeklyLeft   *float64  `json:"weekly_left,omitempty"`
	WeeklyRollS  *int64    `json:"weekly_roll_s,omitempty"`
	Headroom     *float64  `json:"headroom,omitempty"`
	WeeklyOnly   bool      `json:"weekly_only"`
	Fuse         *poolFuse `json:"fuse,omitempty"`
	// FableResets counts the account's unclaimed resets that clear only the
	// Fable limit (PATCHES §64).
	FableResets int `json:"fable_resets,omitempty"`
	// WeeklyUnstarted is Score.WeeklyUnstarted: the weekly window has not
	// started, so the next new session goes here first. The fuse, the state and
	// the state note read it too.
	WeeklyUnstarted bool `json:"weekly_unstarted,omitempty"`
	// SelfStart is the row's daemon's own turns on an account whose week
	// still reads unstarted, as its usage-status publishes them (PATCHES
	// §90.2). It is shown, never ranked on.
	SelfStart *SelfStartSent `json:"self_start,omitempty"`
	// PinOnly is one of this daemon's accounts that takes pinned sessions
	// only (PATCHES §98, pinned_only). A peer's row says it
	// through its verdict, which the board does not read.
	PinOnly bool `json:"pin_only,omitempty"`

	// Live is CURRENT concurrency and is local-only. LiveKnown false means the
	// number is unavailable, which must render as "-" and never as 0.
	Live      int  `json:"live"`
	LiveKnown bool `json:"live_known"`
	// Pins is this daemon's chats whose place is this account. Never presented
	// as load: most of them are at rest.
	Pins int `json:"pins"`

	// Rank/Reason come from Scheduler.Explain on the LOCAL pool, so they are
	// the router's own ordering, not a reconstruction.
	Rank   int    `json:"rank,omitempty"`
	Reason string `json:"reason,omitempty"`

	// Pinnable is the single gate the switch palette reads (decidePinnable).
	Pinnable   bool   `json:"pinnable"`
	PinRefusal string `json:"pin_refusal,omitempty"`

	Windows []poolWindow `json:"windows,omitempty"`

	// Resets is every saved reset the account holds, compact: its daemon's
	// usage-status list, or what its complimentary_reset says when that
	// daemon publishes none, with ResetsPartial set (poolResetsOf, PATCHES
	// §91.2). Absent with no reading. Shown, never ranked on.
	Resets        []poolReset `json:"resets,omitzero"`
	ResetsPartial bool        `json:"resets_partial,omitempty"`
	// ResetsFromClaim marks Resets as known from the account's last landed
	// claim, not from a reading (its daemon's resets_from_claim, PATCHES
	// §102). Absent from a daemon before §102.
	ResetsFromClaim bool `json:"resets_from_claim,omitempty"`
}

// poolSpill is where a new chat of this machine would go now, for one provider, as `sr
// budget` ranks what was read last. A turn asks the boxes itself.
type poolSpill struct {
	Provider   accounts.Provider `json:"provider"`
	PreferPeer bool              `json:"prefer_peer"`
	Pool       string            `json:"pool"`
	Account    string            `json:"account"`
	Reason     string            `json:"reason"`
}

// poolSession is one chat that this daemon has a record of, and where it is.
//
// There is deliberately no "idle" or "last turn" column: UpdatedAt is when the
// chat was given its place, and a chat in daily use for three days still
// carries a three-day-old stamp.
type poolSession struct {
	AgentType string `json:"agent_type"`
	SessionID string `json:"session_id"`
	Provider  string `json:"provider"`
	// AccountID is the account that serves the chat, and On the box that has it,
	// empty for an account of this daemon.
	AccountID string `json:"account_id"`
	On        string `json:"on,omitempty"`
	// AccountLabel is the account row's label, when this daemon or a box holds
	// the account. The page names the account by it; pins take the ID.
	AccountLabel string `json:"account_label,omitempty"`
	Live         bool   `json:"live"`
	// Orphaned means the chat is on no box and this daemon holds no such
	// account. Its next turn is placed anew.
	Orphaned  bool   `json:"orphaned"`
	State     string `json:"state,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func (s Server) handlePoolPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Served verbatim, with nothing interpolated. The page fetches
	// /_subrouter/pool.json same-origin, which loopback authorizes for free, so
	// no credential ever enters the document and there is no injection surface
	// to reason about.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, poolPageHTML)
}

func (s Server) handlePoolData(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// The board ranks for the SAME model pool and the SAME machine routing
	// would use, because a ranking computed under different scoping is a
	// different answer wearing the router's authority. ?model= selects the
	// pool; absent, the board shows the unscoped ordering and says so.
	board := s.poolBoard(r.Context(), models.Pool(r.URL.Query().Get("model")), clientRemoteIP(r))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, board)
}

// poolPinRequest is the force-switch payload.
//
// Sessions are named as (agent_type, session_id) pairs rather than composite
// keys, so ScopedSessionKey does the normalizing -- notably the codex
// truncate-at-first-colon rule, which a caller assembling keys by hand gets
// wrong and which would then write a row nothing ever reads.
type poolPinRequest struct {
	AccountID string        `json:"account_id"`
	Sessions  []session.Ref `json:"sessions"`
}

type poolMutationResponse struct {
	OK      int      `json:"ok"`
	Skipped int      `json:"skipped"`
	Errors  []string `json:"errors,omitempty"`
	DryRun  bool     `json:"dry_run,omitempty"`
	Refs    []string `json:"refs,omitempty"`
}

// handlePoolPin writes sticky assignments -- the SAME primitive the
// X-Subrouter-Account-ID header uses. The forced branch of selectAccount calls
// Sessions.Put; so does this. It is not header injection (the board cannot add a
// header to somebody else's agent request); it performs the write that header
// would have performed, and the next turn picks it up because Sessions.Get
// re-reads the file on every read. No restart, no reload, no signal.
func (s Server) handlePoolPin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Sessions == nil {
		http.Error(w, "session store not configured", http.StatusInternalServerError)
		return
	}
	var req poolPinRequest
	if err := decodePoolBody(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.AccountID) == "" || len(req.Sessions) == 0 {
		http.Error(w, "account_id and at least one session are required", http.StatusBadRequest)
		return
	}

	// Resolve against the LOCAL pool only. Pinning a local session to a peer
	// account writes a row findAccount cannot resolve: the sticky branch falls
	// through, the scheduler picks locally, and the assignment is overwritten
	// on that same turn. That is where the existing orphans came from, so the
	// board refuses to make more.
	localAccounts := s.accountListContext(r.Context())
	account, ok := findAccount(localAccounts, req.AccountID)
	if !ok {
		http.Error(w, "account is not loaded on this daemon; a chat gets to a box's account by itself, not by a pin", http.StatusConflict)
		return
	}
	// The next turn of a chat that does not name this account leaves it again.
	if s.pinOnlyAccount(account.ID) {
		http.Error(w, "account takes only chats that ask for it by name (pinned_only)", http.StatusConflict)
		return
	}
	// Exhausted targets are refused because a pin to one is self-erasing:
	// stayOf drops it on the exhaustion check and selection then
	// overwrites the row with its own choice. The operator would see a switch
	// that silently did not happen.
	// Unscoped on purpose: a pin is not per-model, so the refusal must key on
	// the account being spent outright rather than on one model's pool.
	scheduler := s.poolScheduler("", clientRemoteIP(r))
	if scheduler.Exhausted(account.Provider, account.ID) {
		http.Error(w, "account is exhausted; a pin to it is dropped and overwritten on the next turn", http.StatusConflict)
		return
	}
	// Same self-erasure for a holdout account: it is evicted on the next turn.
	if scheduler.InHoldout(account.Provider, account.ID) {
		http.Error(w, "account is inside its owner's holdout; no session may be pinned to it", http.StatusConflict)
		return
	}

	out := poolMutationResponse{}
	for _, ref := range req.Sessions {
		if strings.TrimSpace(ref.SessionID) == "" {
			out.Skipped++
			continue
		}
		refusal := s.chatIsElsewhere(ref)
		if of := providerForStoredSession(ref.AgentType); refusal == "" && of != accountProviderFor(account.Provider) {
			refusal = ref.SessionID + " is a chat with " + string(of) + ", and " + account.ID + " is an account of " + string(account.Provider)
		}
		if refusal != "" {
			out.Skipped, out.Errors = out.Skipped+1, append(out.Errors, refusal)
			continue
		}
		if _, err := s.Sessions.Put(ref.AgentType, ref.SessionID, account.ID, ""); err != nil {
			out.Errors = append(out.Errors, err.Error())
			continue
		}
		out.OK++
	}
	writeJSON(w, out)
}

// placeOf is where a chat of this daemon is, by its record: the box that serves
// it, as its front or its hold knows, else where it was sent last. For a chat on
// a box the record's own account is a placeholder. Once the box is off the list
// the chat goes on here, on that account, and nothing else writes that down.
func (s Server) placeOf(chat session.Assignment) session.Place {
	on := chat.Chosen.Place
	if at := s.recordLivesAt(chat.AgentType, chat.SessionID, chat); at.Box != "" && at.Account != "" {
		on = session.Place{Account: at.Account, On: at.Box}
	}
	if on.On != "" && slices.ContainsFunc(s.peers(), func(p *RemotePool) bool { return p.name() == on.On }) {
		return on
	}
	return session.Place{Account: chat.AccountID}
}

// chatIsElsewhere is why the board can neither move nor release a chat that a
// box serves: this daemon's record of it is not what sends its turns there.
// "" for a chat that is here.
func (s Server) chatIsElsewhere(ref session.Ref) string {
	chat, ok := s.Sessions.Get(ref.AgentType, ref.SessionID)
	if !ok {
		chat = session.Assignment{AgentType: ref.AgentType, SessionID: ref.SessionID}
	}
	if at := s.placeOf(chat); at.On != "" {
		return ref.SessionID + " is on " + at.On + ", and only chats on this machine are moved or released here"
	}
	return ""
}

// handlePoolUnpin forgets the place of chats that are here, so that their next
// turn is placed anew.
func (s Server) handlePoolUnpin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Sessions == nil {
		http.Error(w, "session store not configured", http.StatusInternalServerError)
		return
	}
	var req poolPinRequest
	if err := decodePoolBody(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Sessions) == 0 {
		http.Error(w, "at least one session is required", http.StatusBadRequest)
		return
	}
	out, here := poolMutationResponse{}, []session.Ref{}
	for _, ref := range req.Sessions {
		if refusal := s.chatIsElsewhere(ref); refusal != "" {
			out.Errors = append(out.Errors, refusal)
			continue
		}
		here = append(here, ref)
	}
	removed, err := s.Sessions.DeleteMany(here)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out.OK, out.Skipped = removed, len(req.Sessions)-removed
	writeJSON(w, out)
}

// handlePoolPrune deletes ORPHANED assignments only: chats that are on no box
// and name an account this daemon does not hold. That is checked against the
// live account list. Nothing is pruned on age, which no record here tells.
func (s Server) handlePoolPrune(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Sessions == nil {
		http.Error(w, "session store not configured", http.StatusInternalServerError)
		return
	}
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	if err := decodePoolBody(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var doomed []session.Ref
	var labels []string
	for _, chat := range s.poolSessions(s.accountListContext(r.Context()), nil) {
		// Never prune a row with in-flight work, however orphaned it looks: the
		// turn resolved its account before this ran and the row may be about to
		// be rewritten underneath us.
		if !chat.Orphaned || chat.Live {
			continue
		}
		doomed = append(doomed, session.Ref{AgentType: chat.AgentType, SessionID: chat.SessionID})
		labels = append(labels, chat.AgentType+" "+chat.SessionID+" -> "+chat.AccountID)
	}
	sort.Strings(labels)

	if req.DryRun {
		writeJSON(w, poolMutationResponse{OK: len(doomed), DryRun: true, Refs: labels})
		return
	}
	removed, err := s.Sessions.DeleteMany(doomed)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, poolMutationResponse{OK: removed, Refs: labels})
}

func decodePoolBody(r *http.Request, into any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, into); err != nil {
		return errors.New("invalid JSON body")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Snapshot assembly
// ---------------------------------------------------------------------------

// poolScheduler is the scheduler as ROUTING sees it, and it is now literally
// the same constructor selection calls rather than a second assembly that
// claimed to be.
//
// The previous version built its own chain and left out ForModel, WithReserves
// and WithMachine while its comment asserted that "asking this object for a
// verdict is the only way the board and the router cannot disagree". Omitting
// ForModel was the expensive one: with a model pool active the board ranked on
// the account-wide week and routing ranked on the model's, so the board named a
// winner routing would never pick and stated a confident reason for it.
//
// poolModel empty means the board is deliberately showing the UNSCOPED
// ordering, which is a different question from "where does an opus request go".
// Callers pass it explicitly so that difference is a choice rather than an
// omission.
func (s Server) poolScheduler(poolModel, machineID string) selectacct.Scheduler {
	return s.selectionScheduler(poolModel, machineID)
}

// liveSessionKeys is each chat with a turn under way: on this daemon's accounts,
// or in its front, which carries those of a chat on a box.
func (s Server) liveSessionKeys() map[string]bool {
	keys := map[string]bool{}
	maps.Copy(keys, s.ActiveSessions.ActiveKeys())
	if s.Front != nil {
		maps.Copy(keys, s.Front.Running())
	}
	return keys
}

func (s Server) poolBoard(ctx context.Context, boardModel, machineID string) poolBoard {
	now := time.Now()
	board := poolBoard{GeneratedAt: now}

	// The page shows what is known, of this machine's accounts and of the boxes', and has it
	// read anew behind the answer: an open page asks again in five seconds. Only what nobody
	// has read yet is waited for.
	var localStatuses []AccountUsageStatus
	var ago time.Duration // since the accounts here were read
	if s.AccountRef != nil {
		var known bool
		if localStatuses, known = s.AccountRef.UsageStatusSnapshot(); known {
			ago, _ = s.readBehind(usageStatusCacheTTL)
		} else {
			localStatuses, _ = s.readUsage(ctx, s.AccountRef.UsageStatusesAvailable)
		}
		localStatuses = s.withHeldResets(s.withNormalizedUsage(s.withRequestTimeExhaustionWindows(localStatuses)))
	}
	localAccounts := s.accountListContext(ctx)
	// TWO schedulers, on purpose, and the split is the point.
	//
	// Rows describe the ACCOUNT: its weekly window, its 5h window, its state.
	// Those are account-level facts and must be read from the unscoped
	// scheduler -- rendering them through a model-scoped one reports every
	// account as state=unknown with a zeroed week, because a model sub-score
	// carries the model's quota and not the account's bookkeeping.
	//
	// Rank and reason answer "where would THIS request go", which is only
	// meaningful under the same scoping routing uses. That is rankScheduler,
	// and board.ScopedModel publishes which question it answered.
	localScheduler := s.poolScheduler("", machineID)
	rankScheduler := s.poolScheduler(boardModel, machineID)
	board.ScopedModel = boardModel

	board.Local = poolPanel{
		Name:      poolNameLocal,
		Label:     "127.0.0.1",
		Reachable: true,
		AsOf:      now.Add(-ago),
	}
	if s.Lifecycle != nil {
		status := s.Lifecycle.Status()
		if draining, ok := status["draining"].(bool); ok {
			board.Local.Draining = draining
		}
		if active, ok := status["active_proxy_requests"].(int64); ok {
			board.Local.ActiveProxyRequests = &active
		}
		if started, ok := status["started_at"].(string); ok {
			board.Local.StartedAt = started
		}
	}

	// The boxes, server-side and side by side. A failure keeps the previous
	// payload and its original timestamp rather than rendering an empty pool.
	peers := s.peers()
	board.Boxes = make([]poolPanel, len(peers))
	boxStatuses := make([][]AccountUsageStatus, len(peers))
	var reads sync.WaitGroup
	for i, box := range peers {
		reads.Go(func() {
			// What is known, and read anew behind the answer. Only one that nobody has read yet is waited for.
			usage := box.usageForDecision(time.Time{})
			if usage.At.IsZero() && usage.Err == "" {
				usage = box.usageForDecision(now.Add(peerViewReadWait))
			}
			at, _ := url.Parse(box.Address)
			panel := poolPanel{Name: box.name(), Label: at.Host, Reachable: usage.Reachable, AsOf: usage.At, Error: usage.Err}
			if len(usage.Body) > 0 && json.Unmarshal(usage.Body, &boxStatuses[i]) != nil {
				panel.Reachable, panel.Error = false, cmp.Or(panel.Error, "its accounts did not decode")
				boxStatuses[i] = nil
			}
			board.Boxes[i] = panel
		})
	}
	reads.Wait()

	liveCounts := s.activeSessionCountsByAccount()

	rows := map[string]*poolRow{}
	order := []string{}
	add := func(status AccountUsageStatus, pool string, scheduler selectacct.Scheduler, measurable bool) {
		key := string(status.Provider) + "\x00" + status.ID
		row, ok := rows[key]
		if !ok {
			row = &poolRow{
				Key:       key,
				Provider:  string(status.Provider),
				ID:        status.ID,
				Label:     status.Label,
				Email:     status.Email,
				AuthMode:  string(status.AuthMode),
				AuthValid: status.AuthValid,
				Live:      0,
				LiveKnown: false,
			}
			rows[key] = row
			order = append(order, key)
		}
		row.Pools = append(row.Pools, pool)
		if status.Active {
			row.ActiveOn = append(row.ActiveOn, pool)
		}
		// The two daemons read the SAME upstream meter for a shared account, so
		// the numbers agree to the second and there is nothing to merge. The
		// local reading is preferred purely because it is the one this process
		// measured; the peer's fills in for accounts local does not hold.
		if pool == poolNameLocal || !row.Measured {
			applyPoolReadings(row, status, scheduler, measurable, now)
			noteUnstartedRow(row, status, pool)
		}
		if pool == poolNameLocal {
			row.LiveKnown = true
			row.Live = liveCounts[status.ID]
		}
	}

	for _, status := range localStatuses {
		add(status, poolNameLocal, localScheduler, true)
	}
	// Every account this daemon has LOADED gets a row, whether or not a usage
	// status exists for it. An account with no status is not an account with no
	// capacity -- it is one nobody measured, and dropping it off the board is
	// the same error as painting it healthy, just quieter: the operator sees a
	// pool that looks smaller than it is and never learns which account went
	// unread. It renders unknown, and decidePinnable refuses it as a target.
	for _, account := range localAccounts {
		key := string(account.Provider) + "\x00" + account.ID
		if _, seen := rows[key]; seen {
			continue
		}
		add(AccountUsageStatus{
			AccountStatus: AccountStatus{
				ID:       account.ID,
				Provider: account.Provider,
				Label:    account.Label,
				AuthMode: account.AuthMode,
				Email:    account.Email,
				Source:   account.Source,
			},
		}, poolNameLocal, localScheduler, true)
	}
	for i, statuses := range boxStatuses {
		// A box publishes windows and a normalized block, but not its internal
		// marks, so its scores are rebuilt from the windows it did publish -- with
		// the same scoreFromUsageWindows the local daemon uses on its own fetch.
		// Both sides then answer to the identical exported scheduler predicates.
		scheduler := schedulerFromStatuses(statuses)
		for _, status := range statuses {
			add(status, board.Boxes[i].Name, scheduler, true)
		}
	}

	// Ordering column, from the router's own comparator.
	explained := s.poolExplanations(localAccounts, rankScheduler)

	board.Sessions = s.poolSessions(localAccounts, rows)
	panels := map[string]*poolPanel{"": &board.Local, poolNameLocal: &board.Local}
	for i := range board.Boxes {
		panels[board.Boxes[i].Name] = &board.Boxes[i]
	}
	for _, chat := range board.Sessions {
		if panel := panels[chat.On]; panel != nil {
			panel.Pins++
		}
		if chat.Orphaned {
			board.Rollup.OrphanedPins++
		} else if row := rows[chat.Provider+"\x00"+chat.AccountID]; row != nil {
			row.Pins++
		}
	}

	board.Rows = make([]poolRow, 0, len(order))
	for _, key := range order {
		row := rows[key]
		board.Rollup.Accounts++
		board.Rollup.Instances += len(row.Pools)
		for _, pool := range row.Pools {
			panels[pool].Total++
			if row.State == poolStateOK || row.State == poolStatePristine {
				panels[pool].Ready++
			}
		}
		if row.Shared = len(row.Pools) > 1; row.Shared {
			board.Rollup.Shared++
		}
		if hint, ok := explained[key]; ok {
			row.Rank = hint.rank
			row.Reason = hint.reason
		}
		decidePinnable(row)
		board.Rows = append(board.Rows, *row)
	}
	sort.SliceStable(board.Rows, func(i, j int) bool {
		if board.Rows[i].Provider != board.Rows[j].Provider {
			return board.Rows[i].Provider < board.Rows[j].Provider
		}
		if board.Rows[i].Rank != board.Rows[j].Rank {
			// Ranked rows first, in rank order; unranked (peer-only) after.
			if board.Rows[i].Rank == 0 || board.Rows[j].Rank == 0 {
				return board.Rows[i].Rank != 0
			}
			return board.Rows[i].Rank < board.Rows[j].Rank
		}
		return board.Rows[i].ID < board.Rows[j].ID
	})

	board.Spill = s.poolSpills(time.Now())
	return board
}

// applyPoolReadings fills the measured half of a row from one daemon's status.
func applyPoolReadings(row *poolRow, status AccountUsageStatus, scheduler selectacct.Scheduler, measurable bool, now time.Time) {
	row.PinOnly = scheduler.PinOnly(status.Provider, status.ID)
	row.Windows = projectWindows(status.Windows)
	row.BindingWindow = bindingWindowName(status.Windows)
	if reset := status.ComplimentaryReset; reset != nil && reset.Source == agentclaude.ResetProgram && reset.Available {
		row.FableResets = reset.RemainingByKind[string(agentclaude.ResetKindFable)]
	}
	row.Resets, row.ResetsPartial = poolResetsOf(status)
	row.ResetsFromClaim = status.ResetsFromClaim

	score, known := scheduler.LookupScore(status.Provider, status.ID)
	row.Measured = known && measurable
	row.Fresh = known && score.Fresh
	row.WeeklyOnly = score.WeeklyOnly
	row.WeeklyUnstarted = known && score.WeeklyUnstarted

	// The fuse's gauge is read off the raw windows: the score keeps only the
	// remaining half of a tumbling window's (length, remaining). Whether it is
	// lit is the score's fact, the one ranking reads, so the board and the
	// router cannot disagree on it (PATCHES §86).
	row.Fuse = readFuse(status.Windows, row.WeeklyUnstarted)

	if !row.Measured {
		row.State = poolStateUnknown
		row.StateNote = "no usage measurement; capacity is unknown, which is not the same as healthy"
		return
	}
	if !row.Fresh {
		row.State = poolStateUnknown
		row.StateNote = "score is a carried seed, not a live reading"
		return
	}

	headroom := score.Headroom
	row.Headroom = &headroom
	// The 5h column shows a 5h reading or nothing: with no short window,
	// ShortHeadroom is a stand-in (the week on a weekly-only account, 1 on a
	// Claude account with no 5h reading), not a meter.
	if score.ShortWindowSeconds > 0 {
		short := score.ShortHeadroom
		row.ShortLeft = &short
	}
	if score.ShortResetAfterSeconds > 0 {
		reset := score.ShortResetAfterSeconds
		row.ShortResetS = &reset
	}
	if score.ShortWindowSeconds > 0 {
		window := score.ShortWindowSeconds
		row.ShortWindowS = &window
	}
	if score.WeeklyHeadroom > 0 {
		weekly := score.WeeklyHeadroom
		row.WeeklyLeft = &weekly
	}
	if seconds, ok := score.SecondsToWeeklyReset(now); ok {
		roll := int64(seconds)
		row.WeeklyRollS = &roll
	}
	// A box's verdict comes with its row: it knows what runs there.
	verdict := newSessionVerdictForRow(scheduler, status.Provider, status, now)
	if status.Normalized != nil && status.Normalized.NewSession != nil {
		verdict = status.Normalized.NewSession
	}
	row.State, row.StateNote = classifyPoolState(score, *verdict)
}

// noteUnstartedRow says, on a row whose week has not started, that its daemon sent
// a turn of its own to start it (PATCHES §90.2).
func noteUnstartedRow(row *poolRow, status AccountUsageStatus, pool string) {
	if row.WeeklyUnstarted && status.Normalized != nil {
		row.SelfStart = status.Normalized.SelfStart
	}
	sent := row.SelfStart
	if row.State != poolStatePristine || sent == nil {
		return
	}
	who := "this daemon"
	if pool != poolNameLocal {
		who = "its daemon"
	}
	note := "weekly window not started; " + who + " sent one request to start its clock at " + sent.SentAt.UTC().Format("15:04 MST")
	if sent.Sends > 1 {
		note += " (" + strconv.Itoa(sent.Sends) + " sent in a row)"
	}
	row.StateNote = note + "; until a reading shows its clock running, the next new session goes here first"
}

// classifyPoolState is the one place a row's colour is decided, by the verdict that the
// router goes by. A pristine account and a freshly-rolled one both read 100% left, and only
// the first takes the next new session.
func classifyPoolState(score selectacct.Score, verdict selectacct.NewSessionVerdict) (string, string) {
	switch verdict.Reason {
	case selectacct.VerdictEligible:
		if score.WeeklyUnstarted {
			return poolStatePristine, "weekly window not started: the next new session goes here first, to start its clock"
		}
		return poolStateOK, "eligible for new sessions"
	case selectacct.VerdictExhausted:
		// WHICH window died: a 5h window refills by itself within hours, a week does
		// not. Headroom is the least of all windows, and ShortHeadroom stands for the
		// week on an account without a 5h window, so the shape comes first.
		if score.WeeklyOnly {
			return poolStateWeek, "weekly meter spent; nothing refills here until the roll"
		}
		if score.ShortHeadroom <= 0 && score.ShortWindowSeconds > 0 {
			return poolStateShort, "5h window at zero; it refills on its own within hours, but nothing routes here until it does"
		}
		return poolStateWeek, "weekly window at zero; the router will not route here and a pin would be dropped"
	case selectacct.VerdictPinOnly:
		return poolStateBurn, "takes pinned sessions only (pinned_only): no new session or failover is placed here, and a chat that asks for it by name is served"
	case selectacct.VerdictHoldout:
		return poolStateBurn, "down to the owner's weekly reserve, and its owner keeps that"
	case selectacct.VerdictAtCap:
		return poolStateBurn, fmt.Sprintf("its %d sessions are as many as it can pay for now; one more comes only while no other account has room", verdict.LiveSessions)
	case selectacct.VerdictShortFloor:
		return poolStateBurn, "below the absolute short-window floor; the next few requests happen now, and the reset is only a promise"
	case selectacct.VerdictBurnProjection:
		return poolStateBurn, burnNote(score)
	}
	return poolStateBurn, refusedWords(verdict.Reason, AccountUsageStatus{}, nil, time.Time{})
}

// burnNote spells out the projection, because "refused" without the arithmetic
// is indistinguishable from "broken".
func burnNote(score selectacct.Score) string {
	elapsed := float64(score.ShortWindowSeconds - score.ShortResetAfterSeconds)
	if floor := float64(score.ShortWindowSeconds) * 0.2; elapsed < floor {
		elapsed = floor
	}
	consumed := 1 - score.ShortHeadroom
	projected := (consumed / elapsed) * float64(score.ShortResetAfterSeconds)
	return "burn projection " + trimFloat(projected) + " against " + trimFloat(score.ShortHeadroom) +
		" left: something already in flight would run this window into the wall. Routing preference, not exhaustion -- a pin here still holds."
}

func trimFloat(value float64) string {
	return strings.TrimRight(strings.TrimRight(formatFloat(value), "0"), ".")
}

func formatFloat(value float64) string {
	body, err := json.Marshal(math.Round(value*100) / 100)
	if err != nil {
		return "0"
	}
	return string(body)
}

// poolWeeklyFuseMinSeconds is selectacct's longWindowMinSeconds: the shortest
// window the router treats as weekly (isWeeklyWindow), so the board and the
// router agree on what a weekly fuse is.
const poolWeeklyFuseMinSeconds = 6 * 24 * 60 * 60

// readFuse models the tumbling weekly window of the account.
//
// PRISTINE is unstarted: the score's WeeklyUnstarted for that pool, which
// selectacct reads off the window it binds on (ResetAfterSeconds >=
// LimitWindowSeconds, `>=` so a second of upstream clock skew does not flip a
// genuinely untouched account into RUNNING). The board takes the fact from
// the score rather than applying the rule a second time.
func readFuse(windows []accounts.UsageWindow, unstarted bool) *poolFuse {
	var best *accounts.UsageWindow
	for i := range windows {
		window := windows[i]
		if window.Feature != "" {
			continue
		}
		// Weekly windows only, by selectacct's isWeeklyWindow: at least six
		// days (upstream #379's long-window rule, which the router took
		// over the old "longer than 6h"). A mid-length cap (OpenRouter
		// "daily", Kimi "1d") is no weekly budget to the router, so the
		// board must not draw it as a weekly fuse either.
		if window.LimitWindowSeconds < poolWeeklyFuseMinSeconds {
			continue
		}
		// A usage-based seat's spend cap is long but it is not a fuse: its
		// 30 days are nominal (a 31-day month reads PRISTINE on the 1st
		// whatever was spent), and unspent cap is money not spent, never
		// budget forfeited at a roll (PATCHES.md §42).
		if accounts.IsSpendWindow(window) {
			continue
		}
		if best == nil || window.ResetAfterSeconds < best.ResetAfterSeconds {
			best = &windows[i]
		}
	}
	if best == nil || best.LimitWindowSeconds <= 0 {
		return nil
	}
	elapsedSeconds := best.LimitWindowSeconds - best.ResetAfterSeconds
	fuse := &poolFuse{
		State:         poolFuseRunning,
		ResetSeconds:  best.ResetAfterSeconds,
		WindowSeconds: best.LimitWindowSeconds,
		Spent:         clampFraction(best.UsedPercent / 100),
	}
	switch {
	case unstarted:
		fuse.State = poolFusePristine
	case elapsedSeconds > 0:
		fuse.Elapsed = clampFraction(float64(elapsedSeconds) / float64(best.LimitWindowSeconds))
	}
	if forfeit := fuse.Elapsed - fuse.Spent; forfeit > 0 {
		fuse.Forfeit = forfeit
	}
	return fuse
}

func clampFraction(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

func projectWindows(windows []accounts.UsageWindow) []poolWindow {
	if len(windows) == 0 {
		return nil
	}
	bindingIndex := -1
	worst := math.Inf(1)
	out := make([]poolWindow, 0, len(windows))
	for i, window := range windows {
		remaining := 1 - window.UsedPercent/100
		if remaining < worst {
			worst = remaining
			bindingIndex = i
		}
		out = append(out, poolWindow{
			Name:          window.Name,
			Feature:       window.Feature,
			UsedPercent:   window.UsedPercent,
			WindowSeconds: window.LimitWindowSeconds,
			ResetSeconds:  window.ResetAfterSeconds,
		})
	}
	if bindingIndex >= 0 {
		out[bindingIndex].Binding = true
	}
	return out
}

func bindingWindowName(windows []accounts.UsageWindow) string {
	name := ""
	worst := math.Inf(1)
	for _, window := range windows {
		remaining := 1 - window.UsedPercent/100
		if remaining < worst {
			worst = remaining
			name = window.Name
			if window.Feature != "" {
				name = window.Feature + "/" + window.Name
			}
		}
	}
	return name
}

// schedulerFromStatuses rebuilds a scheduler from published windows, for the
// peer. Fresh is carried from the peer's own normalized block rather than
// assumed: a peer that has just restarted publishes optimistic entries, and
// believing them would paint an unmeasured pool as fully healthy.
func schedulerFromStatuses(statuses []AccountUsageStatus) selectacct.Scheduler {
	scores := make([]selectacct.Score, 0, len(statuses))
	for _, status := range statuses {
		if len(status.Windows) == 0 {
			continue
		}
		score := scoreFromUsageWindows(status.Provider, status.ID, status.Windows)
		score.Fresh = status.Normalized != nil && status.Normalized.Fresh
		scores = append(scores, score)
	}
	return selectacct.NewScheduler(scores)
}

type poolExplanation struct {
	rank   int
	reason string
}

// poolExplanations ranks the local pool per provider using Scheduler.Explain,
// which shares its comparator with Pick. Ranks are 1-based so the zero value
// means "not ranked" (a peer-only row).
func (s Server) poolExplanations(localAccounts []accounts.Account, scheduler selectacct.Scheduler) map[string]poolExplanation {
	out := map[string]poolExplanation{}
	byProvider := map[accounts.Provider][]accounts.Account{}
	for _, account := range oauthAccounts(localAccounts) {
		byProvider[account.Provider] = append(byProvider[account.Provider], account)
	}
	for provider, candidates := range byProvider {
		explained, err := scheduler.Explain(candidates)
		if err != nil {
			continue
		}
		for i, entry := range explained {
			out[string(provider)+"\x00"+entry.Account.ID] = poolExplanation{
				rank:   i + 1,
				reason: entry.Reason,
			}
		}
	}
	return out
}

func (s Server) poolSpills(now time.Time) (out []poolSpill) {
	if len(s.peers()) == 0 {
		return nil
	}
	entries, _ := s.poolBudgets(now, time.Time{}, true)
	for _, best := range entries { // sorted by provider, those that take no chat last
		if best.TakesChats && !slices.ContainsFunc(out, func(known poolSpill) bool { return known.Provider == best.Provider }) {
			out = append(out, poolSpill{best.Provider, best.Pool != poolNameLocal, best.Pool, best.ID, best.Pool + "/" + best.ID + ": " + best.Why})
		}
	}
	return out
}

// poolSessions is each chat that this daemon has a record of, those with a turn
// under way first. A record that names no account (a wait's, a main model's) is
// no place, unless a box has the chat.
func (s Server) poolSessions(localAccounts []accounts.Account, rows map[string]*poolRow) (out []poolSession) {
	if s.Sessions == nil {
		return nil
	}
	live := s.liveSessionKeys()
	for _, assignment := range s.Sessions.All() {
		at := s.placeOf(assignment)
		if at.Account == "" {
			continue
		}
		_, held := findAccount(localAccounts, at.Account)
		entry := poolSession{
			AgentType: assignment.AgentType,
			SessionID: assignment.SessionID,
			Provider:  string(providerForStoredSession(assignment.AgentType)),
			AccountID: at.Account,
			On:        at.On,
			Live:      live[session.ScopedSessionKey(assignment.AgentType, assignment.SessionID)],
			Orphaned:  at.On == "" && !held,
		}
		if !assignment.UpdatedAt.IsZero() {
			entry.UpdatedAt = assignment.UpdatedAt.UTC().Format(time.RFC3339)
		}
		if row, ok := rows[entry.Provider+"\x00"+at.Account]; ok && !entry.Orphaned {
			entry.AccountLabel, entry.State = row.Label, row.State
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Live != out[j].Live {
			return out[i].Live
		}
		if out[i].Orphaned != out[j].Orphaned {
			return out[i].Orphaned
		}
		if out[i].AgentType != out[j].AgentType {
			return out[i].AgentType < out[j].AgentType
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// decidePinnable is the single gate the switch palette reads, so the refusal
// and its explanation cannot drift apart from each other.
func decidePinnable(row *poolRow) {
	switch {
	case !slices.Contains(row.Pools, poolNameLocal):
		row.PinRefusal = "lives on a box. A chat gets there by itself, when this machine places it, and not by a pin."
	case row.PinOnly:
		row.PinRefusal = "takes only chats that ask for it by name (pinned_only). One that is moved there leaves it again at its next turn."
	case !row.Measured || !row.Fresh:
		row.PinRefusal = "unmeasured. Pinning to an account whose capacity nobody has read is a guess, and absence of a measurement is not evidence of headroom."
	case row.State == poolStateWeek || row.State == poolStateShort:
		row.PinRefusal = "exhausted. The sticky-reuse path drops a pin to an exhausted account and selection then overwrites the row with its own pick, so the switch would silently not happen."
	default:
		row.Pinnable = true
	}
}

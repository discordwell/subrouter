package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/ledger"
)

const (
	// AccountLedgerPath is this daemon's ledger, and with ?boxes=1 that of each of its boxes too.
	AccountLedgerPath = "/_subrouter/account-ledger"

	ledgerWeeks = 12
	ledgerEvery = time.Hour
	weekSeconds = int64(codexWeekSeconds)
	daySeconds  = int64(24 * 3600)
	ledgerFlap  = ledger.Flap * int64(time.Second/time.Microsecond)
	// budgetSameRoll and budgetSameUsed are how far two readings of one week may lie apart: the page rounds, and moves a
	// roll by some minutes.
	budgetSameRoll = int64(2 * 3600)
	budgetSameUsed = 0.03
	// A claim is written down when it is sent. The reading before it may be some minutes older, and the reading that shows
	// it some minutes late.
	claimBefore, claimAfter = int64(10 * 60), int64(30 * 60)
)

// AccountLedger writes the ledger (internal/ledger) from the meters' history and the token counts.
type AccountLedger struct {
	path    string
	refs    *AccountRef
	tokens  *TokenUsageRecorder
	history *UsageHistory
	mu      sync.Mutex
}

// NewAccountLedger keeps the ledger at path for the accounts of refs. The history has to be attached to refs already.
func NewAccountLedger(path string, refs *AccountRef, tokens *TokenUsageRecorder) *AccountLedger {
	return &AccountLedger{path: path, refs: refs, tokens: tokens, history: refs.history()}
}

// Run writes what has ended since, once an hour until ctx ends. The first look is some minutes after the start, when the
// accounts have been read.
func (l *AccountLedger) Run(ctx context.Context) {
	for wait := 5 * time.Minute; ; wait = ledgerEvery {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			if err := l.Write(); err != nil {
				slog.Warn("the ledger of the accounts could not be written; the records it is made from are kept for some weeks, and it is tried again in an hour",
					"path", l.path, "error", fsutil.WithoutPath(err))
			}
		}
	}
}

// Write adds what has ended since the last line. What the file has already is not written again, so it may be stopped at
// any time and run by two workers at once.
func (l *AccountLedger) Write() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ended, _, err := l.read()
	if err == nil {
		_, err = fsutil.AppendLines(l.path, ended)
	}
	return err
}

// read is what the file has, what is final and not in it yet, and what still runs or may yet turn out otherwise.
func (l *AccountLedger) read() (book *ledger.Book, ended, open []ledger.Line, err error) {
	if book, err = ledger.Read(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, err
	}
	now := l.history.clock()
	counted := now.Add(-tokenUsageRetention)
	rows, err := l.tokens.Rows(counted)
	if err != nil {
		return nil, nil, nil, err
	}
	turns := turnsOf(rows)
	plans := map[ledger.Of]string{}
	statuses, _ := l.refs.UsageStatusSnapshot()
	for _, status := range statuses {
		plans[ledger.Of{Provider: string(accountProviderOrCodex(accounts.Account{Provider: status.Provider})), Account: status.ID}] = status.PlanType
	}
	for of, week := range l.history.weeks() {
		_, held := plans[of]
		final := true
		for _, budget := range weekBudgets(week.points, week.claims, book.Until[of], now.Unix(), !held && len(plans) > 0) {
			line := ledger.Line{Provider: of.Provider, Account: of.Account, Budget: &budget}
			if budget.Given > 0 {
				budget.Plan = plans[of]
				if budget.From >= counted.Unix() { // else its first turns are forgotten
					budget.Did = turns.between(of, budget.From, budget.To)
				}
			}
			// Until its roll has passed the page may go back to a budget.
			if final = final && budget.End != ledger.Open && now.Unix() >= max(budget.To, budget.Roll)+ledger.Flap; !final {
				open = append(open, line)
			} else if book.Take(line) {
				ended = append(ended, line)
			}
		}
	}
	for _, line := range turns.days(now) {
		if book.Take(line) {
			ended = append(ended, line)
		}
	}
	return book, ended, open, nil
}

type accountWeek struct {
	points []usageMeterReading
	claims []usageClaim
}

// weeks is each account's weekly meter as the history has it, with the claims that landed.
func (h *UsageHistory) weeks() map[ledger.Of]accountWeek {
	out := map[ledger.Of]accountWeek{}
	if h == nil {
		return out
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, series := range h.series {
		if key.meter != usageMeterWeek || len(series.points) == 0 {
			continue
		}
		week := accountWeek{points: slices.Clone(series.points)}
		if last := week.points[len(week.points)-1]; series.latest.At > last.At {
			week.points = append(week.points, series.latest)
		}
		for _, claim := range slices.Concat(h.claims, h.pending) {
			if claim.Provider == key.provider && claim.Account == key.account && !claim.Failed {
				week.claims = append(week.claims, claim)
			}
		}
		out[ledger.Of{Provider: key.provider, Account: key.account}] = week
	}
	return out
}

// weekPiece is a budget, or a time without one, while weekBudgets reads it. Its times are in Unix microseconds.
type weekPiece struct {
	idle bool
	// unread is that nothing was read before it.
	unread        bool
	from, to      int64
	roll          int64
	level, refund float64
}

func (w *weekPiece) holds(first usageMeterReading, idle bool) bool {
	if w.idle || idle {
		return w.idle && idle
	}
	sameRoll := w.roll == 0 || first.Roll == 0 || absInt64(first.Roll-w.roll) <= budgetSameRoll
	return sameRoll && first.Used >= w.level-budgetSameUsed
}

func (w *weekPiece) take(run []usageMeterReading) {
	for _, reading := range run {
		w.to, w.level = reading.At, max(w.level, reading.Used)
		if reading.Roll != 0 {
			w.roll = reading.Roll
		}
	}
}

// weekBudgets reads one account's weekly meter as the budgets that it was given, oldest first, from the end of the last one
// that is written (until, 0 for none). gone says that the account is no longer on this daemon.
func weekBudgets(points []usageMeterReading, claims []usageClaim, until, now int64, gone bool) []ledger.Budget {
	claimed := func(fable bool, after, before int64) bool {
		return slices.ContainsFunc(claims, func(claim usageClaim) bool {
			at := claim.At / 1e6
			return (claim.Kind == string(accounts.ResetKindClaudeFable)) == fable && at >= after/1e6-claimBefore && at <= before/1e6+claimAfter
		})
	}
	var pieces []weekPiece
	for _, segment := range usageSegments(points) {
		for len(segment) > 0 {
			// Not begun: its clock starts with the account's first turn, and nothing is used.
			unbegun := func(r usageMeterReading) bool { return r.Unstarted && r.Used == 0 }
			idle, n := unbegun(segment[0]), 1
			for n < len(segment) && unbegun(segment[n]) == idle {
				n++
			}
			run := segment[:n]
			segment = segment[n:]
			// A budget is known by its roll. After a reset the page may give the old week and the new one in turns for some
			// minutes, and in December 2026 it went back to a week that it had left for hours and for days.
			at := len(pieces) - 1
			for at >= 0 && !pieces[at].holds(run[0], idle) {
				at--
			}
			if at >= 0 && (at == len(pieces)-1 || !idle || run[0].At-pieces[at].to <= ledgerFlap) {
				pieces[at].take(run)
				if at+1 < len(pieces) && run[n-1].At-pieces[len(pieces)-1].to > ledgerFlap { // it stays there, so what came between was no budget
					pieces = pieces[:at+1]
				}
				continue
			}
			if last := len(pieces) - 1; last >= 0 && !idle && !pieces[last].idle && absInt64(run[0].Roll-pieces[last].roll) <= budgetSameRoll && claimed(true, pieces[last].to, run[0].At) {
				// A reset of the Fable limit gives part of the same week back.
				pieces[last].refund += pieces[last].level - run[0].Used
				pieces[last].level = run[0].Used
				pieces[last].take(run)
				continue
			}
			piece := weekPiece{idle: idle, unread: len(pieces) == 0, from: run[0].At}
			piece.take(run)
			pieces = append(pieces, piece)
		}
	}
	var out []ledger.Budget
	for i, piece := range pieces {
		budget := ledger.Budget{From: piece.from / 1e6, To: piece.to / 1e6, Given: 1 + piece.refund, Used: piece.refund + piece.level, Roll: piece.roll, End: ledger.Open}
		// A week whose first hours nobody read was partly used before.
		budget.First = piece.unread && budget.From > piece.roll-weekSeconds+budgetSameRoll
		if i+1 < len(pieces) {
			next := &pieces[i+1]
			next.from = max(next.from, piece.to) // the minutes in which both were read belong to the old one
			switch budget.To = next.from / 1e6; {
			case piece.roll > 0 && budget.To >= piece.roll-claimBefore:
				budget.End, budget.To = ledger.Rolled, min(budget.To, piece.roll)
				if next.unread = next.from/1e6-budget.To > weekSeconds; !next.unread { // the next began as this one rolled, whenever it was read
					next.from = budget.To * 1e6
				}
			case claimed(false, piece.to, next.from):
				budget.End = ledger.Own
			default:
				budget.End = ledger.Surprise
			}
		} else if gone && now > piece.roll {
			budget.End = ledger.Unseen
		} else if !piece.idle && piece.roll > 0 && now > piece.roll { // nobody could read it since, and it rolled all the same
			budget.End, budget.To = ledger.Rolled, piece.roll
		}
		if !piece.idle {
			if budget.To > until && budget.From >= until-ledger.Flap {
				out = append(out, budget)
			}
			continue
		}
		for from := max(budget.From, until); from < budget.To; from += weekSeconds {
			idle := ledger.Budget{From: from, To: min(from+weekSeconds, budget.To), End: ledger.Idle}
			if budget.End == ledger.Open && idle.To-from < weekSeconds {
				idle.End = ledger.Open
			}
			out = append(out, idle)
		}
	}
	return out
}

// accountTurns is the token counts of each account, oldest hour first.
type accountTurns map[ledger.Of][]hourTurns

type hourTurns struct {
	hour   int64
	model  string
	turns  int64
	tokens ledger.Tokens
}

func turnsOf(rows []TokenUsageRow) accountTurns {
	out := accountTurns{}
	for _, row := range rows {
		key, counts, ok := tokenUsageKeyForRow(row)
		if !ok || key.Provider != string(accounts.ProviderClaude) && key.Provider != string(accounts.ProviderCodex) || key.AccountID == tokenUsageFallbackAccount {
			continue
		}
		tokens := tokenomicsTokensOf(counts).ledger()
		tokens.Expired = counts.CacheRebuildWriteTokens["expired"]
		for _, cause := range tokenUsageRebuildCauses {
			if cause.whose == tokenUsageBySubrouter {
				tokens.Switched += counts.CacheRebuildWriteTokens[cause.name]
			}
		}
		if key.Provider == string(accounts.ProviderCodex) { // it names no cache writes, so its switches are counted by themselves
			tokens.Switched = counts.AccountSwitchInputTokens
		}
		if written := counts.CacheWriteInputTokens; written > 0 {
			short := float64(counts.CacheWrite5mInputTokens) / float64(written)
			tokens.SwitchedShort, tokens.ExpiredShort = ledger.Part(tokens.Switched, short), ledger.Part(tokens.Expired, short)
		}
		of := ledger.Of{Provider: key.Provider, Account: key.AccountID}
		out[of] = append(out[of], hourTurns{key.Hour, key.Model, counts.Requests, tokens})
	}
	return out
}

// between is what an account did from one time to another, by model.
func (t accountTurns) between(of ledger.Of, from, to int64) map[string]ledger.Tokens {
	var did map[string]ledger.Tokens
	for _, at := range t[of] {
		if share := float64(min(at.hour+3600, to)-max(at.hour, from)) / 3600; share > 0 {
			if did == nil {
				did = map[string]ledger.Tokens{}
			}
			sum := did[at.model]
			sum.Add(at.tokens.Part(share))
			did[at.model] = sum
		}
	}
	return did
}

// days is a line for each account, model and whole day (UTC). A day is whole when the counts reach back to its first hour
// and its last one is over for some time.
func (t accountTurns) days(now time.Time) []ledger.Line {
	var out []ledger.Line
	for of, hours := range t {
		sums := map[[2]string]*ledger.Day{}
		for _, at := range hours {
			day := at.hour - at.hour%daySeconds
			if day < now.Add(-tokenUsageRetention).Unix() || day+daySeconds > now.Unix()-ledger.DayWait {
				continue
			}
			key := [2]string{time.Unix(day, 0).UTC().Format(time.DateOnly), at.model}
			if sums[key] == nil {
				sums[key] = &ledger.Day{Date: key[0], Model: key[1]}
				out = append(out, ledger.Line{Provider: of.Provider, Account: of.Account, Day: sums[key]})
			}
			sums[key].Turns += at.turns
			sums[key].Add(at.tokens)
		}
	}
	return out
}

// handleAccountLedger serves what the ledger has of the last weeks (?weeks=, 12), and what has not ended or is not written
// yet. A person on this machine asks with ?boxes=1 and gets each box's too, over the link that the daemon keeps to it.
func (s Server) handleAccountLedger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Ledger == nil {
		http.Error(w, "this daemon keeps no ledger of its accounts", http.StatusNotFound)
		return
	}
	weeks := ledgerWeeks
	if asked, err := strconv.Atoi(r.URL.Query().Get("weeks")); err == nil && asked > 0 {
		weeks = asked
	}
	page, err := s.Ledger.page(weeks)
	if err != nil {
		slog.Warn("the ledger of the accounts could not be read", "error", fsutil.WithoutPath(err))
		http.Error(w, "the ledger could not be read", http.StatusInternalServerError)
		return
	}
	if parseBoolParam(r, "boxes") && s.loopbackPeer(r) {
		peers := s.peers()
		page.Boxes = make([]ledger.Page, len(peers))
		var wg sync.WaitGroup
		for i, p := range peers {
			wg.Go(func() {
				box := &page.Boxes[i]
				ctx, cancel := context.WithTimeout(r.Context(), 2*remotePoolAdminTimeout)
				defer cancel()
				body, err := p.adminFetch(ctx, AccountLedgerPath+"?weeks="+strconv.Itoa(weeks))
				if err == nil {
					err = json.Unmarshal(body, box)
				}
				if err != nil {
					*box = ledger.Page{Unread: peerViewError(err.Error())}
				}
				box.Box = p.name()
			})
		}
		wg.Wait()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeLargeJSON(w, r, page)
}

// page is the lines of the last weeks, each of seven whole days, with the names of the accounts that are here now.
func (l *AccountLedger) page(weeks int) (ledger.Page, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	book, _, open, err := l.read()
	if err != nil {
		return ledger.Page{}, err
	}
	page := ledger.PageOf(append(book.Lines, open...), weeks, l.history.clock())
	statuses, _ := l.refs.UsageStatusSnapshot()
	for _, status := range statuses {
		if provider := usageHistoryProvider(accounts.Account{ID: status.ID, Provider: status.Provider}); provider != "" {
			page.Names = append(page.Names, ledger.Name{Of: ledger.Of{Provider: provider, Account: status.ID}, Label: status.Label, Plan: status.PlanType})
		}
	}
	return page, nil
}

package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/ledger"
	"github.com/discordwell/subrouter/internal/tokencount"
)

// ledgerWorld is a daemon's folder of records, with one account.
type ledgerWorld struct {
	t       *testing.T
	folder  string
	zero    time.Time
	of      ledger.Of
	gone    bool
	history []usageHistoryLine
	turns   []TokenUsageRow
}

func newLedgerWorld(t *testing.T, provider accounts.Provider) *ledgerWorld {
	return &ledgerWorld{t: t, folder: t.TempDir(), zero: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		of: ledger.Of{Provider: string(provider), Account: "alpha@example.com"}}
}

// hours is the time so many hours after the world's beginning.
func (w *ledgerWorld) hours(at float64) time.Time {
	return w.zero.Add(time.Duration(at * float64(time.Hour)))
}

// read is readings of the week every half hour from one hour to another, its use rising from one share to another, in a
// week that rolls at the hour roll. A roll before from is a week that has not begun.
func (w *ledgerWorld) read(from, to, used, until, roll float64) {
	for at := from; at < to; at += 0.5 {
		reading := usageMeterReading{Meter: usageMeterWeek, At: w.hours(at).UnixMicro(), Used: used + (until-used)*(at-from)/(to-from), Roll: w.hours(roll).Unix()}
		if roll < from {
			reading.Unstarted, reading.Roll = true, w.hours(at+168).Unix()
		}
		w.history = append(w.history, usageHistoryLine{Provider: w.of.Provider, Account: w.of.Account, usageMeterReading: reading})
	}
}

func (w *ledgerWorld) claim(at float64, kind accounts.ResetKind) {
	w.history = append(w.history, usageHistoryLine{Claim: &usageClaim{At: w.hours(at).UnixMicro(), Provider: w.of.Provider, Account: w.of.Account, Kind: string(kind)}})
}

// work is turns with a million tokens of new input in an hour.
func (w *ledgerWorld) work(hour, millions int) {
	w.turns = append(w.turns, TokenUsageRow{Hour: w.hours(float64(hour)).Format(time.RFC3339), Provider: w.of.Provider, AccountID: w.of.Account,
		Model: "gpt-6.3-astra", Client: "laptop", Requests: 1, Usage: tokencount.Usage{InputTokens: int64(millions) * 1e6}})
}

// daemon starts a daemon on the folder at an hour, on what was read and done by then.
func (w *ledgerWorld) daemon(now float64) Server {
	w.t.Helper()
	clock := func() time.Time { return w.hours(now) }
	var history []usageHistoryLine
	for _, line := range w.history {
		if line.at() <= clock().UnixMicro() {
			history = append(history, line)
		}
	}
	var turns []TokenUsageRow
	for _, row := range w.turns {
		if row.Hour <= clock().Format(time.RFC3339) {
			turns = append(turns, row)
		}
	}
	for name, body := range map[string][]byte{UsageHistoryFile: fsutil.Lines(history), "token-usage.jsonl": fsutil.Lines(turns)} {
		if err := os.WriteFile(filepath.Join(w.folder, name), body, 0o600); err != nil {
			w.t.Fatal(err)
		}
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	refs := &AccountRef{}
	refs.SetUsageHistory(newUsageHistory(filepath.Join(w.folder, UsageHistoryFile), quiet, withUsageHistoryClock(clock)))
	row := AccountUsageStatus{PlanType: "plus"}
	row.ID, row.Provider = w.of.Account, accounts.Provider(w.of.Provider)
	if w.gone {
		row.ID = "another@example.com"
	}
	refs.usageStatusCache = []AccountUsageStatus{row}
	tokens := NewTokenUsageRecorder(filepath.Join(w.folder, "token-usage.jsonl"), nil, WithTokenUsageClock(clock))
	return Server{AccountRef: refs, TokenUsage: tokens, Ledger: NewAccountLedger(filepath.Join(w.folder, ledger.File), refs, tokens), Logger: quiet}
}

// ask is the daemon's page, its budgets as words and its days as hours of work.
func (w *ledgerWorld) ask(server Server) (budgets []string, worked int64) {
	w.t.Helper()
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+AccountLedgerPath, nil)
	request.RemoteAddr = "127.0.0.1:1234"
	answer := httptest.NewRecorder()
	server.Handler().ServeHTTP(answer, request)
	var page ledger.Page
	if err := json.Unmarshal(answer.Body.Bytes(), &page); err != nil {
		w.t.Fatalf("%d %s: %v", answer.Code, answer.Body, err)
	}
	for _, line := range page.Lines {
		if line.Day != nil {
			worked += line.New / 1e6
			continue
		}
		words := fmt.Sprintf("%.0f-%.0f %s", time.Unix(line.From, 0).Sub(w.zero).Hours(), time.Unix(line.To, 0).Sub(w.zero).Hours(), line.End)
		if line.Given > 0 {
			words += fmt.Sprintf(" %.1f of %.1f", line.Used, line.Given)
		}
		if line.First {
			words += " first"
		}
		if did := line.Did["gpt-6.3-astra"].New; did > 0 {
			words += fmt.Sprintf(" did %d", did/1e6)
		}
		budgets = append(budgets, words)
	}
	return budgets, worked
}

// What `sr stats` rests on (the owner, 2026-12-27: "how much did I drop? How much went expired? ... effectively how much of it
// was resets versus just account usage?"): each way in which a budget can end, from the readings on disk to the page.
func TestEachBudgetIsCountedByWhatEndedIt(t *testing.T) {
	const codex, claude = accounts.ProviderCodex, accounts.ProviderClaude
	for _, test := range []struct {
		name     string
		provider accounts.Provider
		now      float64
		lived    func(w *ledgerWorld)
		want     string
	}{
		{"the week rolls", codex, 400, func(w *ledgerWorld) {
			w.read(0, 168, 0, 0.4, 168)
			w.read(168, 400, 0, 0.6, 336+168)
		}, "0-168 rolled 0.4 of 1.0; 168-400 open 0.6 of 1.0"},
		{"the provider resets it", codex, 300, func(w *ledgerWorld) {
			w.read(0, 100, 0, 0.3, 168)
			w.read(100, 268, 0, 0.5, 268)
			w.read(268, 300, 0, 0, 436)
		}, "0-100 surprise 0.3 of 1.0; 100-268 rolled 0.5 of 1.0; 268-300 open 0.0 of 1.0"},
		{"an hour in which a reset came is a part of both weeks", codex, 300, func(w *ledgerWorld) {
			w.read(0, 100.5, 0, 0.3, 168)
			w.read(100.5, 268.5, 0, 0.5, 268.5)
			w.read(268.5, 300, 0, 0, 436.5)
			w.work(100, 4)
		}, "0-100 surprise 0.3 of 1.0 did 2; 100-268 rolled 0.5 of 1.0 did 2; 268-300 open 0.0 of 1.0"},
		{"a week that has begun and stands at 0% counts", codex, 300, func(w *ledgerWorld) {
			w.read(0, 50, 0, 0, 168)
			w.read(50, 51, 0, 0, -1)
			w.read(51, 219, 0, 0, 219)
			w.read(219, 300, 0, 0, 387)
		}, "0-50 surprise 0.0 of 1.0; 50-51 idle; 51-219 rolled 0.0 of 1.0; 219-300 open 0.0 of 1.0"},
		{"the person uses a saved reset", codex, 200, func(w *ledgerWorld) {
			w.read(0, 100, 0, 1, 168)
			w.claim(99.9, accounts.ResetKindCodexRateLimits)
			w.read(100, 200, 0, 0.2, 268)
		}, "0-100 own 1.0 of 1.0; 100-200 open 0.2 of 1.0"},
		{"a saved reset leaves Claude's week where it is", claude, 200, func(w *ledgerWorld) {
			w.read(0, 100, 0, 1, 168)
			w.claim(99.9, accounts.ResetKindClaudeWeek)
			w.read(100, 168, 0, 0.8, 168)
			w.read(168, 200, 0, 0.1, 336)
		}, "0-100 own 1.0 of 1.0; 100-168 rolled 0.8 of 1.0; 168-200 open 0.1 of 1.0"},
		{"a Fable reset gives a part back within the week", claude, 200, func(w *ledgerWorld) {
			w.read(0, 100, 0, 0.9, 168)
			w.claim(99.9, accounts.ResetKindClaudeFable)
			w.read(100, 168, 0.4, 1, 168)
			w.read(168, 200, 0, 0.1, 336)
		}, "0-168 rolled 1.5 of 1.5; 168-200 open 0.1 of 1.0"},
		{"no week has begun for ten days", codex, 300, func(w *ledgerWorld) {
			w.read(0, 240, 0, 0, -1)
			w.read(240, 300, 0, 0.1, 408)
		}, "0-168 idle; 168-240 idle; 240-300 open 0.1 of 1.0"},
		{"the page gives the old week and the new one in turns", codex, 300, func(w *ledgerWorld) {
			w.read(0, 100, 0, 0.5, 168)
			for at := 100.0; at < 101; at += 0.2 {
				w.read(at, at+0.1, 0, 0, 268)
				w.read(at+0.1, at+0.2, 0.5, 0.5, 168)
			}
			w.read(101, 268, 0, 0.7, 268)
			w.read(268, 300, 0, 0, 436)
		}, "0-101 surprise 0.5 of 1.0; 101-268 rolled 0.7 of 1.0; 268-300 open 0.0 of 1.0"},
		{"the page goes back to the old week for two days", codex, 300, func(w *ledgerWorld) {
			w.read(0, 60, 0, 0.1, 168)
			w.read(60, 80, 0, 0, 228)
			w.read(80, 130, 0.2, 0.4, 168)
			w.read(130, 228, 0, 0.5, 228)
			w.read(228, 300, 0, 0, 396)
		}, "0-130 surprise 0.4 of 1.0; 130-228 rolled 0.5 of 1.0; 228-300 open 0.0 of 1.0"},
		{"nobody reads the account as its week rolls", codex, 240, func(w *ledgerWorld) {
			w.read(0, 150, 0, 0.4, 168)
			w.read(200, 240, 0.1, 0.2, 336)
		}, "0-168 rolled 0.4 of 1.0; 168-240 open 0.2 of 1.0"},
		{"nobody can read the account any more", codex, 300, func(w *ledgerWorld) {
			w.read(0, 100, 0, 0.4, 168)
		}, "0-168 rolled 0.4 of 1.0"},
		{"the records begin in the middle of a week", codex, 200, func(w *ledgerWorld) {
			w.read(0, 90, 0.5, 0.7, 90)
			w.read(90, 200, 0, 0.1, 258)
		}, "0-90 rolled 0.7 of 1.0 first; 90-200 open 0.1 of 1.0"},
		{"the account goes to another machine", codex, 400, func(w *ledgerWorld) {
			w.read(0, 90, 0, 0.7, 168)
			w.gone = true
		}, "0-90 unseen 0.7 of 1.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			world := newLedgerWorld(t, test.provider)
			test.lived(world)
			if budgets, _ := world.ask(world.daemon(test.now)); strings.Join(budgets, "; ") != test.want {
				t.Errorf("the page has\n%s, want\n%s", strings.Join(budgets, "; "), test.want)
			}
		})
	}
}

// writtenBefore is a week and a day as the build of 2026-12-29 wrote them. The ledger is kept for ever, so each later build reads
// these names, or `sr stats` begins anew.
const writtenBefore = `{"p":"codex","a":"alpha@example.com","from":1795478400,"to":1796083200,"given":1,"used":0.5,"end":"rolled","roll":1796083200,"did":{"gpt-6.3-astra":{"i":14000000}}}
{"p":"codex","a":"alpha@example.com","d":"2026-11-30","m":"gpt-6.3-astra","n":2,"i":2000000}
`

// Behaviours of the ledger's file: it outlives the records that it is made from, and holds each thing once, whenever the
// daemon stops, and with two workers at it.
func TestTheLedgerKeepsWhatTheRecordsForgetAndHoldsItOnce(t *testing.T) {
	world := newLedgerWorld(t, accounts.ProviderCodex)
	for week := 0.0; week < 10; week++ {
		world.read(week*168, week*168+168, 0, 0.5, week*168+168)
	}
	for hour := 6; hour < 1680; hour += 12 { // twice a day, so a day that is written at noon lacks the half
		world.work(hour, 1)
	}
	written := func() string {
		body, err := os.ReadFile(filepath.Join(world.folder, ledger.File))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(body)
	}
	// A new worker every 31 hours, beside the one that it replaces.
	old := world.daemon(1)
	for now := 10.0; now < 1680; now += 31 {
		next := world.daemon(now)
		for _, worker := range []Server{old, next, next} {
			if err := worker.Ledger.Write(); err != nil {
				t.Fatal(err)
			}
		}
		old = next
	}
	lines := strings.Split(strings.TrimSpace(written()), "\n")
	sorted := slices.Sorted(slices.Values(lines))
	if len(slices.Compact(sorted)) != len(lines) {
		t.Errorf("the ledger holds something twice:\n%s", strings.Join(sorted, "\n"))
	}
	// Two workers that looked at the same moment write the same lines, and one may die in the middle of its own.
	if err := os.WriteFile(filepath.Join(world.folder, ledger.File), []byte(writtenBefore+strings.Repeat(written(), 2)+`{"p":"codex","a":"al`), 0o600); err != nil {
		t.Fatal(err)
	}
	budgets, worked := world.ask(world.daemon(1675))
	want := []string{"-168-0 rolled 0.5 of 1.0 did 14"}
	for week := range 9 {
		want = append(want, fmt.Sprintf("%d-%d rolled 0.5 of 1.0 did 14", week*168, week*168+168))
	}
	want = append(want, "1512-1675 open 0.5 of 1.0 did 14")
	if !slices.Equal(budgets, want) {
		t.Errorf("after ten weeks the page has\n%s, want\n%s", strings.Join(budgets, "\n"), strings.Join(want, "\n"))
	}
	if worked != 2*70 { // the day before, and of these 70 the last still runs
		t.Errorf("the page counts %d half days of work, want those of the 70 whole days", worked)
	}
	// Two days after a reset nothing is written of the week that it cut off, since the page may go back to it.
	if err := os.Remove(filepath.Join(world.folder, ledger.File)); err != nil {
		t.Fatal(err)
	}
	world = &ledgerWorld{t: t, folder: world.folder, zero: world.zero, of: world.of}
	world.read(0, 60, 0, 0.1, 168)
	world.read(60, 108, 0, 0, 228)
	world.read(108, 130, 0.2, 0.4, 168)
	world.read(130, 200, 0, 0.5, 228)
	for _, now := range []float64{107, 200} { // an hour before it comes back, and after
		if err := world.daemon(now).Ledger.Write(); err != nil {
			t.Fatal(err)
		}
	}
	if budgets, _ := world.ask(world.daemon(200)); budgets[0] != "0-130 surprise 0.4 of 1.0" || strings.Count(written(), "\n") != 1 {
		t.Errorf("a week that came back is %q, and the ledger has\n%s", budgets, written())
	}
}

// `sr stats` has the ledgers of the boxes beside that of this machine, each under its box's name. A box that gives none is named
// too, or its accounts would be missing without a word.
func TestTheLedgersOfTheBoxesAreOnThePage(t *testing.T) {
	here, there := newLedgerWorld(t, accounts.ProviderCodex), newLedgerWorld(t, accounts.ProviderCodex)
	there.read(0, 50, 0, 0.4, 168)
	its := there.daemon(50).Handler()
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr, r.Host = "127.0.0.1:1234", "127.0.0.1"
		its.ServeHTTP(w, r)
	}))
	defer box.Close()
	server := here.daemon(50)
	server.PeerSet = boxes(boxOf(config.Box{Name: "attic", Address: box.URL, Token: "token"}), boxOf(config.Box{Name: "gone", Address: "http://127.0.0.1:1", Token: "token"}))
	answer := httptest.NewRecorder()
	server.Handler().ServeHTTP(answer, loopbackRequest(http.MethodGet, AccountLedgerPath+"?boxes=1", ""))
	var page ledger.Page
	if err := json.Unmarshal(answer.Body.Bytes(), &page); err != nil || len(page.Boxes) != 2 {
		t.Fatalf("%v: %s", err, answer.Body)
	}
	if attic, gone := page.Boxes[0], page.Boxes[1]; attic.Box != "attic" || attic.Unread != "" || len(attic.Lines) != 1 || gone.Box != "gone" || gone.Unread == "" {
		t.Errorf("of a box that answers the page has %+v, and of one that does not %+v", attic, gone)
	}
}

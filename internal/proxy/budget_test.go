package proxy

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §146.1 and §146.2: what the budget model is told of each account, and
// where it would place a turn beside where the router did.

//go:embed testdata/usage_bodies.json
var usageBodies embed.FS

// savedBodies is the usage-status bodies of a real pool at one moment, under
// made-up names: a laptop's own rows and its two peers'.
type savedBodies struct {
	At    time.Time
	Own   json.RawMessage
	Peers map[string]json.RawMessage
}

func loadUsageBodies(t *testing.T) savedBodies {
	t.Helper()
	raw, err := usageBodies.ReadFile("testdata/usage_bodies.json")
	var saved savedBodies
	if err == nil {
		err = json.Unmarshal(raw, &saved)
	}
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// The order and the sentences are what the model gave on these bodies when it
// was chosen, with the accounts that the router refuses behind the rest. A pin-only account is not of the pool.
func TestSavedUsageBodiesGiveTheModelsOrder(t *testing.T) {
	saved := loadUsageBodies(t)
	var all []BudgetedEntry
	for pool, body := range map[string]json.RawMessage{"laptop": saved.Own, "box-1": saved.Peers["box-1"], "box-2": saved.Peers["box-2"]} {
		entries, unread := peerBudgets(pool, AdminSnapshot{Body: body, At: saved.At}, saved.At)
		if unread != "" {
			t.Fatalf("%s: %s", pool, unread)
		}
		all = append(all, entries...)
	}
	for provider, want := range map[accounts.Provider][]string{
		accounts.ProviderClaude: {"claude-22", "claude-11", "claude-16", "claude-21", "claude-02", "claude-04", "claude-10",
			"claude-05", "claude-01", "claude-13", "claude-14", "claude-12", "claude-19", "claude-15", "claude-18", "claude-17",
			"claude-03", "claude-07", "claude-08", "claude-20", "claude-23", "claude-06", "claude-09"},
		// codex-07 loses its budget before codex-05, but its five hours are nearly
		// out, so the router gives it no chat.
		accounts.ProviderCodex: {"codex-04", "codex-03", "codex-06", "codex-05", "codex-01", "codex-07", "codex-02"},
	} {
		var got []string
		sortBudgeted(all, budgetNow)
		for _, entry := range all {
			if entry.Provider == provider {
				got = append(got, entry.ID)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s in the order\n%v, want\n%v", provider, got, want)
		}
	}
	for id, want := range map[string]string{
		"claude-22": "loses 3% of a week in 15h, when its week rolls",
		"claude-19": "loses 90% of a week in 79h, when its saved reset expires",
		"claude-09": "empty, rolls in 9h, and its saved reset is kept for the week after",
	} {
		if i := slices.IndexFunc(all, func(e BudgetedEntry) bool { return e.ID == id }); all[i].Why != want {
			t.Errorf("%s: %q, want %q", id, all[i].Why, want)
		}
	}
}

var budgetNow = time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)

// readRow is an account read two minutes before budgetNow.
func readRow(provider accounts.Provider, plan string, windows ...accounts.UsageWindow) AccountUsageStatus {
	row := AccountUsageStatus{PlanType: plan, Windows: windows, UsageFetchedAt: budgetNow.Add(-2 * time.Minute)}
	row.ID, row.Provider, row.AuthMode = "a", provider, accounts.AuthModeOAuth
	return row
}

func budgetWindow(name, feature string, used float64, length, resets time.Duration) accounts.UsageWindow {
	return accounts.UsageWindow{Name: name, Feature: feature, UsedPercent: used, LimitWindowSeconds: int64(length / time.Second),
		ResetAfterSeconds: int64(resets/time.Second) + 120, ResetAt: budgetNow.Add(resets)}
}

const (
	fiveHours = 5 * time.Hour
	oneWeek   = 7 * 24 * time.Hour
)

func TestAReadingThatSaysNothingIsNeitherEmptyNorFull(t *testing.T) {
	week := budgetWindow("7d", "", 40, oneWeek, 60*time.Hour)
	rowWith := func(change func(*AccountUsageStatus)) AccountUsageStatus {
		row := readRow(accounts.ProviderClaude, "max 20x", week)
		change(&row)
		return row
	}
	for _, c := range []struct {
		name string
		row  AccountUsageStatus
		read bool
	}{
		{"a current reading", rowWith(func(*AccountUsageStatus) {}), true},
		{"one 15 minutes old", rowWith(func(r *AccountUsageStatus) { r.UsageFetchedAt = budgetNow.Add(-15 * time.Minute) }), true},
		{"one 16 minutes old", rowWith(func(r *AccountUsageStatus) { r.UsageFetchedAt = budgetNow.Add(-16 * time.Minute) }), false},
		{"one with no date", rowWith(func(r *AccountUsageStatus) { r.UsageFetchedAt = time.Time{} }), false},
		{"an account the provider refused", rowWith(func(r *AccountUsageStatus) { r.Windows, r.UsageFetchedAt = nil, time.Time{} }), false},
		{"a five-hour window and no week, as after a claim", rowWith(func(r *AccountUsageStatus) {
			r.Windows = []accounts.UsageWindow{budgetWindow("5h", "", 10, fiveHours, time.Hour)}
		}), false},
		{"a full week that has rolled since", rowWith(func(r *AccountUsageStatus) {
			r.Windows = []accounts.UsageWindow{budgetWindow("7d", "", 100, oneWeek, -time.Minute)}
		}), false},
		{"a used week that does not say when it rolls", rowWith(func(r *AccountUsageStatus) {
			r.Windows = []accounts.UsageWindow{{Name: "7d", UsedPercent: 40, LimitWindowSeconds: 604800}}
		}), false},
	} {
		entry := budgetedEntry("local", c.row, nil, 0, 0, budgetNow)
		if read := entry.Standing == "open"; read != c.read || !read && entry.Standing != "unread" {
			t.Errorf("%s: %s, %s", c.name, entry.Standing, entry.Why)
		}
	}
}

func TestAnUnreadAccountComesBetweenRoomAndNone(t *testing.T) {
	week := func(used float64) *budget.Account {
		return budgetAccount(readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", used, oneWeek, 60*time.Hour)), "", budgetNow)
	}
	scores := []selectacct.Score{}
	for _, id := range []string{"a-spent", "b-full", "c-unread", "d-room"} {
		scores = append(scores, selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1})
	}
	key := func(id string) string { return selectacct.ScoreKey(accounts.ProviderClaude, id) }
	scheduler := selectacct.NewScheduler(scores).WithClock(func() time.Time { return budgetNow }).
		WithBudgets(map[string]*budget.Account{key("a-spent"): week(100), key("b-full"): week(90), key("d-room"): week(50)}).
		WithLiveSessionCounts(map[string]int{key("b-full"): 2}).RankOnBudget(true)
	var pool []accounts.Account
	for _, score := range scores {
		pool = append(pool, accounts.Account{ID: score.AccountID, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth})
	}
	ranked, err := scheduler.Explain(pool)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range ranked {
		got = append(got, entry.Account.ID)
	}
	if want := []string{"d-room", "c-unread", "b-full", "a-spent"}; !slices.Equal(got, want) {
		t.Errorf("ranked %v, want %v", got, want)
	}
}

// A Codex seat that is billed by use has no plan to lose, so it costs money from
// its first turn. It comes after every account with a plan that takes work,
// also one whose sessions will use all it has, whoever ranks it and however old
// its reading is.
func TestASeatBilledByUseComesAfterEveryPlan(t *testing.T) {
	spend := budgetWindow(accounts.CodexSpendWindowName, "", 10, 30*24*time.Hour, 20*24*time.Hour)
	const billed = "self_serve_business_usage_based"
	stale := readRow(accounts.ProviderCodex, billed, spend)
	stale.UsageFetchedAt = budgetNow.Add(-time.Hour)
	for name, seat := range map[string]AccountUsageStatus{
		"with a cap":      readRow(accounts.ProviderCodex, billed, spend),
		"with no cap":     readRow(accounts.ProviderCodex, billed),
		"read long ago":   stale,
		"at a peer":       throughAPeer(t, readRow(accounts.ProviderCodex, billed, spend)),
		"at a peer, bare": throughAPeer(t, readRow(accounts.ProviderCodex, billed)),
	} {
		plan := readRow(accounts.ProviderCodex, "plus", budgetWindow("primary", "", 90, oneWeek, 60*time.Hour))
		key := func(id string) string { return selectacct.ScoreKey(accounts.ProviderCodex, id) }
		scheduler := selectacct.NewScheduler(nil).WithClock(func() time.Time { return budgetNow }).
			WithBudgets(map[string]*budget.Account{key("a-seat"): budgetAccount(seat, "", budgetNow), key("b-plan"): budgetAccount(plan, "", budgetNow)}).
			WithLiveSessionCounts(map[string]int{key("b-plan"): 40}).RankOnBudget(true)
		picked, err := scheduler.Pick([]accounts.Account{
			{ID: "a-seat", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth},
			{ID: "b-plan", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth},
		})
		if err != nil || picked.ID != "b-plan" {
			t.Errorf("a seat %s is taken before a crowded plan: %q, %v", name, picked.ID, err)
		}
		if entry := budgetedEntry("local", seat, nil, 0, 0, budgetNow); entry.Standing != "billed" {
			t.Errorf("a seat %s reads %q: %s", name, entry.Standing, entry.Why)
		}
	}
	spend.UsedPercent = 100
	if entry := budgetedEntry("local", readRow(accounts.ProviderCodex, billed, spend), nil, 0, 0, budgetNow); entry.Standing != "spent" {
		t.Errorf("a seat at its cap reads %q", entry.Standing)
	}
}

// throughAPeer is the row as a peer's reader sees it.
func throughAPeer(t *testing.T, row AccountUsageStatus) AccountUsageStatus {
	t.Helper()
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var read remotePoolAccountUsage
	if err := json.Unmarshal(raw, &read); err != nil {
		t.Fatal(err)
	}
	return read.budgetRow(budgetNow)
}

// A daemon and its peer count an account's sessions by the same burn: what its
// holder measured. Before anything is measured both take the default.
func TestAPeerGoesByTheBurnItsHolderMeasured(t *testing.T) {
	row := readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", 14, oneWeek, 642*time.Minute))
	most := func(ref *selectacct.SchedulerRef) (own, peer int) {
		t.Helper()
		published := Server{SchedulerRef: ref}.withSessionFigures([]AccountUsageStatus{row}, time.Now())
		return budgetAccount(published[0], "", budgetNow).Most("", budgetNow), budgetAccount(throughAPeer(t, published[0]), "", budgetNow).Most("", budgetNow)
	}
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	if own, peer := most(ref); own != 16 || peer != 16 {
		t.Errorf("unmeasured, the holder allows %d sessions and the peer %d, want 16", own, peer)
	}
	measureBurn(ref, 100, 0.002, time.Now())
	if own, peer := most(ref); own <= 16 || peer != own {
		t.Errorf("at a small burn the holder allows %d sessions and the peer %d, want one number above 16", own, peer)
	}
}

// The account of 2026-12-23: 6% left, a free week in 18 hours, and a reset good for
// 19 hours after that. The agents of its machine count wherever their chats are, and a
// peer goes by what the holder means to do. A daemon that does not claim by itself
// uses no reset, so there what is left has to last.
func TestAnAccountWhoseResetIsUsedNextTakesTheUsualSessions(t *testing.T) {
	row := readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", 94, oneWeek, 18*time.Hour))
	row.ComplimentaryReset = &accounts.ComplimentaryResetInfo{Source: agentclaude.ResetProgram, Held: []accounts.HeldReset{{Kind: accounts.ResetKindClaudeWeek,
		Count: 1, ExpiresAt: rfc3339(budgetNow.Add(37 * time.Hour)), RestartsClock: accounts.ClockRestartMeasuredNo}}}
	for _, c := range []struct {
		name  string
		mode  AutoResetMode
		chats int
		want  int
	}{
		{"four chats, all on another machine's accounts", AutoResetReal, 4, 16},
		{"no chat", AutoResetReal, 0, 1},
		{"four chats, and a daemon that only says what it would do", AutoResetShadow, 4, 1},
	} {
		setAutoResetForTest(t, c.mode, true)
		s := Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), ActiveSessions: NewActiveSessions(), Sessions: newTestSessionStore(t)}
		for i := range c.chats {
			for range 2 { // turns of one chat side by side are one agent
				turn := s.openPlacement("claude", fmt.Sprintf("s%d", i))
				defer turn.end()
			}
		}
		s.openPlacement("claude", "ended").end()
		if got := s.ActiveSessions.agents()[accounts.ProviderClaude]; got != float64(c.chats) {
			t.Errorf("%s: %v agents", c.name, got)
		}
		for range 10 {
			s.SchedulerRef.NoteAgents(s.ActiveSessions.agents())
		}
		published := s.withSessionFigures([]AccountUsageStatus{row}, budgetNow)[0]
		published.Resets = row.ComplimentaryReset.Held
		own, peer := budgetAccount(published, "", budgetNow).Most("", budgetNow), budgetAccount(throughAPeer(t, published), "", budgetNow).Most("", budgetNow)
		if own != c.want || peer != c.want {
			t.Errorf("%s: it takes %d sessions, and %d for a peer, want %d", c.name, own, peer, c.want)
		}
	}
}

func TestAWindowIsKnownByItsLength(t *testing.T) {
	week := func(name string) accounts.UsageWindow { return budgetWindow(name, "", 25, oneWeek, 100*time.Hour) }
	short := func(name string) accounts.UsageWindow { return budgetWindow(name, "", 50, fiveHours, 2*time.Hour) }
	const spark = "GPT-5.3-Codex-Spark"
	for _, c := range []struct {
		name    string
		plan    string
		pool    string
		windows []accounts.UsageWindow
		want    []float64 // what is left of each meter, the week's first
	}{
		{"the week beside a five-hour window", "plus", "", []accounts.UsageWindow{short("primary"), week("secondary")}, []float64{0.75, 0.0795}},
		{"the same with the names changed over", "plus", "", []accounts.UsageWindow{week("primary"), short("secondary")}, []float64{0.75, 0.0795}},
		{"a Pro week", "pro", "", []accounts.UsageWindow{week("primary")}, []float64{11.25}},
		{"a plan nobody measured", "team", "", []accounts.UsageWindow{week("primary")}, []float64{0.75}},
		{"a limit of another model is no limit", "plus", "gpt5", []accounts.UsageWindow{week("primary"),
			budgetWindow("secondary", spark, 100, oneWeek, 50*time.Hour)}, []float64{0.75}},
		{"a model with a quota of its own spends that alone", "plus", selectacct.ModelKey(spark), []accounts.UsageWindow{week("primary"),
			budgetWindow("secondary", spark, 90, oneWeek, 50*time.Hour)}, []float64{0.1}},
		{"a Claude five-hour window", "max 20x", "", []accounts.UsageWindow{short("5h"), week("7d")}, []float64{0.75, 0.11}},
		{"a Max 5x week and its five-hour window", "max 5x", "", []accounts.UsageWindow{short("5h"), week("7d")}, []float64{0.1875, 0.0275}},
		{"a spend cap is all that a billed seat has", "plus", "", []accounts.UsageWindow{budgetWindow(accounts.CodexSpendWindowName, "", 5, 30*24*time.Hour, 200*time.Hour)}, []float64{0.95}},
	} {
		var got []float64
		provider := accounts.ProviderCodex
		if strings.HasPrefix(c.plan, "max") {
			provider = accounts.ProviderClaude
		}
		if a := budgetAccount(readRow(provider, c.plan, c.windows...), c.pool, budgetNow); a != nil {
			for _, m := range a.Meters {
				got = append(got, m.Left)
			}
		}
		if fmt.Sprintf("%.4f", got) != fmt.Sprintf("%.4f", c.want) {
			t.Errorf("%s: left %.4f, want %.4f", c.name, got, c.want)
		}
	}
}

func TestOnlyADatedResetOfAKnownKindIsBudget(t *testing.T) {
	expires := budgetNow.Add(30 * time.Hour)
	date := expires.Format(time.RFC3339)
	week := accounts.HeldReset{Kind: accounts.ResetKindClaudeWeek, Count: 1, ExpiresAt: date, RestartsClock: accounts.ClockRestartMeasuredNo}
	change := func(by func(*accounts.HeldReset)) []accounts.HeldReset {
		held := week
		by(&held)
		return []accounts.HeldReset{held}
	}
	for _, c := range []struct {
		name   string
		resets []accounts.HeldReset
		loses  time.Time
	}{
		{"a week reset", []accounts.HeldReset{week}, expires},
		{"one whose expiry is not read", change(func(h *accounts.HeldReset) { h.ExpiresAt = "" }), budgetNow.Add(60 * time.Hour)},
		{"one of an unknown kind", change(func(h *accounts.HeldReset) { h.Kind, h.ManualOnly = accounts.ResetKindUnknown, true }), budgetNow.Add(60 * time.Hour)},
		{"one that has expired", change(func(h *accounts.HeldReset) { h.ExpiresAt = budgetNow.Add(-time.Minute).Format(time.RFC3339) }), budgetNow.Add(60 * time.Hour)},
		{"a list not read yet, on a row restored at a start", nil, expires},
	} {
		row := readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", 40, oneWeek, 60*time.Hour))
		row.Resets, row.ComplimentaryReset = c.resets, &accounts.ComplimentaryResetInfo{Known: true, WeekHeldUntil: date}
		if got := budgetAccount(row, "", budgetNow).Loss("", budgetNow).At; !got.Equal(c.loses) {
			t.Errorf("%s: its budget is lost in %s, want %s", c.name, got.Sub(budgetNow), c.loses.Sub(budgetNow))
		}
	}
}

// A restart keeps no measured pace and no reading of its own. The rows it
// restores from disk give the model the same accounts as before it.
func TestARestartKeepsTheBudgets(t *testing.T) {
	now := time.Now()
	server, _, _, _ := e2eMeasuredServer(t, map[string]string{
		"soon": e2eUsage(now, 5, 3*time.Hour, 60, 20*time.Hour),
		"late": e2eUsage(now, 5, 3*time.Hour, 10, 90*time.Hour),
	})
	e2eMeasure(t, server)
	before := server.budgets("", time.Now())
	restarted, err := OpenAccountRef(server.AccountRef.store, server.AccountRef.claudeStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	after := Server{AccountRef: restarted}.budgets("", time.Now())
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("%d accounts read before the restart and %d after, want 2 and 2", len(before), len(after))
	}
	for key, want := range before {
		if got := after[key]; got.Meters[0].Left != want.Meters[0].Left || !got.Meters[0].Refills.Equal(want.Meters[0].Refills) {
			t.Errorf("%q: %+v after the restart, %+v before", key, got.Meters[0], want.Meters[0])
		}
	}
}

func TestEveryPlacementIsLoggedByBudgetAndByTheRules(t *testing.T) {
	now := time.Now()
	server, _, _, logs := e2eMeasuredServer(t, map[string]string{
		"a": e2eUsage(now, 5, 3*time.Hour, 5, 60*time.Hour),
		"b": e2eUsage(now, 5, 3*time.Hour, 70, 40*time.Hour),
	})
	e2eMeasure(t, server)
	served := e2eTurn(t, server.Handler(), "s", nil)
	lines := e2eLogLines(logs, budgetPlacementMessage)
	if len(lines) != 1 {
		t.Fatalf("%d lines for one placement: %v", len(lines), lines)
	}
	line := lines[0]
	if line["by_rules"] != served.ServedBy || line["by_budget"] != "b" || line["same"] != false || line["routed_by"] != "rules" ||
		line["session"] != "claude:s" || line["why"] != "loses 30% of a week in 39h, when its week rolls" {
		t.Errorf("served by %s, and the line says %v", served.ServedBy, line)
	}
}

// What a person reads of an account comes from the router's gate and from the
// ranking together: one that is refused never reads as one that is open.
func TestTheSentenceOfAnAccountIsTheRoutersAnswer(t *testing.T) {
	week := budgetWindow("primary", "", 47, oneWeek, 151*time.Hour)
	short := func(used float64) accounts.UsageWindow {
		return budgetWindow("secondary", "", used, fiveHours, 234*time.Minute)
	}
	row := func(windows ...accounts.UsageWindow) AccountUsageStatus {
		return readRow(accounts.ProviderCodex, "plus", windows...)
	}
	says := func(reason string) *selectacct.NewSessionVerdict {
		return &selectacct.NewSessionVerdict{Eligible: reason == selectacct.VerdictEligible, Reason: reason}
	}
	for _, c := range []struct {
		name     string
		row      AccountUsageStatus
		verdict  *selectacct.NewSessionVerdict
		sessions int
		takes    bool
		why      string
	}{
		{"open", row(week, short(10)), says(selectacct.VerdictEligible), 0, true, "loses 53% of a week in 151h, when its week rolls"},
		{"five hours are out", row(week, short(100)), says(selectacct.VerdictExhausted), 0, false, "its 5-hour window is out, back in 3h54m"},
		{"five hours are nearly out", row(week, short(97)), says(selectacct.VerdictShortFloor), 0, false, "its 5-hour window has 3% left, and is full again in 3h54m"},
		{"the week is out", row(budgetWindow("primary", "", 100, oneWeek, 40*time.Hour)), says(selectacct.VerdictExhausted), 0, false, "empty, rolls in 40h"},
		{"refused, and no meter says why", row(week, short(10)), says(selectacct.VerdictExhausted), 0, false, "the provider refused it a turn"},
		{"as many as it takes", row(week, short(0)), says(selectacct.VerdictAtCap), 16, false, "its 16 chats are expected to use what its 5-hour window has left"},
		{"kept back", row(week, short(10)), says(selectacct.VerdictHoldout), 0, false, "its owner keeps what is left"},
		{"resting", row(week, short(10)), says(selectacct.VerdictQueueClosed), 0, false, "it was sent too much at once, and rests"},
		{"login refused", row(week, short(10)), says(targetRefusedAuthInvalid), 0, false, "its login is refused"},
		{"a word of a later build", row(week, short(10)), says("moon_phase"), 0, false, "moon phase"},
		{"a box from before verdicts", row(week, short(10)), nil, 0, true, "loses 53% of a week in 151h, when its week rolls"},
	} {
		entry := budgetedEntry("box", c.row, c.verdict, c.sessions, 0, budgetNow)
		if entry.TakesChats != c.takes || entry.Why != c.why || !c.takes && c.sessions == 0 && entry.Most != 0 {
			t.Errorf("%s: takes %v, %d/%d, %q; want %v, %q", c.name, entry.TakesChats, entry.Sessions, entry.Most, entry.Why, c.takes, c.why)
		}
	}
	// The order is the router's: what takes no chat comes after what does.
	first := budgetedEntry("box", row(week, short(100)), says(selectacct.VerdictExhausted), 0, 0, budgetNow)
	then := budgetedEntry("box", row(budgetWindow("primary", "", 20, oneWeek, 160*time.Hour), short(0)), says(selectacct.VerdictEligible), 0, 0, budgetNow)
	first.ID, then.ID = "out", "open"
	order := []BudgetedEntry{first, then}
	if sortBudgeted(order, budgetNow); order[0].ID != "open" {
		t.Error("an account whose five hours are out comes first")
	}
}

// An account that only this machine's agents reach is a group of its own: the rich
// pool beside it hides nothing of what it loses. On a machine that lends its
// accounts it is one of the pool.
func TestPaceGoesByWhoReachesTheAccounts(t *testing.T) {
	entry := func(pool, id string, used, rolls, burn float64) BudgetedEntry {
		row := readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", used, oneWeek, time.Duration(rolls*float64(time.Hour))))
		row.ID = id
		if burn >= 0 {
			row.Burn = UsageBurn{usageMeterWeek: {"1h": {Burn: &burn}, "6h": {Burn: &burn}, "6h_prev": {Burn: &burn}, "24h": {}}}
		}
		return budgetedEntry(pool, row, nil, 0, 0, budgetNow)
	}
	pool := func() []BudgetedEntry {
		// 1.68 of a week's own pace is 1% of a week an hour.
		return []BudgetedEntry{entry("local", "mine", 0, 20, 1.68), entry("box", "one", 50, 10, 16.8), entry("box2", "two", 0, 100, 0),
			entry("box2", "three", 0, 150, -1),
			entry("local", "both", 0, 160, 0), entry("box2", "both", 0, 160, 0)}
	}
	entries := pool()
	groups := paces(entries, false, budgetNow)
	if len(groups) != 2 {
		t.Fatalf("groups %+v", groups)
	}
	near := func(got, want float64) bool { return math.Abs(got-want) < 0.0005 }
	mine, boxes := groups[0], groups[1]
	if !mine.HereOnly || !slices.Equal(mine.Accounts, []string{"mine"}) || !near(mine.Spends["6h"], 0.01) || !near(mine.Needs, 0.05) || !near(mine.Loses, 0.8) ||
		!mine.NeedsUntil.Equal(budgetNow.Add(20*time.Hour)) || len(mine.Losses) != 1 || mine.Losses[0].ID != "mine" {
		t.Errorf("this machine's own account: %+v", mine)
	}
	if boxes.HereOnly || !slices.Equal(boxes.Pools, []string{"box", "box2"}) || len(boxes.Accounts) != 4 || !near(boxes.Spends["1h"], 0.1) || boxes.Unmeasured != 1 ||
		!near(boxes.Needs, 0.05) || boxes.Loses != 0 {
		t.Errorf("the boxes' accounts: %+v", boxes)
	}
	if _, half := boxes.Spends["24h"]; half {
		t.Error("a window without a figure is one")
	}
	if p := entries[0].Pace; p == nil || !near(p.Spends, 0.01) || !near(p.Needs, 0.05) || !near(p.Loses, 0.8) {
		t.Errorf("the account's own pace: %+v", entries[0].Pace)
	}
	if p := entries[2].Pace; p == nil || p.Spends != 0 || !near(p.Needs, 0.01) || p.Loses != 0 {
		t.Errorf("an account that nobody spends yet, in a pool that will: %+v", p)
	}
	// A plan of another size spends and loses in weeks of the standard one.
	pro := readRow(accounts.ProviderCodex, "pro", budgetWindow("primary", "", 50, oneWeek, 100*time.Hour))
	burn := 1.68
	pro.Burn = UsageBurn{usageMeterWeek: {"6h": {Burn: &burn}}}
	if groups := paces([]BudgetedEntry{budgetedEntry("box", pro, nil, 0, 0, budgetNow)}, false, budgetNow); len(groups) != 1 || !near(groups[0].Spends["6h"], 0.15) || !near(groups[0].Needs, 0.075) {
		t.Errorf("a Pro account: %+v", groups)
	}
	if groups := paces(pool(), true, budgetNow); len(groups) != 1 || groups[0].HereOnly || len(groups[0].Accounts) != 5 || groups[0].Loses > 0.4 {
		t.Errorf("on a machine that lends them: %+v", groups)
	}
}

func TestTheBudgetReportListsThePoolAndNamesAnUnreadPeer(t *testing.T) {
	now := time.Now()
	box := newE2EBox(t, map[string]string{"theirs": e2eUsage(now, 5, 3*time.Hour, 80, 20*time.Hour)})
	laptop := newE2ELaptop(t, map[string]string{"ours": e2eUsage(now, 5, 3*time.Hour, 10, 90*time.Hour)}, box.newPool().WithName("box"))
	read := func() BudgetReport {
		front := httptest.NewServer(laptop.server.Handler())
		defer front.Close()
		response, err := http.Get(front.URL + BudgetPath)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		var report BudgetReport
		if err := json.Unmarshal(body, &report); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return report
	}
	report := read()
	var got []string
	for _, a := range report.Accounts {
		got = append(got, a.Pool+"/"+a.ID+" "+strconv.Itoa(a.Sessions)+"/"+strconv.Itoa(a.Most)+" "+a.Standing)
	}
	if want := []string{"box/theirs 0/2 open", "local/ours 0/14 open"}; !slices.Equal(got, want) || len(report.UnreadPeers) != 0 {
		t.Errorf("the report lists %v (unread %v), want %v", got, report.UnreadPeers, want)
	}
	box.srv.Close()
	laptop.server.RemotePool = box.newPool().WithName("box")
	if report := read(); len(report.Accounts) != 1 || report.UnreadPeers["box"] == "" {
		t.Errorf("with the box gone the report is %+v", report)
	}
}

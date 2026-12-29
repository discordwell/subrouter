package proxy

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// What the choice of an account is told of each one: its row of usage-status, this daemon's own or a box's. Which one it takes
// then is held in internal/budget and by the worlds of internal/edge.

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

// throughAPeer is the row as a peer's reader sees it.
func throughAPeer(t *testing.T, row AccountUsageStatus) AccountUsageStatus {
	t.Helper()
	raw, err := json.Marshal([]AccountUsageStatus{row})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := pageRows(raw)
	if err != nil {
		t.Fatal(err)
	}
	return AdminSnapshot{At: budgetNow}.budgetRow(rows[0])
}

// An account of which nobody knows enough now is taken for neither full nor empty.
func TestAReadingThatSaysNothingIsNeitherEmptyNorFull(t *testing.T) {
	week := budgetWindow("7d", "", 40, oneWeek, 60*time.Hour)
	for name, c := range map[string]struct {
		age     time.Duration
		windows []accounts.UsageWindow
		read    bool
	}{
		"of now":                    {time.Minute, []accounts.UsageWindow{week}, true},
		"too old":                   {usageStatusLastGoodTTL + time.Minute, []accounts.UsageWindow{week}, false},
		"without a date":            {1000000 * time.Hour, []accounts.UsageWindow{week}, false},
		"refused":                   {time.Minute, nil, false},
		"without a week":            {time.Minute, []accounts.UsageWindow{budgetWindow("5h", "", 10, fiveHours, time.Hour)}, false},
		"of a week that ended":      {time.Minute, []accounts.UsageWindow{budgetWindow("7d", "", 100, oneWeek, -time.Minute)}, false},
		"of a week without its end": {time.Minute, []accounts.UsageWindow{{Name: "7d", UsedPercent: 40, LimitWindowSeconds: 604800}}, false},
		"by a claim, and old":       {2 * time.Hour, []accounts.UsageWindow{{Name: "7d", LimitWindowSeconds: 604800, ResetAt: budgetNow.Add(60 * time.Hour), FromClaim: true}}, true},
	} {
		row := readRow(accounts.ProviderClaude, "max 20x", c.windows...)
		if row.UsageFetchedAt = budgetNow.Add(-c.age); c.age > 10000*time.Hour {
			row.UsageFetchedAt = time.Time{}
		}
		if entry := budgetedEntry("local", row, nil, 0, 0, budgetNow); (entry.Standing == "open") != c.read || !c.read && entry.Standing != "unread" {
			t.Errorf("a reading %s: the account is %s, %s", name, entry.Standing, entry.Why)
		}
	}
}

// Codex has named its week "primary" and "secondary", so a window goes by its length. Five hours are a part of a week, a plan
// has its size, and a model with a week of its own spends that alone.
func TestAWindowIsKnownByItsLength(t *testing.T) {
	const spark = "GPT-5.3-Codex-Spark"
	week := func(name string) accounts.UsageWindow { return budgetWindow(name, "", 25, oneWeek, 100*time.Hour) }
	short := func(name string) accounts.UsageWindow { return budgetWindow(name, "", 50, fiveHours, 2*time.Hour) }
	plus, max20 := fiveHourShare[accounts.ProviderCodex]/2, fiveHourShare[accounts.ProviderClaude]/2
	for _, c := range []struct {
		name, plan, pool string
		windows          []accounts.UsageWindow
		want             []float64 // what is left of each meter, the week's first
	}{
		{"five hours and a week", "plus", "", []accounts.UsageWindow{short("primary"), week("secondary")}, []float64{0.75, plus}},
		{"the names changed over", "plus", "", []accounts.UsageWindow{week("primary"), short("secondary")}, []float64{0.75, plus}},
		{"Claude's", "max 20x", "", []accounts.UsageWindow{short("5h"), week("7d")}, []float64{0.75, max20}},
		{"of a quarter of that plan", "max 5x", "", []accounts.UsageWindow{short("5h"), week("7d")}, []float64{0.75 / 4, max20 / 4}},
		{"of a big plan", "pro", "", []accounts.UsageWindow{week("primary")}, []float64{0.75 * planSize(accounts.ProviderCodex, "pro")}},
		{"of a plan that nobody knows", "team", "", []accounts.UsageWindow{week("primary")}, []float64{0.75}},
		{"beside another model's", "plus", "gpt5", []accounts.UsageWindow{week("primary"), budgetWindow("secondary", spark, 100, oneWeek, 50*time.Hour)}, []float64{0.75}},
		{"of that model itself", "plus", selectacct.ModelKey(spark), []accounts.UsageWindow{week("primary"), budgetWindow("secondary", spark, 90, oneWeek, 50*time.Hour)}, []float64{0.1}},
		{"five hours that have ended", "plus", "", []accounts.UsageWindow{week("primary"), budgetWindow("secondary", "", 100, fiveHours, -time.Minute)}, []float64{0.75, 2 * plus}},
	} {
		provider, got := accounts.ProviderCodex, []float64{}
		if strings.HasPrefix(c.plan, "max") {
			provider = accounts.ProviderClaude
		}
		if a := budgetAccount(readRow(provider, c.plan, c.windows...), c.pool, budgetNow); a != nil {
			for _, m := range a.Meters {
				got = append(got, m.Left)
			}
		}
		if !slices.EqualFunc(got, c.want, func(a, b float64) bool { return math.Abs(a-b) < 0.0001 }) {
			t.Errorf("%s: left %.4f, want %.4f", c.name, got, c.want)
		}
	}
	if planSize(accounts.ProviderCodex, "pro") < 5 {
		t.Error("a Codex Pro week is no bigger than one of Plus")
	}
}

// What a saved reset adds counts until it ends, if anybody knows when that is and what it does. One for Fable adds to Fable alone.
func TestOnlyADatedResetOfAKnownKindIsBudget(t *testing.T) {
	expires, rolls := budgetNow.Add(30*time.Hour), budgetNow.Add(60*time.Hour)
	date := expires.Format(time.RFC3339)
	for name, c := range map[string]struct {
		change       func(*accounts.HeldReset)
		loses, fable time.Time
	}{
		"for the week":        {func(*accounts.HeldReset) {}, expires, expires},
		"of two for the week": {func(h *accounts.HeldReset) { h.Count = 2 }, expires, expires},
		"for Fable":           {func(h *accounts.HeldReset) { h.Kind = accounts.ResetKindClaudeFable }, rolls, expires},
		"whose end is unread": {func(h *accounts.HeldReset) { h.ExpiresAt = "" }, rolls, rolls},
		"that nobody knows":   {func(h *accounts.HeldReset) { h.Kind, h.ManualOnly = accounts.ResetKindUnknown, true }, rolls, rolls},
		"that has ended":      {func(h *accounts.HeldReset) { h.ExpiresAt = budgetNow.Add(-time.Minute).Format(time.RFC3339) }, rolls, rolls},
		"known since a start": {nil, expires, expires},
	} {
		row := readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", 40, oneWeek, 60*time.Hour), budgetWindow(fableWindow, models.Fable, 40, oneWeek, 60*time.Hour))
		row.ComplimentaryReset = &accounts.ComplimentaryResetInfo{Known: true, WeekHeldUntil: date}
		if c.change != nil {
			held := accounts.HeldReset{Kind: accounts.ResetKindClaudeWeek, Count: 1, ExpiresAt: date, RestartsClock: accounts.ClockRestartMeasuredNo}
			c.change(&held)
			row.Resets = []accounts.HeldReset{held}
		}
		account := budgetAccount(row, "", budgetNow)
		if c.fable.Equal(expires) && len(account.Resets) != 1+strings.Count(name, "two") {
			t.Errorf("one %s: %d resets count", name, len(account.Resets))
		}
		if opus, fable := account.Loss("", budgetNow).At, account.Loss(selectacct.ModelKey(models.Fable), budgetNow).At; !opus.Equal(c.loses) || !fable.Equal(c.fable) {
			t.Errorf("one %s: Opus is lost in %s and Fable in %s, want %s and %s", name, opus.Sub(budgetNow), fable.Sub(budgetNow), c.loses.Sub(budgetNow), c.fable.Sub(budgetNow))
		}
	}
}

// A Codex seat that is billed by use costs money from its first turn, so it comes after every account with a plan that takes
// work, however crowded, whoever ranks it and however old its reading is.
func TestASeatBilledByUseComesAfterEveryPlan(t *testing.T) {
	const billed = "self_serve_business_usage_based"
	spend := func(used float64) accounts.UsageWindow {
		return budgetWindow(accounts.CodexSpendWindowName, "", used, 30*24*time.Hour, 20*24*time.Hour)
	}
	stale := readRow(accounts.ProviderCodex, billed, spend(10))
	stale.UsageFetchedAt = budgetNow.Add(-time.Hour)
	for name, c := range map[string]struct {
		seat     AccountUsageStatus
		standing string
	}{
		"with a limit":           {readRow(accounts.ProviderCodex, billed, spend(10)), "billed"},
		"with none":              {readRow(accounts.ProviderCodex, billed), "billed"},
		"read long ago":          {stale, "billed"},
		"on a box, with none":    {throughAPeer(t, readRow(accounts.ProviderCodex, billed)), "billed"},
		"on a box, with a limit": {throughAPeer(t, readRow(accounts.ProviderCodex, billed, spend(10))), "billed"},
		"at its limit":           {readRow(accounts.ProviderCodex, billed, spend(100)), "spent"},
	} {
		plan := readRow(accounts.ProviderCodex, "plus", budgetWindow("primary", "", 90, oneWeek, 60*time.Hour))
		plan.ID = "plan"
		entries := []BudgetedEntry{budgetedEntry("box", c.seat, nil, 0, 0, budgetNow), budgetedEntry("local", plan, nil, 40, 0, budgetNow)}
		if entries[0].Standing != c.standing {
			t.Errorf("a seat %s is %s: %s", name, entries[0].Standing, entries[0].Why)
		}
		if budget.Compare(entries[1].offer, entries[0].offer, budgetNow) >= 0 {
			t.Errorf("a seat %s is taken before a crowded plan", name)
		}
	}
}

// The account of 2026-12-23: 6% left, a free week in 18 hours, and a reset that is good for 19 hours after that. While enough
// agents of its machine work, on whosever account, the reset goes next, so what is left need not last. A box says so too. A
// daemon that claims nothing by itself uses no reset.
func TestAnAccountWhoseResetIsUsedNextTakesTheUsualSessions(t *testing.T) {
	row := readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", 94, oneWeek, 18*time.Hour))
	row.ComplimentaryReset = &accounts.ComplimentaryResetInfo{Source: agentclaude.ResetProgram, Held: []accounts.HeldReset{{Kind: accounts.ResetKindClaudeWeek,
		Count: 1, ExpiresAt: rfc3339(budgetNow.Add(37 * time.Hour)), RestartsClock: accounts.ClockRestartMeasuredNo}}}
	usual := budgetAccount(readRow(accounts.ProviderClaude, "max 20x", budgetWindow("7d", "", 0, oneWeek, 90*time.Hour)), "", budgetNow).Most("", budgetNow)
	for _, c := range []struct {
		mode  AutoResetMode
		chats int
		uses  bool
	}{{AutoResetReal, 4, true}, {AutoResetReal, 0, false}, {AutoResetShadow, 4, false}} {
		setAutoResetForTest(t, c.mode, true)
		s := Server{SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), ActiveSessions: NewActiveSessions(), Sessions: newTestSessionStore(t)}
		for i := range 2 * c.chats { // two turns of one chat side by side are one agent
			defer s.openPlacement("claude", fmt.Sprint("s", i/2)).end()
		}
		s.openPlacement("claude", "ended").end()
		for range 10 {
			s.SchedulerRef.NoteAgents(s.ActiveSessions.agents())
		}
		published := s.withSessionFigures([]AccountUsageStatus{row}, budgetNow)[0]
		published.Resets = row.ComplimentaryReset.Held
		own, box := budgetAccount(published, "", budgetNow).Most("", budgetNow), budgetAccount(throughAPeer(t, published), "", budgetNow).Most("", budgetNow)
		if s.ActiveSessions.agents()[accounts.ProviderClaude] != float64(c.chats) || box != own || (own >= usual) != c.uses {
			t.Errorf("claims %s, %d agents: it takes %d chats, and %d on a box. A full account takes %d", c.mode, c.chats, own, box, usual)
		}
	}
}

// The log says once where a chat was placed and why, also of one that has gone cold, whether it moves or not, and of none that
// was not placed: until 2026-12-28 it had lines without a name.
func TestEveryPlacementIsLoggedOnceWithItsReason(t *testing.T) {
	server, store, _, logs := e2eMeasuredServer(t, twoWeeks(time.Now()))
	server.ActiveSessions.startedAt = time.Now().Add(-3 * time.Hour)
	e2eMeasure(t, server)
	for id, on := range map[string]string{"moves": "a", "stays": "b"} {
		if _, err := store.Put("claude", id, on, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"new", "moves", "stays"} {
		before := len(e2eLogLines(logs, placementMessage))
		e2eTurn(t, server.Handler(), id, nil)
		if lines := e2eLogLines(logs, placementMessage)[before:]; len(lines) != 1 || lines[0]["account"] != "b" || lines[0]["session"] != "claude:"+id || lines[0]["why"] == "" {
			t.Errorf("the lines for one placement of %s say %v", id, lines)
		}
	}
	before := len(e2eLogLines(logs, placementMessage))
	count := loopbackRequest(http.MethodPost, "/v1/messages/count_tokens", e2eModelTurn)
	count.Header.Set("X-Subrouter-Agent", "claude")
	count.Header.Set("X-Subrouter-Session", "nobody-yet")
	server.Handler().ServeHTTP(httptest.NewRecorder(), count)
	if lines := e2eLogLines(logs, placementMessage)[before:]; len(lines) != 0 {
		t.Errorf("a count of tokens places nothing, and the log says %v", lines)
	}
}

// What a person reads of an account is the router's answer: one that is refused never reads as open, says why, and stands
// behind those that take chats.
func TestTheSentenceOfAnAccountIsTheRoutersAnswer(t *testing.T) {
	entry := func(id, reason string, five float64) BudgetedEntry {
		row := readRow(accounts.ProviderCodex, "plus", budgetWindow("primary", "", 47, oneWeek, 151*time.Hour), budgetWindow("secondary", "", five, fiveHours, 234*time.Minute))
		row.ID = id
		return budgetedEntry("box", row, &selectacct.NewSessionVerdict{Eligible: reason == selectacct.VerdictEligible, Reason: reason}, 0, 0, budgetNow)
	}
	for _, c := range []struct {
		reason string
		five   float64
		word   string
	}{
		{selectacct.VerdictEligible, 10, "loses"},
		{selectacct.VerdictExhausted, 100, "5-hour"},
		{selectacct.VerdictShortFloor, 97, "5-hour"},
		{selectacct.VerdictExhausted, 10, "refused"},
		{selectacct.VerdictHoldout, 10, "owner"},
		{selectacct.VerdictQueueClosed, 10, "rests"},
		{selectacct.VerdictAtCap, 10, ""},
		{targetRefusedAuthInvalid, 10, "login"},
		{"a_word_of_a_later_build", 10, "a word of a later build"},
	} {
		takes := c.reason == selectacct.VerdictEligible
		order := []BudgetedEntry{entry("a", c.reason, c.five), entry("b", selectacct.VerdictEligible, 0)}
		got := order[0]
		if sortBudgeted(order, budgetNow); got.TakesChats != takes || !takes && order[0].ID != "b" || !strings.Contains(got.Why, c.word) {
			t.Errorf("%q with %.0f%% of its five hours used: takes %v, %q, and %s is first", c.reason, c.five, got.TakesChats, got.Why, order[0].ID)
		}
	}
}

// Accounts that only this machine's agents reach are a group of their own: the rich boxes beside them would hide what they
// lose. On a machine that lends its accounts they are of the pool. One that two machines have counts once.
func TestPaceGoesByWhoReachesTheAccounts(t *testing.T) {
	entry := func(pool, id, plan string, used, rolls, burn float64) BudgetedEntry {
		row := readRow(accounts.ProviderCodex, plan, budgetWindow("primary", "", used, oneWeek, time.Duration(rolls*float64(time.Hour))))
		if row.ID = id; burn >= 0 {
			row.Burn = UsageBurn{usageMeterWeek: {"6h": {Burn: &burn}, "6h_prev": {Burn: &burn}, "24h": {}}}
		}
		return budgetedEntry(pool, row, nil, 0, 0, budgetNow)
	}
	near := func(got, want float64) bool { return math.Abs(got-want) < 0.0005 }
	pool := func() []BudgetedEntry { // to burn 1.68 is to spend 1% of a week an hour
		return []BudgetedEntry{entry("local", "mine", "plus", 0, 20, 1.68), entry("box", "one", "plus", 50, 10, 16.8), entry("box2", "unmeasured", "plus", 0, 150, -1),
			entry("local", "both", "plus", 0, 160, 0), entry("box2", "both", "plus", 0, 160, 0)}
	}
	entries := pool()
	groups := paces(entries, false, budgetNow)
	if len(groups) != 2 {
		t.Fatalf("the groups are %+v", groups)
	}
	if mine := groups[0]; !mine.HereOnly || !slices.Equal(mine.Accounts, []string{"mine"}) || !near(mine.Spends["6h"], 0.01) || !near(mine.Needs, 0.05) || !near(mine.Loses, 0.8) || !near(entries[0].Pace.Loses, 0.8) {
		t.Errorf("this machine's own account: %+v", mine)
	}
	if boxes := groups[1]; boxes.HereOnly || !slices.Equal(boxes.Pools, []string{"box", "box2"}) || len(boxes.Accounts) != 3 || boxes.Unmeasured != 1 || !near(boxes.Spends["6h"], 0.1) || boxes.Loses != 0 || len(boxes.Spends) != 1 {
		t.Errorf("the boxes' accounts: %+v", boxes)
	}
	if lent := paces(pool(), true, budgetNow); len(lent) != 1 || lent[0].HereOnly || len(lent[0].Accounts) != 4 {
		t.Errorf("on a machine that lends them: %+v", lent)
	}
	if pro := paces([]BudgetedEntry{entry("box", "big", "pro", 50, 100, 1.68)}, false, budgetNow)[0]; !near(pro.Spends["6h"], 0.01*planSize(accounts.ProviderCodex, "pro")) {
		t.Errorf("a big plan spends %+v", pro.Spends)
	}
}

// The list of the pool has the accounts of every machine, and names one that cannot be read.
func TestTheBudgetReportListsThePoolAndNamesAnUnreadPeer(t *testing.T) {
	usage := func(id string) map[string]string {
		return map[string]string{id: e2eUsage(time.Now(), 5, 3*time.Hour, 10, 90*time.Hour)}
	}
	box := newE2EBox(t, usage("theirs"))
	laptop := newE2ELaptop(t, usage("ours"), named("box", box.newPool()))
	for _, state := range []string{"well", "for pinned chats only", "gone"} {
		gone := state == "gone"
		switch state {
		case "for pinned chats only": // its account
			box.server.AccountRef.SetPinOnlyAccounts([]string{"theirs"})
		case "gone":
			box.srv.Close()
		}
		laptop.server.PeerSet = boxes(named("box", box.newPool()))
		page := httptest.NewRecorder()
		laptop.server.Handler().ServeHTTP(page, loopbackAdminRequest(http.MethodGet, BudgetPath, nil))
		var report BudgetReport
		if err := json.Unmarshal(page.Body.Bytes(), &report); err != nil || (len(report.Accounts) == 2) != (state == "well") || (report.UnreadPeers["box"] != "") != gone {
			t.Errorf("the box is %s, and the report is %.500s (%v)", state, page.Body, err)
		}
	}
}

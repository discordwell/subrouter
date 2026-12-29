package proxy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

func shortWindow(usedPercent float64, resetAfter int64) accounts.UsageWindow {
	return accounts.UsageWindow{Name: "5h", UsedPercent: usedPercent, LimitWindowSeconds: 18000, ResetAfterSeconds: resetAfter}
}

// What the board says of an account, and the page of another machine that has it on a box: the router's own verdict, whether a
// chat can be moved there, and the fuse of its week. A week runs from its first use, and what is left when it rolls is lost, so
// one that has not begun has nothing at risk and gets the next new chat. An account that nobody has read is on the board as well,
// and as unknown.
func TestWhatTheBoardSaysOfAnAccount(t *testing.T) {
	const (
		codex, claude   = accounts.ProviderCodex, accounts.ProviderClaude
		week, fortnight = 604800, 2 * 604800
	)
	type windows = []accounts.UsageWindow
	window := func(used float64, length, left int64) accounts.UsageWindow {
		return accounts.UsageWindow{Name: "primary", UsedPercent: used, LimitWindowSeconds: length, ResetAfterSeconds: left}
	}
	of := func(name, feature string, w accounts.UsageWindow) accounts.UsageWindow {
		w.Name, w.Feature = name, feature
		return w
	}
	ends := func(in time.Duration, w accounts.UsageWindow) accounts.UsageWindow {
		w.ResetAt = time.Now().Add(in)
		return w
	}
	fable := of("oauth-apps-weekly", "claude-fable", window(100, week, 50000))
	cases := map[string]struct {
		provider    accounts.Provider
		windows     windows
		state, fuse string
	}{
		"begun a second ago":           {codex, windows{window(0, week, week-1)}, poolStateOK, poolFuseRunning},
		"begun":                        {codex, windows{window(2, week, 600000)}, poolStateOK, poolFuseRunning},
		"spent":                        {codex, windows{window(100, week, 300000)}, poolStateWeek, poolFuseRunning},
		"well":                         {claude, windows{shortWindow(5, 9000), window(20, week, 500000)}, poolStateOK, poolFuseRunning},
		"five hours spent":             {claude, windows{shortWindow(100, 4458), window(79, week, 506658)}, poolStateShort, poolFuseRunning},
		"week spent, five hours fresh": {claude, windows{shortWindow(0, 259), window(100, week, 128659)}, poolStateWeek, poolFuseRunning},
		"five hours that would end":    {claude, windows{shortWindow(89, 9831), window(58, week, 560631)}, poolStateBurn, poolFuseRunning},
		"no five hours, week spent":    {claude, windows{window(100, week, 50000), fable}, poolStateWeek, poolFuseRunning},
		"refused by a 429":             {claude, windows{window(99, week, 50000), fable}, poolStateWeek, poolFuseRunning},
		"never read":                   {codex, nil, poolStateUnknown, ""},
		"known from before a restart":  {codex, windows{window(0, week, 300000)}, poolStateUnknown, poolFuseRunning},
		// An untouched week was read a while ago, and its page counts every other one down to now.
		"untouched": {codex, windows{ends(week*time.Second-5*time.Second, window(0, week, week))}, poolStatePristine, poolFusePristine},
		// The fuse draws the week that rolls first, and the router goes by the one of which most is spent.
		"begun in the week that counts":     {codex, windows{window(0, week, week), of("secondary", "", window(40, fortnight, 1000000))}, poolStateOK, poolFuseRunning},
		"untouched in the week that counts": {codex, windows{window(0, week, 300000), of("secondary", "", window(10, fortnight, fortnight))}, poolStatePristine, poolFusePristine},
		"read before its week rolled":       {codex, windows{ends(-time.Minute, window(0, week, week))}, poolStateOK, poolFuseRunning},
		// Neither one model's week, nor a day, nor a cap on money is the fuse. On the first of a month of 31 days a cap read as
		// untouched, and later on as money that would be lost.
		"a week of one model":    {codex, windows{shortWindow(5, 9000), of("primary", "one model", window(35, week, 200000))}, poolStateOK, ""},
		"a day beside a week":    {codex, windows{of("daily", "", window(30, 86400, 3600)), window(10, week, 302400)}, poolStateOK, poolFuseRunning},
		"a cap on its first day": {codex, windows{of(accounts.CodexSpendWindowName, "", window(40, 30*86400, 2656800))}, poolStateOK, ""},
	}
	var rows []AccountUsageStatus
	ready := 0
	unread := accounts.Account{ID: "not on the page", Provider: codex, AuthMode: accounts.AuthModeOAuth}
	for id, c := range cases {
		rows = append(rows, AccountUsageStatus{AccountStatus: AccountStatus{ID: id, Provider: c.provider, AuthMode: accounts.AuthModeOAuth, AuthValid: true},
			Windows: c.windows, Normalized: &NormalizedUsage{Fresh: true}})
		if c.state == poolStateOK || c.state == poolStatePristine {
			ready++
		}
	}
	scheduler := schedulerFromStatuses(rows).WithScore(selectacct.Score{AccountID: "known from before a restart", Provider: codex, Headroom: 1, ShortHeadroom: 1})
	box := poolTestServer(t, nil)
	box.AccountRef = NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{unread}, nil)
	box.AccountRef.usageStatusCache, box.AccountRef.usageStatusAt = rows, time.Now()
	box.SchedulerRef = selectacct.NewSchedulerRef(scheduler)
	box.SchedulerRef.MarkExhaustedUntil(claude, "refused by a 429", "", time.Now().Add(time.Hour))
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header, r.RemoteAddr, r.Host = http.Header{}, "127.0.0.1:54321", "127.0.0.1:31415"
		box.Handler().ServeHTTP(w, r)
	}))
	defer page.Close()
	laptop := poolTestServer(t, nil)
	laptop.PeerSet = boxes(boxOf(config.Box{Address: page.URL, Token: "token"}))
	for whose, board := range map[string]poolBoard{"its own": boardShows(t, box), "the laptop's": boardShows(t, laptop)} {
		shown := map[string]poolRow{}
		for _, row := range board.Rows {
			shown[row.ID] = row
		}
		for id, c := range cases {
			row := shown[id]
			if fuse := cmp.Or(row.Fuse, &poolFuse{}); row.State != c.state || fuse.State != c.fuse || c.fuse != "" && fuse.WindowSeconds != week {
				t.Errorf("%s board, %s: %q (%s) with the fuse %+v, want %q and %q", whose, id, row.State, row.StateNote, fuse, c.state, c.fuse)
			}
			known, spent := c.state != poolStateUnknown, c.state == poolStateWeek || c.state == poolStateShort
			if row.Pinnable != (whose == "its own" && known && !spent) || (row.Headroom != nil) != known {
				t.Errorf("%s board, %s: offered as a target %v (%s), headroom %v", whose, id, row.Pinnable, row.PinRefusal, row.Headroom)
			}
			if row.ShortLeft != nil && !slices.ContainsFunc(c.windows, func(w accounts.UsageWindow) bool { return w.LimitWindowSeconds == 18000 }) {
				t.Errorf("%s board, %s: five hours that nobody read are at %v", whose, id, *row.ShortLeft)
			}
		}
		here, wantReady := 0, 0
		if whose == "its own" {
			here, wantReady = len(cases)+1, ready
			if row := shown[unread.ID]; row.State != poolStateUnknown || row.Pinnable {
				t.Errorf("of an account that is loaded and on no page the board says %+v", row)
			}
		}
		if board.Local.Total != here || board.Local.Ready != wantReady {
			t.Errorf("%s board counts %d of %d accounts here as ready, want %d of %d", whose, board.Local.Ready, board.Local.Total, wantReady, here)
		}
	}
}

// poolTestServer is a daemon with one Codex account that is well and one that is spent.
func poolTestServer(t *testing.T, localAccounts []accounts.Account) Server {
	t.Helper()
	return Server{
		Accounts:       localAccounts,
		Sessions:       newSessionStore(t),
		ActiveSessions: NewActiveSessions(),
		Lifecycle:      NewLifecycle(),
		Scheduler: selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "local-codex", Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1, WeeklyOnly: true, Fresh: true},
			{AccountID: "dry-codex", Provider: accounts.ProviderCodex, Headroom: 0, ShortHeadroom: 0, WeeklyOnly: true, Fresh: true},
		}),
	}
}

// loopbackRequest is the board's own request, as the page makes it when it is opened at 127.0.0.1:31415.
func loopbackRequest(method, target string, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:31415"
	return req
}

// The board's three buttons. A move that the next turn would undo is refused: to an account that is spent, or that is not here.
// What is swept out is each chat on an account that is gone, and never one whose turn runs. All three are for this machine alone.
func TestTheButtonsOfTheBoardChangeWhatIsHere(t *testing.T) {
	account := func(id string) accounts.Account {
		return accounts.Account{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}
	}
	server := poolTestServer(t, []accounts.Account{account("local-codex"), account("dry-codex")})
	for chat, on := range map[string]string{"stays": "local-codex", "orphan": "gone", "busy": "gone", "moves": "dry-codex", "leaves": "local-codex"} {
		if _, err := server.Sessions.Put("codex", chat, on, ""); err != nil {
			t.Fatal(err)
		}
	}
	defer server.ActiveSessions.Begin("codex", "busy")()
	chat := func(id string) string { return `"sessions":[{"agent_type":"codex","session_id":"` + id + `"}]}` }
	is := map[string]string{"stays": "local-codex", "orphan": "gone", "busy": "gone", "moves": "dry-codex", "leaves": "local-codex"}
	for _, c := range []struct {
		press, body string
		status, ok  int
		chat, on    string // what changes
	}{
		{"pin", `{"account_id":"on-a-box",` + chat("moves"), http.StatusConflict, 0, "", ""},
		{"pin", `{"account_id":"dry-codex",` + chat("stays"), http.StatusConflict, 0, "", ""},
		{"pin", `{"account_id":"local-codex",` + chat("moves"), http.StatusOK, 1, "moves", "local-codex"},
		{"pin", `{"account_id":"local-codex",` + chat("new"), http.StatusOK, 1, "new", "local-codex"},
		{"unpin", `{` + chat("leaves"), http.StatusOK, 1, "leaves", ""},
		{"prune", `{"dry_run":true}`, http.StatusOK, 1, "", ""},
		{"prune", `{}`, http.StatusOK, 1, "orphan", ""},
	} {
		from := loopbackRequest(http.MethodPost, "/_subrouter/pool/"+c.press, c.body)
		from.RemoteAddr = "100.64.10.6:41000"
		w := httptest.NewRecorder()
		if server.Handler().ServeHTTP(w, from); w.Code != http.StatusForbidden {
			t.Errorf("%s from the tailnet is answered with %d", c.press, w.Code)
		}
		out, status := boardAsks(t, server, "/_subrouter/pool/"+c.press, c.body)
		if status != c.status || out.OK != c.ok {
			t.Errorf("%s %s: %d %+v, want %d and %d done", c.press, c.body, status, out, c.status, c.ok)
		}
		if is[c.chat] = c.on; c.on == "" {
			delete(is, c.chat)
		}
		got := map[string]string{}
		for _, row := range server.Sessions.All() {
			got[row.SessionID] = row.AccountID
		}
		if !maps.Equal(got, is) {
			t.Fatalf("after %s %s the chats are on %v, want %v", c.press, c.body, got, is)
		}
	}
}

// pageOf is a box that answers with this page of accounts.
func pageOf(t *testing.T, answer func(w http.ResponseWriter)) *RemotePool {
	t.Helper()
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != remotePoolUsagePath {
			http.NotFound(w, r)
			return
		}
		answer(w)
	}))
	t.Cleanup(box.Close)
	return boxOf(config.Box{Address: box.URL, Token: "token"})
}

const wellCodex = `"provider":"codex","auth_mode":"oauth","auth_valid":true,"windows":[{"Name":"primary","UsedPercent":10,"LimitWindowSeconds":604800,"ResetAfterSeconds":500000}],
	"normalized":{"headroom":0.9,"short_headroom":0.9,"fresh":true}}`

// A box that is silent is no empty box: its accounts stay on the board, with the time when they were read. Nor does the page wait
// for it: on 2026-12-28 it took two seconds to open, and every other page 30 ms.
func TestBoardKeepsLastGoodPeerReadingWhenUnreachable(t *testing.T) {
	var hangs atomic.Bool
	over := make(chan struct{})
	server := poolTestServer(t, nil)
	server.PeerSet = boxes(pageOf(t, func(w http.ResponseWriter) {
		if hangs.Load() {
			<-over
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `[{"id":"box-codex",`+wellCodex+`]`)
	}))
	first := boardShows(t, server)
	if len(first.Rows) != 1 || !first.Boxes[0].Reachable {
		t.Fatalf("calibration: the board has %+v", first)
	}
	hangs.Store(true)
	server.firstPeer().pageAges(time.Hour)
	began := time.Now()
	board := boardShows(t, server)
	if took := time.Since(began); took >= remotePoolAdminTimeout || len(board.Rows) != 1 {
		t.Fatalf("beside a box that says nothing the board took %v and has %d rows", took, len(board.Rows))
	}
	close(over)
	waitFor(t, "the board to say that the box is gone", func() bool { board = boardShows(t, server); return !board.Boxes[0].Reachable })
	if len(board.Rows) != 1 || board.Rows[0].ID != "box-codex" || board.Boxes[0].AsOf.After(first.Boxes[0].AsOf) {
		t.Errorf("of a box that is gone the board has %+v, read at %v", board.Rows, board.Boxes[0].AsOf)
	}
}

// The ID of a Codex account can be a hash. The board names it, on its row and on each chat, by the label that this daemon and the
// box publish. An account on two machines is one meter and one row, and a box's account keeps its resets.
func TestBoardCarriesEachAccountsLabel(t *testing.T) {
	server := poolTestServer(t, []accounts.Account{{ID: "hash-a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Label: "a@example.com", Email: "hash-a"}})
	server.PeerSet = boxes(pageOf(t, func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `[{"id":"hash-b","label":"b@example.com","email":"hash-b","resets":[{"kind":"codex_rate_limits","count":2,"expiry":"not_read"}],`+wellCodex+
			`,{"id":"hash-a","label":"a@example.com","email":"hash-a",`+wellCodex+`]`)
	}))
	for chat, account := range map[string]string{"here": "hash-a", "there": "hash-a", "nowhere": "gone"} {
		if _, err := server.Sessions.Put("codex", chat, account, ""); err != nil {
			t.Fatal(err)
		}
	}
	server.noteChosen("codex", "there", session.Chosen{Place: session.Place{Account: "hash-b", On: server.firstPeer().name()}})
	board, rows, chats := boardShows(t, server), map[string]string{}, map[string]string{}
	for _, row := range board.Rows {
		rows[row.Label] = fmt.Sprint(row.Shared, " ", len(row.Resets))
	}
	for _, chat := range board.Sessions {
		chats[chat.SessionID] = chat.AccountLabel
	}
	if !maps.Equal(rows, map[string]string{"a@example.com": "true 0", "b@example.com": "false 1"}) || !maps.Equal(chats, map[string]string{"here": "a@example.com", "there": "b@example.com", "nowhere": ""}) {
		t.Errorf("the board has the accounts %v (on both machines, resets) and the chats %v", rows, chats)
	}
	if board.Rollup != (poolRollup{Accounts: 2, Instances: 3, Shared: 1, OrphanedPins: 1}) {
		t.Errorf("the board counts %+v", board.Rollup)
	}
}

// boardAsks is the page's own request, and boardShows what it draws.
func boardAsks(t *testing.T, server Server, path, body string) (out poolMutationResponse, status int) {
	t.Helper()
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, loopbackRequest(http.MethodPost, path, body))
	if w.Code == http.StatusOK && json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("%s answers %s", path, w.Body)
	}
	return out, w.Code
}

func boardShows(t *testing.T, server Server) (board poolBoard) {
	t.Helper()
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, loopbackRequest(http.MethodGet, "/_subrouter/pool.json", ""))
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &board) != nil {
		t.Fatalf("pool.json: %d %s", w.Code, w.Body)
	}
	return board
}

// Found in the review of 2026-12-29: for 449 of the owner's 512 chats, those on a box, the board named another account and never a
// running turn. It said "ok" to moving and to releasing them, which changed nothing but lost the note why each was there. Of two
// boxes it showed one.
func TestTheBoardKnowsAChatOnABox(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 20*time.Hour)}, nil, nil)
	c := newPairBox(t, "c", p.provider.srv.URL, map[string]string{"cat": usageRolling(0, 150*time.Hour)}, nil)
	e2eMeasure(t, c.server)
	p.a.server.PeerSet.Take(config.Settings{Boxes: []config.Box{p.b.asBox(t, "a2"), c.asBox(t, "a2")}})
	ask := p.laptop(t)
	var during poolBoard
	p.provider.mu.Lock()
	p.provider.answer = func(providerRequest, http.ResponseWriter) bool { during = boardShows(t, p.a.server); return false }
	p.provider.mu.Unlock()
	turn := func() string {
		t.Helper()
		if got := ask(askedChat, ownToken(p.a), strings.NewReader(claudeBody(10)), nil); got.Code != http.StatusOK {
			t.Fatalf("a turn is answered with %d", got.Code)
		}
		return p.provider.last(t).Token
	}
	if got := turn(); got != "tok-bee" {
		t.Fatalf("calibration: served by %s, want the box's bee", got)
	}
	turn() // the front knows its box now, and this daemon has no part in it
	at := func(board poolBoard) poolSession {
		t.Helper()
		if len(board.Sessions) != 1 {
			t.Fatalf("the board lists %+v, want the one chat", board.Sessions)
		}
		return board.Sessions[0]
	}
	if chat := at(during); chat.AccountID != "bee" || chat.On != "b" || !chat.Live || chat.Orphaned {
		t.Errorf("while its turn runs on bee of b, the board says %+v", chat)
	}
	before, _ := p.a.server.Sessions.Get("claude", askedChat)
	ref := `"sessions":[{"agent_type":"claude","session_id":"` + askedChat + `"}]}`
	for path, body := range map[string]string{"/_subrouter/pool/pin": `{"account_id":"ann",` + ref, "/_subrouter/pool/unpin": `{` + ref, "/_subrouter/pool/prune": `{}`} {
		if out, status := boardAsks(t, p.a.server, path, body); status != http.StatusOK || out.OK != 0 || path != "/_subrouter/pool/prune" && len(out.Errors) != 1 {
			t.Errorf("%s of a chat on a box answers %d %+v, want a refusal", path, status, out)
		}
	}
	if after, _ := p.a.server.Sessions.Get("claude", askedChat); after.Chosen.Why == "" || after.Chosen != before.Chosen {
		t.Errorf("why the chat is there was %+v and is %+v", before.Chosen, after.Chosen)
	}
	board, pools := boardShows(t, p.a.server), map[string]string{}
	for _, row := range board.Rows {
		pools[row.ID] = strings.Join(row.Pools, " ")
	}
	if want := map[string]string{"ann": "local", "bee": "b", "cat": "c"}; !maps.Equal(pools, want) || len(board.Boxes) != 2 {
		t.Errorf("the board has the accounts %v of %d boxes, want %v of 2", pools, len(board.Boxes), want)
	}
	if board.Local.Pins != 0 || board.Boxes[0].Pins != 1 {
		t.Errorf("%d chats here and %d on b, want none and one", board.Local.Pins, board.Boxes[0].Pins)
	}
}

// Found in the check of 2026-12-29: once a box was off the list its chats went on here, and the board still named the box and
// refused to move or release them. One chat has had a turn since, and one has not.
func TestTheBoardLetsGoOfABoxThatIsOffTheList(t *testing.T) {
	p := newPair(t, map[string]string{"ann": usageRolling(0, 150*time.Hour), "abe": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 20*time.Hour)}, nil, nil)
	ask := p.laptop(t)
	turn := func(chat string) string {
		t.Helper()
		if got := ask(chat, ownToken(p.a), strings.NewReader(claudeBody(10)), nil); got.Code != http.StatusOK {
			t.Fatalf("a turn of %s is answered with %d", chat, got.Code)
		}
		return strings.TrimPrefix(p.provider.last(t).Token, "tok-")
	}
	if went, rested := turn("goes-on"), turn("rests"); went != "bee" || rested != "bee" {
		t.Fatalf("calibration: served by %s and %s, want the box's bee", went, rested)
	}
	p.a.server.PeerSet.Take(config.Settings{})
	here := turn("goes-on")
	for _, chat := range boardShows(t, p.a.server).Sessions {
		if chat.On != "" || chat.SessionID == "goes-on" && chat.AccountID != here {
			t.Errorf("b is off the list, %s serves goes-on, and the board says %+v", here, chat)
		}
	}
	const goesOn, rests = `{"agent_type":"claude","session_id":"goes-on"}`, `{"agent_type":"claude","session_id":"rests"}`
	other := map[string]string{"ann": "abe", "abe": "ann"}[here]
	if out, status := boardAsks(t, p.a.server, "/_subrouter/pool/pin", `{"account_id":"`+other+`","sessions":[`+goesOn+`]}`); status != http.StatusOK || out.OK != 1 {
		t.Errorf("a move to %s answers %d %+v", other, status, out)
	}
	if got := turn("goes-on"); got != other {
		t.Errorf("moved from %s to %s, the next turn is on %s", here, other, got)
	}
	if out, status := boardAsks(t, p.a.server, "/_subrouter/pool/unpin", `{"sessions":[`+goesOn+`,`+rests+`]}`); status != http.StatusOK || out.OK != 2 {
		t.Errorf("the release of both answers %d %+v", status, out)
	}
}

// A move that would not hold is refused, and one that holds is made: the next turn is on the account that the board was asked for.
func TestTheBoardMovesAChatOnlyWhereItStays(t *testing.T) {
	setAutoResetForTest(t, AutoResetOff, true)
	d := newAutoResetClaude(t, map[string]*autoResetProfile{pinOnlyID: {week: 5, fable: 5}, "spare": {week: 40, fable: 10}, "third": {week: 60, fable: 60}, "kept": {week: 97, fable: 10, roll: 160 * time.Hour}})
	listPinOnly(d.server, pinOnlyID)
	d.server.AccountReserves = func() map[string]float64 { return map[string]float64{"kept": 0.2} }
	first := d.servedBy("chat")
	other := map[string]string{"spare": "third", "third": "spare"}[first]
	for _, row := range boardShows(t, d.server).Rows {
		if row.Pinnable != (row.ID != pinOnlyID && row.ID != "kept") {
			t.Errorf("%s is offered as a target: %v (%s)", row.ID, row.Pinnable, row.PinRefusal)
		}
	}
	move := func(account, agent, chat string) (poolMutationResponse, int) {
		return boardAsks(t, d.server, "/_subrouter/pool/pin", `{"account_id":"`+account+`","sessions":[{"agent_type":"`+agent+`","session_id":"`+chat+`"}]}`)
	}
	for _, id := range []string{pinOnlyID, "kept"} { // it takes named chats only, and its owner keeps the rest of its week
		if out, status := move(id, "claude", "chat"); status != http.StatusConflict {
			t.Errorf("a move to %s answers %d %+v", id, status, out)
		}
	}
	if out, status := move(other, "claude", "chat"); status != http.StatusOK || out.OK != 1 {
		t.Errorf("a move to %s answers %d %+v", other, status, out)
	}
	if got := d.servedBy("chat"); got != other {
		t.Errorf("moved from %s to %s, the next turn is on %s", first, other, got)
	}
	if _, err := d.server.Sessions.Put("kimi", "k1", "kimi-key", ""); err != nil {
		t.Fatal(err)
	}
	if out, _ := move(other, "kimi", "k1"); out.OK != 0 || len(out.Errors) != 1 {
		t.Errorf("a Kimi chat is moved to a Claude account: %+v", out)
	}
}

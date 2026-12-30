package proxy

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
)

// describedChat is a Claude chat as one box describes it to another.
func describedChat(sessionID, target string) placement {
	header := claudeCodeHeaders()
	header.Set("X-Claude-Code-Session-Id", sessionID)
	header.Set("X-Subrouter-Agent", "claude")
	header.Set("X-Subrouter-Session", sessionID)
	header.Set(remotePoolHopHeader, "1")
	if target != "" {
		header.Set(remotePoolTargetAccountHeader, target)
	}
	return placement{Method: http.MethodPost, URL: (&url.URL{Path: "/v1/messages"}).RequestURI(), Header: header}
}

// asked puts a question to b as a's daemon does.
func (p *pair) asked(t *testing.T, path string, question, answer any) int {
	t.Helper()
	said, err := p.a.server.askPeer(t.Context(), p.a.peer(), path, question)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if answer != nil && json.Unmarshal(said.Body, answer) != nil {
		t.Fatalf("%s: status %d and no answer", path, said.Status)
	}
	return said.Status
}

// The owner, 2026-09-28 (P3): the daemon that has an account decides whether it may take
// work, by one implementation. So a box takes a chat on each account just as it has offered
// it, and an offer alone changes nothing there.
func TestABoxTakesAChatJustWhereItOffersTo(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(100)}, map[string]string{
		"roomy": boxUsage(10), "spent": boxUsage(100), "pinned": boxUsage(10), "ended": boxUsage(10),
		"small": e2eUsage(time.Now(), 5, 4*time.Hour, 98, 30*time.Hour), // it takes a chat or a few
	}, nil, nil)
	p.b.server.AccountRef.pinOnly.Store(&map[string]bool{"pinned": true})
	p.b.server.refuseLogin(accounts.Account{ID: "ended", Provider: accounts.ProviderClaude}, loginRefusal{Kind: loginRevoked})

	take := func(sessionID, target string, crowded bool) int {
		chat := describedChat(sessionID, target)
		chat.Crowded = crowded
		return p.asked(t, placePath, chat, nil)
	}
	offers := func(sessionID string) map[string]accountOffer {
		var answer offerAnswer
		if status := p.asked(t, offerPath, offerQuestion{placement: describedChat(sessionID, ""), Sessions: []string{sessionID}}, &answer); status != http.StatusOK || answer.Session != "" {
			t.Fatalf("asked for an offer: status %d, the chat %q lives there", status, answer.Session)
		}
		out := map[string]accountOffer{}
		for _, offer := range answer.Offers {
			out[offer.ID] = offer
		}
		return out
	}
	for i := range 40 {
		if take("filling-"+strconv.Itoa(i), "small", false) != http.StatusNoContent {
			break
		}
	}
	before := p.b.server.Sessions.All()
	got := offers("asks")
	if len(got) != 5 || got["small"].Standing != budget.Crowded || got["roomy"].Standing != budget.Open {
		t.Fatalf("offers: %+v", got)
	}
	if after := p.b.server.Sessions.All(); len(after) != len(before) {
		t.Errorf("a question left %d sessions where there were %d", len(after), len(before))
	}
	for id, offer := range got {
		for _, crowded := range []bool{false, true} {
			want := offer.Refused == "" && (offer.Standing < budget.Crowded || crowded && offer.Standing == budget.Crowded)
			if status := take("new-"+id+strconv.FormatBool(crowded), id, crowded); (status == http.StatusNoContent) != want {
				t.Errorf("%s was offered as %s %q; told to take a chat, knowing that nobody has room %v, the box answered %d", id, offer.Standing, offer.Refused, crowded, status)
			}
		}
	}

	var answer offerAnswer
	p.asked(t, offerPath, offerQuestion{placement: describedChat("new-roomytrue", ""), Sessions: []string{"nobody", "new-roomytrue"}}, &answer)
	if answer.Session != "new-roomytrue" || answer.Account != "roomy" || !answer.Placed {
		t.Errorf("asked for a chat that has its place there and no answer yet: %+v", answer)
	}
	if got := p.claude(t, p.b.front.URL, "answered", nil); got.status != http.StatusOK {
		t.Fatalf("calibration: %d", got.status)
	}
	answer = offerAnswer{}
	defer p.b.server.ActiveSessions.Begin("claude", "answered")()
	if p.asked(t, offerPath, offerQuestion{placement: describedChat("answered", ""), Sessions: []string{"answered"}}, &answer); answer.Session != "answered" || answer.Placed {
		t.Errorf("asked for a chat that was answered there, and whose next turn runs: %+v", answer)
	}
}

// An account can lack what an offer is worked out from. The box still says what it has, and
// an offer that could not be written would read as a box with no accounts.
func TestEveryKindOfAccountIsOffered(t *testing.T) {
	week, now := int64(7*24*3600), time.Now()
	window := func(name string, used float64, length, left int64) accounts.UsageWindow {
		return accounts.UsageWindow{Name: name, UsedPercent: used, LimitWindowSeconds: length, ResetAfterSeconds: left, ResetAt: now.Add(time.Duration(left) * time.Second)}
	}
	kinds := map[string]struct {
		plan    string
		windows []accounts.UsageWindow
		want    budget.Standing
	}{
		"billed by use":              {"self_serve_business_usage_based", nil, budget.Billed},
		"billed, at its cap":         {"business", []accounts.UsageWindow{{Name: accounts.CodexSpendWindowName, UsedPercent: 100}}, budget.Spent},
		"a free plan":                {"free", []accounts.UsageWindow{window("primary", 10, 30*24*3600, 20*24*3600)}, budget.Open},
		"never read":                 {"", nil, budget.Unread},
		"no weekly window":           {"plus", []accounts.UsageWindow{window("primary", 10, 5*3600, 3600)}, budget.Unread},
		"windows of no length":       {"plus", []accounts.UsageWindow{window("primary", 10, 0, 0)}, budget.Unread},
		"a week that has not begun":  {"plus", []accounts.UsageWindow{window("primary", 0, week, week)}, budget.Open},
		"more than all of it used":   {"plus", []accounts.UsageWindow{window("primary", 130, week, week/2)}, budget.Spent},
		"a week with a second to go": {"plus", []accounts.UsageWindow{window("primary", 10, week, 1)}, budget.Open},
	}
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, nil, nil, []string{"cody@example.com"})
	ref := p.b.server.AccountRef
	for name, kind := range kinds {
		ref.usageStatusMu.Lock()
		read := func(row AccountUsageStatus) AccountUsageStatus {
			if row.Provider == accounts.ProviderCodex {
				row.PlanType, row.Windows, row.UsageFetchedAt = kind.plan, kind.windows, time.Now()
			}
			return row
		}
		for key, good := range ref.lastGoodUsage {
			good.status = read(good.status)
			ref.lastGoodUsage[key] = good
		}
		for i, row := range ref.usageStatusCache {
			ref.usageStatusCache[i] = read(row)
		}
		ref.usageStatusMu.Unlock()
		chat := describedChat("s", "")
		chat.URL = "/backend-api/codex/responses"
		chat.Header.Set("X-Subrouter-Agent", "codex")
		var answer offerAnswer
		if status := p.asked(t, offerPath, offerQuestion{placement: chat}, &answer); status != http.StatusOK || len(answer.Offers) != 1 || answer.Offers[0].Standing != kind.want {
			t.Errorf("%s: status %d, offers %+v; want one that is %s", name, status, answer.Offers, kind.want)
		}
	}
}

// While an update goes round, and longer, two machines of different builds decide about one chat. So each build reads what a laptop of
// 2026-12-29 asks and what a box of that day answers. With one name changed a laptop takes for free what the box refuses, and after two
// refusals its chat goes to a worse place.
func TestAnOfferIsReadByAnotherBuild(t *testing.T) {
	var asked, wantAsked offerQuestion
	wantAsked.placement = placement{Method: "POST", URL: "/v1/messages", Header: http.Header{"X-Subrouter-Session": {"s1"}}, Crowded: true}
	wantAsked.Sessions, wantAsked.Served = []string{"s1"}, "s1"
	if err := json.Unmarshal([]byte(`{"method":"POST","url":"/v1/messages","header":{"X-Subrouter-Session":["s1"]},"crowded":true,"sessions":["s1"],"served":"s1"}`), &asked); err != nil || !reflect.DeepEqual(asked, wantAsked) {
		t.Errorf("a laptop's question is read as %+v (%v), want %+v", asked, err, wantAsked)
	}
	at := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var said, wantSaid offerAnswer
	wantSaid.whoseAnswer = whoseAnswer{Session: "s1", Account: "a", Idle: time.Minute, Placed: true}
	wantSaid.Counted = []string{"claude:s2"}
	wantSaid.Offers = []accountOffer{{Refused: selectacct.VerdictAtCap, Sheds: 2, Offer: budget.Offer{ID: "a", Standing: budget.Crowded, Claim: true, Loss: budget.Loss{Share: 0.5, At: at, Expiry: true, StartBy: at}, Room: 0.25, Sessions: 3, Most: 4, Times: 2, First: true, Last: true}}}
	if err := json.Unmarshal([]byte(`{"session":"s1","account":"a","idle":60000000000,"placed":true,"arrivals":["claude:s2"],"offers":[{"id":"a","standing":"crowded","claim":true,
		"loss":{"share":0.5,"at":"2026-12-29T18:00:00Z","expiry":true,"start_by":"2026-12-29T18:00:00Z"},"room":0.25,"sessions":3,"most":4,"times":2,"first":true,"last":true,"refused":"at_cap","sheds":2}]}`), &said); err != nil || !reflect.DeepEqual(said, wantSaid) {
		t.Errorf("a box's answer is read as %+v (%v), want %+v", said, err, wantSaid)
	}
}

// The owner, 2026-09-28 (P3, P7): the best across everything that a daemon can see, and
// each account judged by its own daemon. So a daemon that asks the others chooses as one
// daemon with all the accounts would, with chats that begin and end and accounts that fill.
// Nothing else of this package holds that an account counts as good where nobody keeps a record of refusals (loginBook.of).
func TestWhoAsksTheBoxesChoosesAsOneThatKnowsAll(t *testing.T) {
	const provider = accounts.ProviderClaude
	compared, full, other, ways := 0, 0, 0, map[budget.Standing]int{}
	rules := config.InForce()
	defer config.Enforce(*rules)
	extra := *rules
	extra.PayWhenPlansAreSpent = "extra_usage"
	config.Enforce(extra)
	for seed := range uint64(40) {
		draw, now := rand.New(rand.NewPCG(seed, 18)), time.Now()
		var all []accounts.Account
		var scores []selectacct.Score
		var seats []string
		goLast := map[string]bool{}
		for i := range 4 + draw.IntN(16) {
			goLast[fmt.Sprintf("a%02d", i)] = draw.IntN(4) == 0
			used, short := draw.Float64(), draw.Float64()*0.6
			if draw.IntN(5) == 0 {
				used = float64(draw.IntN(2)) // a full week, or a spent one
			}
			gone := int(seed % 4) // what nobody has: nothing, a plan, credits either, and a seat either
			if gone > 0 {
				used = 1
			}
			score := selectacct.Score{AccountID: fmt.Sprintf("a%02d", i), Provider: provider, Fresh: true, Headroom: min(1-used, 1-short), ShortHeadroom: 1 - short,
				WeeklyHeadroom: 1 - used, WeeklyRemaining: 1 - used, WeeklyResetAt: now.Add(time.Duration(1+draw.IntN(160)) * time.Hour),
				ShortWindowSeconds: 5 * 3600, ShortResetAfterSeconds: int64(draw.IntN(5 * 3600))}
			account := accounts.Account{ID: score.AccountID, Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "t"}
			switch kind := draw.IntN(8); { // beside the plans what comes after them (budget.Standing)
			case kind == 0 && gone > 1, kind == 2 && gone > 2:
			case kind == 0:
				score.Headroom, score.WeeklyHeadroom, score.WeeklyRemaining, score.Credits = 0, 0, 0, true
			case kind == 1:
				score = selectacct.Score{AccountID: score.AccountID, Provider: provider, Headroom: 0.01, ShortHeadroom: 0.01, MissingModelSupport: selectacct.ModelSupportUnknown}
				account.AuthMode = accounts.AuthModeAPIKey
			case kind == 3:
				score.Headroom, score.WeeklyHeadroom, score.WeeklyRemaining, score.Extra = 0, 0, 0, true
			case kind == 2:
				score = selectacct.Score{AccountID: score.AccountID, Provider: provider, Fresh: true, Headroom: 1, ShortHeadroom: 1, WeeklyOnly: true}
				seats = append(seats, score.AccountID)
			}
			scores, all = append(scores, score), append(all, account)
		}
		budgets, live, on := budgetsOf(scores, now), map[string]int{}, map[string]string{}
		for _, seat := range seats {
			budgets[selectacct.ScoreKey(provider, seat)] = &budget.Account{ID: seat, Billed: true, Meters: []budget.Meter{{Size: 1, Left: 1}}}
		}
		knows := func(which func(i int) bool) (selectacct.Scheduler, []accounts.Account) {
			var its []selectacct.Score
			var held []accounts.Account
			for i := range all {
				if which(i) {
					its, held = append(its, scores[i]), append(held, all[i])
				}
			}
			return selectacct.NewScheduler(its).WithBudgets(budgets).WithLiveSessionCounts(live).WithLast(goLast), held
		}
		var server Server
		boxes := []*RemotePool{boxOf(config.Box{Address: "http://b0.invalid"}), boxOf(config.Box{Address: "http://b1.invalid"}), boxOf(config.Box{Address: "http://b2.invalid"})}
		for range 150 {
			chat := fmt.Sprint("s", draw.IntN(120))
			if was := on[chat]; was != "" { // it ends, and begins anew somewhere
				live[was]--
				delete(on, chat)
			}
			one, everything := knows(func(int) bool { return true })
			best, err := one.Pick(SchedulerAccounts(everything))
			if err != nil {
				t.Fatal(err)
			}
			way := server.offerOf(one, all[slices.IndexFunc(all, func(a accounts.Account) bool { return a.ID == best.ID })], now).way()
			if ways[way]++; way == budget.Spent {
				continue
			}
			here := draw.IntN(3)
			r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil) // of an agent elsewhere
			ranking := server.newCrossPoolRanking(r, provider, "", newRemotePoolTurn(r.Context()))
			for b, peer := range boxes {
				if b == here {
					continue
				}
				its, held := knows(func(i int) bool { return i%3 == b })
				offers, _ := server.offers(its, held, "")
				wire, err := json.Marshal(offerAnswer{Offers: offers})
				heard := heardBox{peer: peer, is: answered, at: now}
				if err != nil || json.Unmarshal(wire, &heard.offerAnswer) != nil {
					t.Fatalf("over the wire: %v %s", err, wire)
				}
				ranking.turn.heard[ranking.model()] = append(ranking.turn.heard[ranking.model()], heard)
			}
			own, held := knows(func(i int) bool { return i%3 == here })
			got, _, err := ranking.place(own, held)
			if err != nil {
				t.Fatal(err)
			}
			if compared++; got.winner() != best.ID {
				at := time.Now()
				if x, y := one.Offer(best, at), one.Offer(schedulerAccount(all[slices.IndexFunc(all, func(a accounts.Account) bool { return a.ID == got.winner() })]), at); budget.Compare(x, y, at) != 0 {
					t.Fatalf("seed %d: whoever asks chooses %s (%s), and one that knows all %s (%s)", seed, got.winner(), y.Why(at), best.ID, x.Why(at))
				}
				other++ // as good, and the daemons do not order those alike
			}
			if one.Offer(best, time.Now()).Standing != budget.Open {
				full++
			}
			key := selectacct.ScoreKey(provider, got.winner())
			live[key]++
			on[chat] = key
		}
	}
	for _, way := range []budget.Standing{budget.Crowded, budget.Credits, budget.Billed, budget.Paid} {
		if ways[way] < 20 {
			t.Errorf("the choice fell on %s %d times: the test is blind there", way, ways[way])
		}
	}
	if full < 500 || other > compared/50 {
		t.Errorf("of %d choices %d were made with nobody open and %d went to another account that is as good", compared, full, other)
	}
	t.Logf("%d choices, %d of them with nobody open, %d to another account that is as good", compared, full, other)
}

// A chat got its place on the box, and the box fell silent before anybody answered it there.
// It has no cache to wait for. Seen on 2026-12-27 on a machine cut off from one router, where
// such a chat waited until its client gave up.
func TestAChatThatNobodyHasAnsweredWaitsForNoCache(t *testing.T) {
	l := newLaptopAndBox(t, map[string]string{"ann": usageRolling(0, 150*time.Hour)}, map[string]string{"bee": usageRolling(0, 40*time.Hour)}, nil, nil)
	if got := l.claude(t, l.home, "answered", nil); got.status != http.StatusOK || l.lastOn(t) != "tok-bee" {
		t.Fatalf("calibration: status %d on %s", got.status, l.lastOn(t))
	}
	l.a.peer().delegations.set("claude:placed", time.Now(), time.Hour, "bee", "b") // as after its first turn was sent there
	for _, listener := range []*httptest.Server{l.b.front, l.b.back} {
		listener.CloseClientConnections()
		listener.Close()
	}
	if got := l.claude(t, l.home, "placed", nil); got.status != http.StatusOK || l.lastOn(t) != "tok-ann" {
		t.Errorf("the chat that was only placed: status %d on %s\n%s", got.status, l.lastOn(t), l.a.logs)
	}
	if got := l.claude(t, l.home, "answered", http.Header{"X-Subrouter-No-Retry": {"1"}}); got.status == http.StatusOK {
		t.Errorf("the chat that has its cache on the box went to %s", l.lastOn(t))
	}
}

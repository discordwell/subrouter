package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// openAIPages answers the usage page of each account by its workspace.
type openAIPages struct {
	mu     sync.Mutex
	used   map[string]float64 // of the week, by email; below zero the page fails
	slow   map[string]time.Duration
	rolls  map[string]time.Time // when the week ends, far ahead without one
	refuse string               // the login that OpenAI no longer lets in
}

func (p *openAIPages) set(email string, used float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.used[email] = used
}

// change is for what a page that is being read may meet.
func (p *openAIPages) change(what func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	what()
}

func (p *openAIPages) RoundTrip(req *http.Request) (*http.Response, error) {
	email := strings.TrimPrefix(req.Header.Get("ChatGPT-Account-ID"), "workspace:")
	p.mu.Lock()
	used, slow, rolls, refused := p.used[email], p.slow[email], p.rolls[email], p.refuse == email
	p.mu.Unlock()
	if rolls.IsZero() {
		rolls = time.Now().Add(300000 * time.Second)
	}
	answer := &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}}, Request: req,
		Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"plan_type":"plus","rate_limit_reset_credits":{"available_count":3},"rate_limit":{"allowed":true,"limit_reached":%v,"primary_window":{"used_percent":%v,"limit_window_seconds":604800,"reset_after_seconds":%d,"reset_at":%d}}}`,
			used >= 100, used, int(time.Until(rolls).Seconds()), rolls.Unix())))}
	select {
	case <-time.After(slow):
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	if used < 0 {
		answer.StatusCode, answer.Status, answer.Body = 500, "500 Internal Server Error", io.NopCloser(strings.NewReader("{}"))
	}
	if refused {
		answer.StatusCode, answer.Status, answer.Body = 403, "403 Forbidden", io.NopCloser(strings.NewReader("{}"))
	}
	return answer, nil
}

func codexDaemon(t *testing.T, pages *openAIPages) Server {
	t.Setenv("HOME", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	for email := range pages.used {
		if err := store.SaveStored(proxyStoredOAuthAccount(email, "live-"+email, time.Now().Add(240*time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	ref := NewAccountRef(store, storedPoolAccounts(t, store), &http.Client{Transport: pages})
	ref.claudeStore.Dir = t.TempDir()
	return Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), UsageScoreTTL: 30 * time.Second}
}

// withChats is s with all that a turn needs, for newChat.
func (s Server) withChats(t *testing.T) Server {
	s.Sessions, s.ActiveSessions, s.Lifecycle, s.MaxBodyBytes = newTestSessionStore(t), NewActiveSessions(), NewLifecycle(), 1<<20
	s.CodexUpstream = mustURL(t, "https://chatgpt.com/backend-api/codex")
	s.Front = s.NewFront(t.Context())
	go s.Front.Run()
	return s
}

func (s Server) usagePage(t *testing.T, question string) map[string]AccountUsageStatus {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleUsageStatus(rec, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status?"+question, nil))
	var rows []AccountUsageStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	out := map[string]AccountUsageStatus{}
	for _, row := range rows {
		out[row.ID] = row
	}
	return out
}

// newChat is the first turn of a chat with Codex: the account that serves it, and how long the
// agent waits for the answer.
func (s Server) newChat(t *testing.T, id string) (servedBy string, waited time.Duration) {
	t.Helper()
	s.Transport = proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		servedBy = strings.TrimPrefix(req.Header.Get("ChatGPT-Account-ID"), "workspace:")
		answer := httptest.NewRecorder()
		codexEgressWriteCompleted(answer, "here")
		return answer.Result(), nil
	})
	turn := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/responses", strings.NewReader(`{"model":"gpt-6-astra","session_id":"`+id+`","input":[]}`))
	turn.Header.Set("Content-Type", "application/json")
	turn.RemoteAddr = "127.0.0.1:1"
	rec, sent := httptest.NewRecorder(), time.Now()
	s.Handler().ServeHTTP(rec, turn)
	if rec.Code != http.StatusOK || servedBy == "" {
		t.Fatalf("the chat %s got %d %s", id, rec.Code, rec.Body)
	}
	return servedBy, time.Since(sent)
}

// A provider's page that takes six seconds is read all the same: soon after somebody else has
// emptied an account, new chats go elsewhere, and none of them waits for the page. On 2026-12-29
// every reading had the five seconds of a round that scores, so nobody ever heard of it, and 19 of
// 20 new chats went to the spent account.
func TestNewChatsGoByAPageThatIsSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const first, other, pageTakes = "first@example.com", "other@example.com", 6 * time.Second
		pages := &openAIPages{used: map[string]float64{first: 60, other: 10}, slow: map[string]time.Duration{}}
		s := codexDaemon(t, pages).withChats(t)
		s.usagePage(t, "")
		if account, _ := s.newChat(t, "before"); account != first {
			t.Fatalf("a new chat goes to %s, and %s has less left to empty", account, first)
		}
		time.Sleep(usageWindowsTTL)
		pages.change(func() { pages.used[first], pages.slow[first] = 100, pageTakes })
		spent := time.Now()
		for i := range 20 {
			account, waited := s.newChat(t, fmt.Sprint("chat-", i))
			if waited >= pageTakes {
				t.Errorf("chat %d waited %s for its answer", i, waited)
			}
			if since := time.Since(spent); since > time.Minute && account != other {
				t.Errorf("%s after the account was spent, chat %d goes there", since, i)
			}
			time.Sleep(15 * time.Second)
		}
		if row := s.usagePage(t, "")[first]; len(row.Windows) == 0 || row.Windows[0].UsedPercent != 100 {
			t.Errorf("the page has %+v for the spent account, and its provider says 100%%", row.Windows)
		}
		// After a saved reset was used, the next chat waits until the accounts are read.
		time.Sleep(usageWindowsTTL)
		s.SchedulerRef.SetUpdatedAt(time.Time{})
		if account, waited := s.newChat(t, "after a reset"); account != other || waited >= pageTakes {
			t.Errorf("the chat that waits for a round goes to %s after %s", account, waited)
		}
		drainUsageWindowFlights()
	})
}

// An update a minute after a reading asks nobody anew, and the page still has the plan and the
// saved resets, which came with that reading.
func TestTheNextWorkerShowsAllThatTheLastReadingSaid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a = "a@example.com"
		pages := &openAIPages{used: map[string]float64{a: 40}}
		s := codexDaemon(t, pages)
		before := s.usagePage(t, "")[a]
		time.Sleep(time.Minute)
		next := s
		next.AccountRef = NewAccountRef(s.AccountRef.store, storedPoolAccounts(t, s.AccountRef.store), &http.Client{Transport: pages})
		next.AccountRef.claudeStore = s.AccountRef.claudeStore
		pages.set(a, -1)
		for range 2 { // what the worker before it saved, and the first round of its own
			row := next.usagePage(t, "")[a]
			if row.PlanType != "plus" || row.ComplimentaryReset == nil || *row.ComplimentaryReset.Remaining != 3 || !row.UsageFetchedAt.Equal(before.UsageFetchedAt) {
				t.Fatalf("after the update: plan %q, resets %+v, read at %s; before it plus, 3 and %s", row.PlanType, row.ComplimentaryReset, row.UsageFetchedAt, before.UsageFetchedAt)
			}
			time.Sleep(usageStatusCacheTTL + time.Second)
		}
	})
}

// Whoever presses refresh while a provider's page fails sees when the figures are from, and
// after a quarter of an hour none. Each press dated the last reading two minutes back, so it
// never grew old.
func TestARefreshThatFailsMakesNoReadingYounger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a = "a@example.com"
		pages := &openAIPages{used: map[string]float64{a: 40}}
		s := codexDaemon(t, pages)
		read := time.Now()
		if row := s.usagePage(t, "refresh=1")[a]; len(row.Windows) != 1 {
			t.Fatalf("no reading: %+v", row)
		}
		pages.set(a, -1)
		for range 20 {
			time.Sleep(time.Minute)
			row := s.usagePage(t, "refresh=1")[a]
			if age := time.Since(read); age <= usageStatusLastGoodTTL && (len(row.Windows) == 0 || !row.UsageFetchedAt.Equal(read)) || age > usageStatusLastGoodTTL && len(row.Windows) > 0 {
				t.Fatalf("%s after the reading the page shows %d meters, read %s ago", age, len(row.Windows), time.Since(row.UsageFetchedAt))
			}
		}
	})
}

// A provider takes 20 seconds over its page. Whoever looks gets the last figures before that, and
// the next look has the new ones.
func TestWhoLooksWaitsNoLongerThanBeforeForASlowPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a, pageTakes = "a@example.com", 20 * time.Second
		pages := &openAIPages{used: map[string]float64{a: 40}, slow: map[string]time.Duration{}}
		s := codexDaemon(t, pages)
		s.AccountRef.client.Timeout = 15 * time.Second // as serve has it
		s.usagePage(t, "")
		time.Sleep(usageWindowsTTL)
		pages.change(func() { pages.used[a], pages.slow[a] = 70, pageTakes })
		for look, used := range []float64{40, 70} {
			asked := time.Now()
			row := s.usagePage(t, "")[a]
			if waited := time.Since(asked); waited >= pageTakes || len(row.Windows) != 1 || row.Windows[0].UsedPercent != used {
				t.Errorf("look %d has %+v after %s, want %v%% used", look+1, row.Windows, waited, used)
			}
			time.Sleep(usageStatusCacheTTL)
		}
	})
}

// A round that places chats read the account since somebody last looked, and now the page fails.
// What is shown is the newer reading.
func TestThePageShowsTheNewestReadingWhileTheProviderFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a = "a@example.com"
		pages := &openAIPages{used: map[string]float64{a: 40}}
		s := codexDaemon(t, pages)
		s.usagePage(t, "")
		s.AccountRef.InvalidateUsageStatusCache()
		time.Sleep(3 * time.Minute)
		pages.set(a, 70)
		s.SchedulerRef.SetUpdatedAt(time.Time{})
		s.refreshUsageScoresIfStale(context.Background())
		pages.set(a, -1)
		time.Sleep(3 * time.Minute)
		if row := s.usagePage(t, "")[a]; len(row.Windows) != 1 || row.Windows[0].UsedPercent != 70 {
			t.Fatalf("the page shows %+v, and the last reading said 70%%", row.Windows)
		}
	})
}

// A scoring round takes one account from the cache and waits for another. Meanwhile the first
// is refused a turn, and somebody looks at the page, which reads it anew. The round publishes
// first, and what it knows of that account is older.
func TestAnOlderReadingReplacesNoNewerOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a, b = "a@example.com", "b@example.com"
		pages := &openAIPages{used: map[string]float64{a: 40, b: 10}, slow: map[string]time.Duration{}}
		s := codexDaemon(t, pages)
		s.SchedulerRef.SetUpdatedAt(time.Time{})
		s.refreshUsageScoresIfStale(context.Background())
		s.AccountRef.forgetUsageWindows(s.AccountRef.credentialSnapshot(accounts.ProviderCodex, b))
		pages.slow[b] = 4 * time.Second
		time.Sleep(time.Minute)
		round := make(chan struct{})
		go func() {
			defer close(round)
			s.refreshUsageScoresIfStale(context.Background())
		}()
		time.Sleep(time.Second)
		pages.set(a, 100)
		s.SchedulerRef.MarkExhaustedUntil(accounts.ProviderCodex, a, "", time.Now().Add(time.Minute))
		pages.slow[b] = 0
		s.usagePage(t, "")
		<-round
		if s.SchedulerRef.Get().UsableForNewSession(accounts.ProviderCodex, a) {
			t.Fatal("the account is spent, as the last reading says, and gets the next chat")
		}
		time.Sleep(2 * time.Minute)
		if s.SchedulerRef.Get().UsableForNewSession(accounts.ProviderCodex, a) {
			t.Fatal("the account is spent, as the last reading says, and gets the next chat once the refusal's minute is over")
		}
	})
}

// Whoever looks at a spent account just after its week has rolled sees the new week, though the
// last reading is a minute old and would do for another.
func TestTheFirstLookAfterARollShowsTheNewWeek(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a = "a@example.com"
		rolls := time.Now().Add(usageWindowsTTL / 2)
		pages := &openAIPages{used: map[string]float64{a: 100}, rolls: map[string]time.Time{a: rolls}}
		s := codexDaemon(t, pages)
		s.usagePage(t, "")
		time.Sleep(time.Until(rolls) + 2*time.Second)
		pages.change(func() { pages.used[a], pages.rolls[a] = 3, rolls.Add(7*24*time.Hour) })
		if row := s.usagePage(t, "")[a]; len(row.Windows) == 0 || row.Windows[0].UsedPercent != 3 {
			t.Errorf("after the roll the page still has %+v", row.Windows)
		}
	})
}

// While somebody's look at the page waits for one slow account, OpenAI refuses the login of
// another. What the look had read of that one before is older than the refusal, and brings it no
// new chat when the look ends.
func TestAnOlderReadingOpensNoRefusedLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const refused, slow, open = "refused@example.com", "slow@example.com", "open@example.com"
		pages := &openAIPages{used: map[string]float64{refused: 60, slow: 10, open: 10}, slow: map[string]time.Duration{}}
		s := codexDaemon(t, pages).withChats(t)
		s.usagePage(t, "")
		if account, _ := s.newChat(t, "before"); account != refused {
			t.Fatalf("a new chat goes to %s, and %s has less left to empty", account, refused)
		}
		time.Sleep(usageWindowsTTL - time.Second)
		s.AccountRef.forgetUsageWindows(s.AccountRef.credentialSnapshot(accounts.ProviderCodex, slow))
		pages.change(func() { pages.slow[slow] = 2 * ScoreSweepTimeout })
		look := make(chan struct{})
		go func() {
			defer close(look)
			s.usagePage(t, "")
		}()
		time.Sleep(2 * time.Second)
		pages.change(func() { pages.refuse = refused })
		s.refreshUsageScoresIfStale(context.Background())
		<-look
		if account, _ := s.newChat(t, "after"); account == refused {
			t.Error("the new chat goes to the login that OpenAI refuses")
		}
		s.Lifecycle.WaitBackground(t.Context())
	})
}

// Found when lanes were joined on 2026-12-29: a look at the usage page asked the scheduler while it held the readings, the
// scheduler asks for the logins that are out, and so for the accounts, while it holds itself, and a renewed login holds the
// accounts while it takes over its reading. With one dead login on the machine the three could wait for each other for good.
func TestALookARenewalAndATurnAtItsLimitDoNotWaitForEachOther(t *testing.T) {
	ref := cacheTestAccountRef(t, clockUsageTransport{})
	login := func(id string, n int) accounts.Account {
		return accounts.Account{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: fmt.Sprint(id, n), CredentialVersion: fmt.Sprint(id, n)}
	}
	ref.accounts = []accounts.Account{login("a", 0), login("b", 0), login("dead", 0)}
	server := Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "a", Headroom: 1, ShortHeadroom: 1}, {AccountID: "b", Headroom: 1, ShortHeadroom: 1}}))}.normalized()
	server.refuseLogin(login("dead", 0), loginRefusal{Kind: loginDenied})
	ref.usageWindows = map[string]usageWindowsEntry{"a\x00codex": {at: time.Now()}, "b\x00codex": {at: time.Now()}}
	var all sync.WaitGroup
	for _, act := range []func(n int){
		func(int) { server.outdateReadings(time.Now()) },
		func(int) {
			server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderCodex, "a", "", time.Now().Add(time.Hour))
		},
		func(int) { server.SchedulerRef.Get() },
		func(n int) { ref.replace(login("b", n)) },
	} {
		for range 2 {
			all.Go(func() {
				for n := range 20_000 {
					act(n)
				}
			})
		}
	}
	over := make(chan struct{})
	go func() { all.Wait(); close(over) }()
	select {
	case <-over:
	case <-time.After(20 * time.Second):
		t.Fatal("they wait for each other for good")
	}
}

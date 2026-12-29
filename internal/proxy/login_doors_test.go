package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// loginDoors is a daemon with the Claude logins a and b, a the better place, and a made-up Anthropic that answers a's turns
// and renewals as the test says.
type loginDoors struct {
	t             *testing.T
	ref           *AccountRef
	turn, renewal func() (int, string) // what a's next turn and its next renewal are answered
	renewals      int
	server        Server
	daemon        *httptest.Server
}

func newLoginDoors(t *testing.T) *loginDoors {
	isolateFromSecurityBinary(t)
	d := &loginDoors{t: t, ref: uncheckedCredentialPoolOf(t, "a", "b")}
	works := func() (int, string) { return http.StatusOK, `{"id":"msg","type":"message","content":[]}` }
	d.turn = works
	usage := d.ref.client.Transport
	d.ref.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/oauth/token") {
			return usage.RoundTrip(r)
		}
		d.renewals++
		status, body := d.renewal()
		return &http.Response{StatusCode: status, Status: fmt.Sprint(status, " ", http.StatusText(status)), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body := works()
		if strings.HasSuffix(r.Header.Get("Authorization"), "-a") && !controlPlanePath(r.URL.Path) {
			status, body = d.turn()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(anthropic.Close)
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	d.server = Server{ClaudeUpstream: mustURL(t, anthropic.URL), Sessions: sessions, UsageScoreTTL: time.Hour, MaxBodyBytes: 1 << 20, IdentityAccountID: "a", IdentityPinRequired: true}
	d.start()
	return d
}

// start is the daemon after a restart: what it knows it has from the disk.
func (d *loginDoors) start() {
	if d.daemon != nil {
		d.daemon.Close()
	}
	accountsHere, err := d.ref.claudeStore.ListAccounts(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	d.ref = &AccountRef{accounts: accountsHere, store: d.ref.store, claudeStore: d.ref.claudeStore, client: d.ref.client}
	d.server.AccountRef = d.ref
	d.server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{claudeScore("a", 0.9, 0.9), claudeScore("b", 0.3, 0.9)}))
	d.server.SchedulerRef.SetUpdatedAt(time.Now())
	d.daemon = httptest.NewServer(d.server.Handler())
	d.t.Cleanup(d.daemon.Close)
}

func (d *loginDoors) asks(method, path string, header http.Header) (*http.Response, string) {
	request, _ := http.NewRequest(method, d.daemon.URL+path, strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
	request.Header = header
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		d.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

// says is what each door says of a's login: whether it works.
func (d *loginDoors) says() map[string]bool {
	d.t.Helper()
	chat := func(header http.Header) (*http.Response, string) {
		header.Set("X-Subrouter-Agent", "claude")
		header.Set("X-Subrouter-Session", fmt.Sprint("s", time.Now().UnixNano()))
		return d.asks(http.MethodPost, "/v1/messages", header)
	}
	pinned, _ := chat(http.Header{"X-Subrouter-Account-Id": {"a"}})
	fresh, _ := chat(http.Header{})
	d.ref.InvalidateUsageStatusCache()
	var rows []AccountUsageStatus
	if _, page := d.asks(http.MethodGet, "/_subrouter/usage-status", http.Header{}); json.Unmarshal([]byte(page), &rows) != nil || len(rows) != 2 {
		d.t.Fatalf("the page is %s", page)
	}
	row := rows[0]
	var peers PeersUsageStatus
	if _, page := d.asks(http.MethodGet, PeersUsageStatusPath, http.Header{}); json.Unmarshal([]byte(page), &peers) != nil {
		d.t.Fatalf("the needs are %s", page)
	}
	needed := false
	for _, need := range peers.Needs {
		needed = needed || need.Kind == "login" && need.About == "a"
	}
	return map[string]bool{
		"a turn on it": pinned.StatusCode == http.StatusOK,
		"the choice":   fresh.Header.Get(subrouterAccountHeader) == "a",
		"the page":     row.AuthValid && row.RevokedSince.IsZero() && row.LoginUnusable == "" && row.Error == "",
		"the needs":    !needed,
		"health":       d.server.ControlPlaneIdentityStatus(d.t.Context()).State == identityPinned,
	}
}

func (d *loginDoors) all(when string, works bool) {
	d.t.Helper()
	for door, says := range d.says() {
		if says != works {
			d.t.Errorf("%s: %s says that the login works: %t", when, door, says)
		}
	}
}

// signsIn is a person who signs in anew with a command, in another process.
func (d *loginDoors) signsIn() {
	d.t.Helper()
	if err := d.ref.claudeStore.ImportProfileCredential("a", agentclaude.CredentialInfo{AccessToken: "new-a", RefreshToken: "renews-a", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.ref.Reload(); err != nil {
		d.t.Fatal(err)
	}
}

// Whoever asks whether a login works gets one answer: a turn on it, the choice for a new chat, the page that sr status shows,
// the line that calls a person, and health. Six records said it before 2026-12-29, and each door asked others of them.
func TestEveryDoorSaysTheSameOfALogin(t *testing.T) {
	refused := func(status int, body string) func() (int, string) {
		return func() (int, string) { return status, body }
	}
	t.Run("the provider refuses it once and takes it again", func(t *testing.T) {
		d := newLoginDoors(t)
		works := d.turn
		d.turn = refused(http.StatusUnauthorized, anthropicRevokedBodyWithID)
		d.all("refused", false)
		// This one is answered whoever asks.
		if hello, _ := d.asks(http.MethodGet, "/api/hello", http.Header{"X-Subrouter-Agent": {"claude"}, "X-Subrouter-Account-Id": {"a"}}); hello.StatusCode != http.StatusOK {
			t.Fatalf("hello got %d", hello.StatusCode)
		}
		if state := d.server.ControlPlaneIdentityStatus(t.Context()).State; state != identityDead {
			t.Errorf("after a hello health says %q", state)
		}
		d.turn = works
		d.all("taken again", true)
	})
	t.Run("Claude Code signs in beside the daemon", func(t *testing.T) {
		d := newLoginDoors(t)
		d.renewal = refused(http.StatusBadRequest, `{"error":"invalid_grant"}`)
		folder := d.ref.claudeStore.ClaudeConfigDir("a")
		writeClaudeCredential(t, folder, agentclaude.CredentialInfo{AccessToken: "old-a", RefreshToken: "ref-a", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()})
		d.start()
		d.all("refused", false)
		writeClaudeCredential(t, folder, agentclaude.CredentialInfo{AccessToken: "new-a", RefreshToken: "renews-a", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()})
		d.all("signed in", true)
	})
	t.Run("its renewal is refused after the client has gone", func(t *testing.T) {
		d := newLoginDoors(t)
		sent, gone := make(chan bool, 1), make(chan bool)
		d.renewal = func() (int, string) {
			sent <- true
			<-gone
			return http.StatusBadRequest, `{"error":"invalid_grant"}`
		}
		writeClaudeCredential(t, d.ref.claudeStore.ClaudeConfigDir("a"), agentclaude.CredentialInfo{AccessToken: "old-a", RefreshToken: "ref-a", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()})
		d.start()
		ctx, leave := context.WithCancel(t.Context())
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, d.daemon.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
		request.Header = http.Header{"X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"left"}, "X-Subrouter-Account-Id": {"a"}}
		left := make(chan bool)
		go func() {
			_, _ = http.DefaultClient.Do(request)
			close(left)
		}()
		<-sent
		leave()
		<-left
		close(gone)
		d.all("refused", false)
		if d.renewals != 1 {
			t.Errorf("the refresh token was sent %d times, want once", d.renewals)
		}
	})
	t.Run("its renewal is refused", func(t *testing.T) {
		d := newLoginDoors(t)
		d.renewal = refused(http.StatusBadRequest, `{"error":"invalid_grant"}`)
		writeClaudeCredential(t, d.ref.claudeStore.ClaudeConfigDir("a"), agentclaude.CredentialInfo{AccessToken: "old-a", RefreshToken: "ref-a", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()})
		d.start()
		d.all("refused", false)
		d.start()
		d.all("after a restart", false)
		if d.renewals != 1 {
			t.Errorf("the refresh token was sent %d times, want once", d.renewals)
		}
		d.signsIn()
		d.all("signed in anew", true)
		d.start()
		d.all("signed in anew, after a restart", true)
	})
}

// The provider refuses a turn in words that are not final. The account is tried again after an hour, and that says nothing about
// its login: until an answer does, a refused turn, the page and the needs go on saying so. The page fell silent after the hour.
func TestARefusalStandsWhenTheAccountIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		one := accounts.Account{ID: "one", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
		server := Server{AccountRef: &AccountRef{accounts: []accounts.Account{one}, store: accounts.CodexStore{Dir: t.TempDir()}},
			SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{claudeScore("one", 0.9, 0.9)}))}.normalized()
		says := func(when string, refused, tried bool) {
			t.Helper()
			page := server.withLogins([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: "one", Provider: one.Provider, AuthMode: one.AuthMode, AuthChecked: true, AuthValid: true}}})
			if _, stands := server.refusedLogin(one); stands != refused || (page[0].LoginUnusable != "") != refused || (len(needsOf(page, nil, time.Now())) == 1) != refused {
				t.Errorf("%s: a turn says refused %t, the page %q, the needs %v", when, stands, page[0].LoginUnusable, needsOf(page, nil, time.Now()))
			}
			if out := server.scheduler().Exhausted(one.Provider, one.ID); out == tried {
				t.Errorf("%s: the account is out: %t", when, out)
			}
		}
		server.markAccountExhaustedCredentialForAccount(one)
		says("at once", true, false)
		time.Sleep(credentialExhaustionTTL + time.Second)
		says("an hour later", true, true)
		server.AccountRef.hearLogin(one, nil, time.Now().Add(-credentialExhaustionTTL-time.Minute))
		says("after a good answer from before", true, true)
		server.AccountRef.hearLogin(one, nil, time.Now())
		says("after a good answer", false, true)
		// The usage page reads well for a login whose turns the organization refuses.
		server.markPersistentAuthorizationDenial(one)
		time.Sleep(time.Second)
		server.AccountRef.hearLogin(one, nil, time.Now())
		if _, stands := server.refusedLogin(one); !stands {
			t.Error("a usage page ended the refusal of turns")
		}
	})
}

// A renewal that somebody forces is refused, and the access token is good for days more. The account is left alone for an hour,
// and then it serves until its token ends. Its refresh token does not go out again.
func TestALoginServesUntilItsAccessTokenEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("CODEX_HOME", t.TempDir())
		store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}
		if err := store.SaveStored(proxyStoredOAuthAccount("work@example.com", "good", time.Now().Add(4*24*time.Hour))); err != nil {
			t.Fatal(err)
		}
		sent := 0
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent++
			return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"refresh_token_reused","message":"refresh token reused"}}`)), Request: r}, nil
		})}
		ref, err := OpenAccountRef(store, agentclaude.Store{Dir: t.TempDir()}, client)
		if err != nil {
			t.Fatal(err)
		}
		server := Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}.normalized()
		one := ref.All()[0]
		ref.Statuses(t.Context(), true)
		if !server.scheduler().Exhausted(one.Provider, one.ID) {
			t.Error("a refused renewal does not leave the account alone")
		}
		time.Sleep(credentialExhaustionTTL + time.Second)
		if _, err := ref.Refresh(t.Context(), one); err != nil || server.scheduler().Exhausted(one.Provider, one.ID) {
			t.Errorf("the account is out though its token is good: %v", err)
		}
		time.Sleep(5 * 24 * time.Hour)
		if _, err := ref.Refresh(t.Context(), one); err == nil {
			t.Error("the account serves with a token that has ended")
		}
		if sent != 1 {
			t.Errorf("the refresh token was sent %d times, want once", sent)
		}
	})
}

// Two workers write down refusals side by side, as during an update, and each is killed at some moment. What a worker had
// written when it was killed stands, the list can be read, and neither has taken away what the other wrote.
func TestARefusalOutlivesAKill(t *testing.T) {
	account := func(worker string, n int) accounts.Account {
		return accounts.Account{ID: fmt.Sprint(worker, n), Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	}
	daemon := func(dir string) *AccountRef {
		return &AccountRef{store: accounts.CodexStore{Dir: dir}, claudeStore: agentclaude.Store{Dir: dir}}
	}
	if worker := os.Getenv("TEST_REFUSES_AS"); worker != "" {
		slog.SetDefault(slog.New(slog.DiscardHandler))
		for n, ref := 0, daemon(os.Getenv("TEST_REFUSES_IN")); ; n++ {
			ref.noteCredResult(account(worker, n), errors.New("invalid_grant"))
			fmt.Println("wrote", n)
		}
	}
	for round := range 6 {
		dir, wrote := t.TempDir(), map[string]int{}
		var workers [2]*exec.Cmd
		var said [2]*bufio.Reader
		for i, name := range []string{"x", "y"} {
			workers[i] = exec.Command(os.Args[0], "-test.run=^TestARefusalOutlivesAKill$")
			workers[i].Env = append(os.Environ(), "TEST_REFUSES_AS="+name, "TEST_REFUSES_IN="+dir)
			out, err := workers[i].StdoutPipe()
			if err = errors.Join(err, workers[i].Start()); err != nil {
				t.Fatal(err)
			}
			said[i] = bufio.NewReader(out)
		}
		for i, name := range []string{"x", "y"} {
			if first, err := said[i].ReadString('\n'); err != nil {
				t.Fatalf("worker %s said %q, %v", name, first, err)
			}
			time.Sleep(time.Duration(11+17*round) * time.Millisecond)
			_ = workers[i].Process.Kill()
			rest, _ := io.ReadAll(said[i])
			_ = workers[i].Wait()
			wrote[name] = 1 + strings.Count(string(rest), "\n")
		}
		next := daemon(dir)
		for name, count := range wrote {
			for n := range count {
				if _, refused := next.terminalCredFailure(account(name, n)); !refused {
					t.Fatalf("round %d: worker %s wrote %d refusals, and number %d is gone", round, name, count, n)
				}
			}
		}
	}
}

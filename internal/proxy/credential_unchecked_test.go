package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A credential read the store did not answer must not move a session
// (agentclaude.ErrCredentialUnchecked). Laptop, 2026-09-27/28: the 5 s pool
// budget cut `security` reads under load, each cut came back as
// `has no access token`, the proxy zeroed a healthy account's headroom, and the
// warm sessions on it were rerouted and -- since PATCHES section 25 -- kept
// there: 14 of 15 committed moves in the two hours after that deploy.
//
// These tests run the real claude store. A credentials file that exists but
// will not read (a symlink to a socket here; EMFILE/EIO on a loaded host) is
// the portable stand-in for a keychain that did not answer: the same
// "the store did not answer" error class, reachable from this package with no
// vault at all. (A directory is not: EISDIR is a refusal the file system
// repeats, agentclaude.ErrCredentialUnavailable, a verdict.) isolateFromSecurityBinary keeps even a darwin run of these
// tests away from the real `security` and the login keychain.

func isolateFromSecurityBinary(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	if resolved, err := exec.LookPath("security"); err == nil {
		t.Fatalf("security still resolves to %s; these tests must never reach the real keychain", resolved)
	}
}

const uncheckedUsageBody = `{"five_hour":{"utilization":20.0,"resets_at":"2030-01-01T00:00:00+00:00"},` +
	`"seven_day":{"utilization":30.0,"resets_at":"2030-01-02T00:00:00+00:00"},` +
	`"seven_day_oauth_apps":{"utilization":1.0,"resets_at":"2030-01-02T00:00:00+00:00"}}`

// uncheckedCredentialPool is a two-account Claude pool, "a" and "b", with live
// file credentials and a usage endpoint that measures both as healthy.
func uncheckedCredentialPool(t *testing.T) *AccountRef {
	t.Helper()
	return uncheckedCredentialPoolOf(t, "a", "b")
}

// uncheckedCredentialPoolOf is uncheckedCredentialPool with the named accounts.
func uncheckedCredentialPoolOf(t *testing.T, names ...string) *AccountRef {
	t.Helper()
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, ".subrouter", "codex")
	registry := map[string]any{}
	for _, name := range names {
		profileDir := filepath.Join(claudeDir, "claude", "_p"+name)
		if err := os.MkdirAll(profileDir, 0o700); err != nil {
			t.Fatal(err)
		}
		registry[name] = map[string]any{"name": name, "dir": "_p" + name}
		credential := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-%s","refreshToken":"ref-%s","expiresAt":%d,"subscriptionType":"max"}}`,
			name, name, time.Now().Add(time.Hour).UnixMilli())
		if err := os.WriteFile(filepath.Join(profileDir, ".credentials.json"), []byte(credential), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body, err := json.Marshal(map[string]any{"profiles": registry})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "claude.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	claudeStore := agentclaude.Store{Dir: claudeDir}
	var pool []accounts.Account
	for _, name := range names {
		pool = append(pool, accounts.Account{ID: name, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth,
			Token: "tok-" + name, Source: claudeStore.ClaudeConfigDir(name)})
	}
	usage := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(uncheckedUsageBody))}, nil
	})
	return &AccountRef{
		accounts:    pool,
		store:       accounts.CodexStore{Dir: filepath.Join(dir, "codex-accounts")},
		claudeStore: claudeStore,
		client:      &http.Client{Transport: usage},
	}
}

// makeCredentialUnreadable leaves the account's credentials file present but
// unreadable: the store cannot answer for it, and nothing says it is gone.
// open(2) on a socket fails -- ENXIO on Linux, EOPNOTSUPP on darwin -- with an
// errno that says nothing lasting about the file.
func makeCredentialUnreadable(t *testing.T, ref *AccountRef, id string) {
	t.Helper()
	makeUnanswerable(t, filepath.Join(ref.claudeStore.ClaudeConfigDir(id), ".credentials.json"))
}

// makeUnanswerable replaces path with a symlink to a Unix socket, so any
// open(2) of it fails with an errno that says nothing lasting about the file.
func makeUnanswerable(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a Unix socket node behind a symlink")
	}
	dir, err := os.MkdirTemp("", "srsock")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = listener.Close()
		_ = os.RemoveAll(dir)
	})
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(socket, path); err != nil {
		t.Fatal(err)
	}
}

// makeCredentialRefused leaves the account's credentials file as something the
// file system refuses on every read (a directory, EISDIR): the same verdict as
// the box's root-owned 0600 file (EACCES), reachable as root.
func makeCredentialRefused(t *testing.T, ref *AccountRef, id string) {
	t.Helper()
	path := filepath.Join(ref.claudeStore.ClaudeConfigDir(id), ".credentials.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

// healthyClaudeScheduler seeds each account healthy. The seeds are not Fresh,
// so a score that comes back Fresh proves the pool was re-measured.
func healthyClaudeScheduler(ids ...string) *selectacct.SchedulerRef {
	roll := time.Now().Add(100 * time.Hour)
	var scores []selectacct.Score
	for _, id := range ids {
		scores = append(scores, selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude,
			Headroom: 0.6, ShortHeadroom: 0.9, WeeklyHeadroom: 0.6, WeeklyRemaining: 0.6, WeeklyResetAt: roll})
	}
	return selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
}

func warmClaudeSession(t *testing.T, accountID string) (*session.Store, *ActiveSessions) {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("claude", "s1", accountID, ""); err != nil {
		t.Fatal(err)
	}
	active := NewActiveSessions()
	active.Begin("claude", "s1")() // its last turn ended just now: warm
	return store, active
}

// The observed door: the stale-score refresh on the pick path runs
// scoreAccounts, the account whose read does not answer used to be zeroed as
// `has no access token`, and the warm session on it was rerouted.
func TestUncheckedCredentialReadDoesNotEvictOrMoveAWarmSession(t *testing.T) {
	isolateFromSecurityBinary(t)
	ref := uncheckedCredentialPool(t)
	makeCredentialUnreadable(t, ref, "a")
	sessions, active := warmClaudeSession(t, "a")
	server := Server{
		AccountRef:     ref,
		Sessions:       sessions,
		ActiveSessions: active,
		SchedulerRef:   healthyClaudeScheduler("a", "b"),
		UsageScoreTTL:  time.Minute,
		MaxBodyBytes:   1 << 20,
	}
	server.SchedulerRef.SetUpdatedAt(time.Now().Add(-time.Hour)) // scores stale: the pick re-scores the pool
	// ...in a sweep it hands off; run it before the pick continues, so the
	// sweep's reading of a is what the pick sees.
	server.startBackgroundScoreRefresh = runScoreRefreshInline

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", "s1")
	pending := false
	account, _, _, err := server.accountForSessionProviderWithOptions(accounts.ProviderClaude, "claude", "s1", req,
		accountSelectionOptions{pendingSessionCommit: &pending})
	if err != nil {
		t.Fatal(err)
	}
	if score := server.scheduler().ScoreFor(accounts.ProviderClaude, "b"); !score.Fresh {
		t.Fatalf("the pool was not re-scored (b = %+v); the test did not reach scoreAccounts", score)
	}
	if server.scheduler().Evicted(accounts.ProviderClaude, "a") {
		score := server.scheduler().ScoreFor(accounts.ProviderClaude, "a")
		t.Errorf("an unanswered credential read evicted a healthy account: headroom %v short %v", score.Headroom, score.ShortHeadroom)
	}
	if account.ID != "a" || pending {
		t.Errorf("warm session routed to %q (pending move %v), want it kept on a", account.ID, pending)
	}
	if got, _ := sessions.Get("claude", "s1"); got.AccountID != "a" {
		t.Errorf("session rebound to %q", got.AccountID)
	}
}

// The publishing door: the usage-status row the peer reads. A cut is
// unmeasured (sweep_cut, auth_checked:false); `auth_valid:false` with
// auth_checked:true is a verdict, and the peer stops counting the account.
func TestUncheckedCredentialReadPublishesACutNotADeadAccount(t *testing.T) {
	stores := maps.Clone(deadCredentials)
	stores["no answer"] = func(t *testing.T, ref *AccountRef) { makeCredentialUnreadable(t, ref, "a") }
	for name, arrange := range stores {
		t.Run(name, func(t *testing.T) {
			isolateFromSecurityBinary(t)
			ref := uncheckedCredentialPool(t)
			arrange(t, ref)
			rows := ref.UsageStatuses(t.Context())
			row := rows[slices.IndexFunc(rows, func(row AccountUsageStatus) bool { return row.ID == "a" })]
			if cut := name == "no answer"; row.SweepCut != cut || row.AuthChecked == cut || !cut && row.AuthValid {
				t.Fatalf("row for a = auth_checked:%v auth_valid:%v sweep_cut:%v error %q, want an unmeasured cut: %v, else a checked and invalid credential",
					row.AuthChecked, row.AuthValid, row.SweepCut, row.Error, cut)
			}
		})
	}
}

// scoreAccounts zeroes on auth-shaped TEXT ("401", "403", "no access token"),
// and on a terminal credential error, which it also knows partly by its text
// ("unreadable credential", "reauth required"). An unchecked read is never a
// verdict, whatever its message carries -- an instance path or a `security`
// diagnostic can hold either as easily as anything else, and this zero is
// carried forward as the next sweep's seed. Nor is a connection that broke,
// whose text names a port (found 2026-12-29: one from 54031 took an account's
// room away).
func TestScoreAccountsKeepsTheSeedOnAReadWithoutAnAnswerWhateverItsText(t *testing.T) {
	for _, noAnswer := range []error{
		fmt.Errorf("%w: read Claude credentials file: open /Users/x/401/.credentials.json: too many open files", agentclaude.ErrCredentialUnchecked),
		fmt.Errorf("%w: security: unreadable credential: the store timed out", agentclaude.ErrCredentialUnchecked),
		&url.Error{Op: "Post", URL: "https://login.example/token", Err: errors.New("read tcp 192.0.2.5:54031->192.0.2.7:443: read: connection reset by peer")},
	} {
		account := accounts.Account{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-a"}
		server := Server{
			AccountRef:   &AccountRef{},
			SchedulerRef: healthyClaudeScheduler("a"),
			RefreshAccountFn: func(context.Context, accounts.Account) (accounts.Account, error) {
				return account, noAnswer
			},
		}
		scores, _ := server.scoreAccounts(context.Background(), []accounts.Account{account})
		if len(scores) != 1 || scores[0].Headroom != 0.6 || scores[0].ShortHeadroom != 0.9 {
			t.Fatalf("%v: scores = %+v, want a's seed kept (headroom 0.6, short 0.9)", noAnswer, scores)
		}
	}
}

// A store that stays silent for too long is a verdict too, and not a terminal
// one: the one-hour hold of a refused login would outlast the store's recovery.
func TestASilentStoreVerdictIsNotTerminal(t *testing.T) {
	if isTerminalCredentialError(fmt.Errorf("%w: the credential store has not answered for 15m0s (3 reads)", agentclaude.ErrCredentialUnavailable)) {
		t.Error("the verdict would hold the account for an hour after the store recovers")
	}
}

// The lock of a login that has to be renewed is part of its read. One that
// cannot be opened -- ENFILE, 2026-09-06 02:45 -- used to come back raw: the reload dropped the account, which reads as removed and
// moves every session pinned to it, and the pick path answered 503 on every
// turn. Now it is the unchecked read it is.
func TestAnUnanswerableCredentialLockKeepsTheAccountAndThePin(t *testing.T) {
	rig := newPlacementRig(t, []string{"a", "b"}, claudeScore("a", 0.6, 0.9), claudeScore("b", 0.6, 0.9))
	instance := filepath.Clean(rig.ref.claudeStore.ClaudeConfigDir("a"))
	if err := rig.ref.claudeStore.ImportProfileCredential("a", agentclaude.CredentialInfo{AccessToken: "tok-a", RefreshToken: "ref-a", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	makeUnanswerable(t, instance+".refresh.lock")
	rig.pin(t, "s1", "a")
	rig.active.Begin("claude", "s1")()
	response := rig.turn(t, "s1")
	if pinned, _ := rig.sessions.Get("claude", "s1"); response.StatusCode != http.StatusBadGateway || response.Header.Get(remotePoolTransientHeader) == "" ||
		pinned.AccountID != "a" || len(*rig.served) != 0 {
		t.Errorf("a turn behind the refresh lock: status %d transient=%q, session on %q, upstream saw %v; want a marked 502 and the session kept on a",
			response.StatusCode, response.Header.Get(remotePoolTransientHeader), pinned.AccountID, *rig.served)
	}
	if rig.server.scheduler().Exhausted(accounts.ProviderClaude, "a") {
		t.Error("an unanswerable lock marked the account exhausted")
	}

	loaded, _, err := rig.ref.ReloadSnapshot()
	if err != nil || !slices.ContainsFunc(loaded, func(account accounts.Account) bool { return account.ID == "a" && account.Token == "tok-a" }) {
		t.Errorf("reloaded %+v (err %v): the account behind the lock dropped out, which reads as removed", loaded, err)
	}
}

// New sessions. An account whose store is in a silent streak keeps its score
// -- its reads reached no verdict -- and a kept score used to keep drawing new
// sessions onto it: 5 of 5 over 55 minutes got a 502, with the next account
// idle. A new session has no cache to protect, so it is placed on an account
// whose store answers; the warm session keeps its account through the silence,
// nothing is marked, and the first read that answers makes the account
// placeable again.
func TestAnAccountWhoseStoreIsSilentIsNotOfferedToNewSessions(t *testing.T) {
	// a ranks first by far: only its silence can send a new session to b.
	rig := newPlacementRig(t, []string{"a", "b"}, claudeScore("a", 0.9, 0.9), claudeScore("b", 0.3, 0.9))
	path := filepath.Join(rig.ref.claudeStore.ClaudeConfigDir("a"), ".credentials.json")
	live, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	makeCredentialUnreadable(t, rig.ref, "a")
	rig.pin(t, "s1", "a")
	rig.active.Begin("claude", "s1")()
	for _, id := range []string{"new-1", "new-2"} {
		// The first turn of the warm session is the read that finds the silence.
		response := rig.turn(t, "s1")
		if pinned, _ := rig.sessions.Get("claude", "s1"); response.StatusCode != http.StatusBadGateway || response.Header.Get(remotePoolTransientHeader) == "" || pinned.AccountID != "a" {
			t.Fatalf("warm turn: status %d transient=%q, session on %q; want a marked 502 and the pin waiting out the silence",
				response.StatusCode, response.Header.Get(remotePoolTransientHeader), pinned.AccountID)
		}
		rig.wantServed(t, rig.turn(t, id), id, "b")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, live, 0o600); err != nil {
		t.Fatal(err)
	}
	rig.wantServed(t, rig.turn(t, "s1"), "s1", "a")
	rig.wantServed(t, rig.turn(t, "new-after"), "new-after", "a")
}

// When every account's store is silent there is nothing better to offer: a
// new session is placed as before and answers the marked 502 that is the
// peer's cue, rather than a local "no accounts" refusal.
func TestNewSessionsStillPlaceWhenEveryStoreIsSilent(t *testing.T) {
	rig := newPlacementRig(t, []string{"a", "b"}, claudeScore("a", 0.6, 0.9), claudeScore("b", 0.6, 0.9))
	rig.silence(t, "a", false)
	rig.silence(t, "b", false)
	if response := rig.turn(t, "new"); response.StatusCode != http.StatusBadGateway || response.Header.Get(remotePoolTransientHeader) == "" {
		t.Fatalf("status %d transient=%q, want the marked 502", response.StatusCode, response.Header.Get(remotePoolTransientHeader))
	}
}

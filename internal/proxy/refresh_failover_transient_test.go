package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// A refresh that never reached the token endpoint says nothing about the
// account. Failing over on one marked the account exhausted and rebound the
// session; with a cancelled client context the loop re-ran every refresh on
// that same dead context, so one Esc marked the whole local pool exhausted
// (2,725 marks 2026-09-10..24).

type refreshProbe struct {
	server Server
	store  *session.Store
	calls  []string
}

func newRefreshProbe(t *testing.T, fail func(ctx context.Context, account accounts.Account) error) *refreshProbe {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("claude", "s1", "a", ""); err != nil {
		t.Fatal(err)
	}
	roll := time.Now().Add(100 * time.Hour)
	p := &refreshProbe{store: store}
	p.server = Server{
		Accounts: []accounts.Account{
			{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "a-token"},
			{ID: "b", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "b-token"},
			{ID: "c", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "c-token"},
		},
		Sessions: store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "a", Provider: accounts.ProviderClaude, Fresh: true, Headroom: 0.6, ShortHeadroom: 0.9, WeeklyHeadroom: 0.6, WeeklyResetAt: roll},
			{AccountID: "b", Provider: accounts.ProviderClaude, Fresh: true, Headroom: 0.6, ShortHeadroom: 0.9, WeeklyHeadroom: 0.6, WeeklyResetAt: roll},
			{AccountID: "c", Provider: accounts.ProviderClaude, Fresh: true, Headroom: 0.6, ShortHeadroom: 0.9, WeeklyHeadroom: 0.6, WeeklyResetAt: roll},
		})),
		RefreshAccountFn: func(ctx context.Context, account accounts.Account) (accounts.Account, error) {
			p.calls = append(p.calls, account.ID)
			if err := fail(ctx, account); err != nil {
				return account, err
			}
			return account, nil
		},
	}
	p.server = p.server.normalized()
	return p
}

func (p *refreshProbe) refresh(t *testing.T, ctx context.Context) (accounts.Account, error) {
	t.Helper()
	account, _, err := p.server.refreshSelectedAccount(ctx, accounts.ProviderClaude, "claude", "s1", "", claudeMessagesRequest(), p.server.Accounts[0])
	return account, err
}

func (p *refreshProbe) assertUntouched(t *testing.T) {
	t.Helper()
	if len(p.calls) != 1 {
		t.Fatalf("refresh ran on %v; a failure that never reached the account must not try others", p.calls)
	}
	if got, _ := p.store.Get("claude", "s1"); got.AccountID != "a" {
		t.Fatalf("session rebound to %q", got.AccountID)
	}
	scheduler := p.server.scheduler()
	for _, id := range []string{"a", "b", "c"} {
		if scheduler.Exhausted(accounts.ProviderClaude, id) {
			t.Fatalf("account %s was marked exhausted", id)
		}
	}
}

// The turn then ends with one line that says that its client left, and the log does not
// call the account's login into question (PATCHES §171.7).
func TestATurnWhoseClientLeavesDuringRefreshEndsThere(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	p := newRefreshProbe(t, func(ctx context.Context, _ accounts.Account) error {
		cancel()
		return ctx.Err()
	})
	logs := &logRecords{}
	p.server.Logger = slog.New(logs)
	request := claudeMessagesRequest().WithContext(ctx)
	request.RemoteAddr, request.Host = "127.0.0.1:50000", "127.0.0.1:31415"
	request.Header.Set("X-Subrouter-Agent", "claude")
	request.Header.Set("X-Subrouter-Session", "s1")
	p.server.Handler().ServeHTTP(httptest.NewRecorder(), request)
	if left := logs.attrs(clientLeftMessage, "session"); !slices.Equal(left, []string{"s1"}) {
		t.Errorf("the log says %q, want one line that the client of s1 left", logs.messages())
	}
	if said := logs.attrs("selected account refresh reached no verdict; this turn is not served on it", "account"); len(said) > 0 {
		t.Errorf("the log blames the login of %v", said)
	}
	p.assertUntouched(t)
}

func TestNetworkFailureDuringRefreshMarksNothingAndMovesNothing(t *testing.T) {
	unreachable := &url.Error{Op: "Post", URL: "https://platform.claude.com/v1/oauth/token",
		Err: &net.OpError{Op: "dial", Net: "tcp4", Err: errors.New("connect: network is unreachable")}}
	p := newRefreshProbe(t, func(_ context.Context, account accounts.Account) error {
		if account.ID == "a" {
			return unreachable
		}
		return nil
	})

	if _, err := p.refresh(t, context.Background()); err == nil {
		t.Fatal("a refresh that could not reach the token endpoint reported success")
	}
	p.assertUntouched(t)
}

// Control: an account that genuinely cannot serve still fails over. These are
// the 1,382 "profile not found" / "no access token" failures in the same window
// -- the change must not strand sessions on them. The turn leaves at once; the
// session follows when the other account has answered.
func TestAccountThatCannotServeStillFailsOver(t *testing.T) {
	p := newRefreshProbe(t, func(_ context.Context, account accounts.Account) error {
		if account.ID == "a" {
			return errors.New(`Claude profile "a" not found`)
		}
		return nil
	})
	got, pending, err := p.server.refreshSelectedAccount(context.Background(), accounts.ProviderClaude, "claude", "s1", "", claudeMessagesRequest(), p.server.Accounts[0])
	if err != nil || got.ID == "a" || !p.server.scheduler().Exhausted(accounts.ProviderClaude, "a") {
		t.Fatalf("the turn goes to %q (%v); want it off a, and a marked", got.ID, err)
	}
	if assignment, _ := p.store.Get("claude", "s1"); assignment.AccountID != "a" || !pending {
		t.Fatalf("the session is on %q, to be moved %v; want it moved only after an answer", assignment.AccountID, pending)
	}
}

// PATCHES §20: a renewal that ended without a verdict, cut off on the way or
// refused by an endpoint that is overloaded itself, marked account after account
// as spent. Only an answer about the login is one.
func TestRefreshNeverReachedAccountClassification(t *testing.T) {
	live := context.Background()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"client cancelled", gone, errors.New("anything"), true},
		{"wrapped cancel", live, &url.Error{Op: "Post", URL: "u", Err: context.Canceled}, true},
		{"deadline", live, context.DeadlineExceeded, true},
		{"dns", live, &net.DNSError{Err: "no such host", Name: "api.anthropic.com"}, true},
		{"dial", live, &net.OpError{Op: "dial", Err: errors.New("operation timed out")}, true},
		{"endpoint answered 429", live, errors.New("Claude OAuth refresh failed: 429 Too Many Requests: slow down"), true},
		{"endpoint answered 503", live, errors.New("Claude OAuth refresh failed: 503 Service Unavailable: "), true},
		{"codex answered 502", live, &accounts.CodexAuthRefreshError{StatusCode: http.StatusBadGateway}, true},
		{"codex refused", live, &accounts.CodexAuthRefreshError{StatusCode: http.StatusUnauthorized, ProviderCode: "invalid_grant"}, false},
		{"endpoint answered 400", live, errors.New("Claude OAuth refresh failed: 400 Bad Request: invalid_grant"), false},
		{"profile missing", live, errors.New(`Claude profile "a" not found`), false},
		{"no access token", live, errors.New(`Claude profile "a" has no access token`), false},
	}
	for _, tc := range cases {
		if got := refreshFailureIsTransient(tc.ctx, tc.err); got != tc.want {
			t.Errorf("%s: refreshFailureIsTransient = %v, want %v", tc.name, got, tc.want)
		}
	}
}

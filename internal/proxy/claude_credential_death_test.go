package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

const (
	anthropicRevokedBodyWithID = `{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked."},"request_id":"req_revoked_1"}`
	anthropicOrgOAuthOffBody   = `{"type":"error","error":{"type":"permission_error","message":"OAuth authentication is currently not allowed for this organization."},"request_id":"req_org_1"}`
)

func brotliBytes(t *testing.T, body string) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := brotli.NewWriter(&out)
	if _, err := writer.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// A login that Anthropic has ended leaves the choice at its first answer, also when
// that answer is compressed: with a 401 "token has been revoked", and with a 403
// "not allowed for this organization". The turn goes on elsewhere, the account's
// row says what happened, and no credential reaches the log.
func TestAnEndedClaudeLoginLeavesAtItsFirstAnswer(t *testing.T) {
	var revokedHits, orgHits, healthyHits atomic.Int32
	revokedBody := brotliBytes(t, anthropicRevokedBodyWithID)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		auth := r.Header.Get("Authorization")
		switch {
		case strings.Contains(auth, "tok-revoked"):
			revokedHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write(revokedBody)
		case strings.Contains(auth, "tok-orgoff"):
			orgHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("request-id", "req_org_1")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(anthropicOrgOAuthOffBody))
		default:
			healthyHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg_ok","type":"message"}`))
		}
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := session.NewStore(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	for sessionID, account := range map[string]string{"s-revoked": "revoked@example.com", "s-org": "orgoff@example.com"} {
		if _, err := store.Put("claude", sessionID, account, ""); err != nil {
			t.Fatal(err)
		}
	}
	var logMu sync.Mutex
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	server := Server{
		ClaudeUpstream: upstreamURL,
		Accounts: []accounts.Account{
			{ID: "revoked@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-revoked"},
			{ID: "orgoff@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-orgoff"},
			{ID: "healthy@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-healthy"},
		},
		Sessions: store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "revoked@example.com", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
			{AccountID: "orgoff@example.com", Provider: accounts.ProviderClaude, Headroom: 0.9, ShortHeadroom: 0.9},
			{AccountID: "healthy@example.com", Provider: accounts.ProviderClaude, Headroom: 0.5, ShortHeadroom: 0.5},
		})),
		MaxBodyBytes: 1 << 20,
		Logger:       logger,
		claudeCosts:  newClaudeCostStore(filepath.Join(dir, "claude-cost-state.json")),
	}
	subrouter := httptest.NewServer(server.Handler())
	defer subrouter.Close()

	send := func(sessionID string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, subrouter.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Subrouter-Agent", "claude")
		req.Header.Set("X-Subrouter-Session", sessionID)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		_, _ = io.ReadAll(response.Body)
		return response.StatusCode
	}
	for _, sessionID := range []string{"s-revoked", "s-org"} {
		if status := send(sessionID); status != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 after failover", sessionID, status)
		}
	}
	// New sessions must never reach a dead account again.
	for _, sessionID := range []string{"s-new-1", "s-new-2", "s-new-3"} {
		if status := send(sessionID); status != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", sessionID, status)
		}
	}
	if revokedHits.Load() != 1 || orgHits.Load() != 1 {
		t.Fatalf("dead account hits revoked=%d org=%d, want 1 each (excluded after the first answer)", revokedHits.Load(), orgHits.Load())
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if strings.Contains(logs, "tok-") {
		t.Fatalf("a credential reached the log; logs=\n%s", logs)
	}

	for id, kind := range map[string]string{"revoked@example.com": agentclaude.CredentialDeathRevoked, "orgoff@example.com": agentclaude.CredentialDeathOrgOAuthDisallowed} {
		if refusal := server.claudeCosts.refusals()[id]; string(refusal.Kind) != kind || refusal.FirstSeen.IsZero() || refusal.RequestID == "" {
			t.Errorf("%s: %+v is on disk, want %s", id, refusal, kind)
		}
	}

	// Upstream's claude-credential-deaths.jsonl keeps each end, and that somebody signed in again.
	server.Accounts = []accounts.Account{{ID: "revoked@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-new"}}
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	signedIn := httptest.NewServer(server.Handler())
	defer signedIn.Close()
	subrouter.URL = signedIn.URL
	for range 2 {
		if status := send("s-new-4"); status != http.StatusOK {
			t.Fatalf("after a new sign-in a turn gets %d", status)
		}
	}
	want := []string{
		"dead revoked@example.com revoked 401 req_revoked_1 proxy s-revoked /v1/messages",
		"dead orgoff@example.com org_oauth_disallowed 403 req_org_1 proxy s-revoked /v1/messages", // the same turn asked it next
		"recovered revoked@example.com revoked 0  proxy  ",
	}
	var got []string
	waitFor(t, "the history of ended logins", func() bool {
		got = nil
		_ = fsutil.ReadLines(filepath.Join(dir, "claude-credential-deaths.jsonl"), func(e claudeLoginEvent) {
			if e.At.IsZero() || e.FirstSeen.IsZero() {
				t.Errorf("a line without a time: %+v", e)
			}
			got = append(got, fmt.Sprintf("%s %s %s %d %s %s %s %s", e.Event, e.Account, e.Kind, e.Status, e.RequestID, e.Source, e.Session, e.Path))
		})
		return len(got) >= len(want)
	})
	if !slices.Equal(got, want) {
		t.Errorf("the history has\n%q, want\n%q", got, want)
	}

	// The next login ends too. A turn that went out with the one before it, and is answered only now, says nothing of it.
	has, daemon := server.Accounts[0], server.normalized()
	daemon.refuseLogin(has, loginRefusal{Kind: loginRevoked, Status: http.StatusUnauthorized, Source: "proxy"})
	older := has
	older.Token = "tok-before"
	daemon.turnServed(older, time.Now(), "/v1/messages", &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody})
	time.Sleep(200 * time.Millisecond) // it would be written beside the turn
	if _, refused := daemon.logins().of(has); !refused {
		t.Error("a late answer to an older login brings back one that has ended")
	}
	// The page says who is out now, and what happened last.
	page, ask := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+ClaudeCredentialDeathsPath+"?limit=1&account=revoked@example.com", nil)
	ask.RemoteAddr = "127.0.0.1:4711"
	server.Handler().ServeHTTP(page, ask)
	var says struct{ Dead, Events []claudeLoginEvent }
	if err := json.Unmarshal(page.Body.Bytes(), &says); err != nil || len(says.Dead) != 1 || len(says.Events) != 1 || says.Events[0].Event != "dead" || says.Dead[0].Kind != loginRevoked {
		t.Errorf("the page of ended logins says %d %s", page.Code, page.Body)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// claudeProbeTransport answers the Messages probe with a configurable
// status and body and the usage endpoint with healthy usage.
type claudeProbeTransport struct {
	mu          sync.Mutex
	probeStatus int
	probeBody   string
	probeCalls  map[string]int
}

func (c *claudeProbeTransport) set(status int, body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probeStatus, c.probeBody = status, body
}

func (c *claudeProbeTransport) calls(token string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.probeCalls[token]
}

func (c *claudeProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	if !strings.HasSuffix(req.URL.Path, "/v1/messages") {
		return usageOKResponse(), nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.probeCalls == nil {
		c.probeCalls = map[string]int{}
	}
	c.probeCalls[strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")]++
	return &http.Response{
		StatusCode: c.probeStatus, Status: http.StatusText(c.probeStatus),
		Header: http.Header{"Content-Type": []string{"application/json"}},
		Body:   io.NopCloser(strings.NewReader(c.probeBody)),
	}, nil
}

// The usage sweep skips an account that waits for a known reset. The end of its login
// is found all the same, without traffic and by at most one question per interval,
// and a new sign-in ends the record.
func TestClaudeLivenessProbeFindsDeathOfExhaustedAccount(t *testing.T) {
	transport := &claudeProbeTransport{}
	transport.set(http.StatusUnauthorized, anthropicRevokedBodyWithID)
	ref := cacheTestAccountRef(t, transport)
	account := accounts.Account{ID: "claude@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	server := Server{
		AccountRef:   ref,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{futureExhaustedQuota(account, time.Now().Add(3*time.Hour))})),
	}
	for range 4 {
		server.scoreAccounts(context.Background(), []accounts.Account{account})
	}
	if got := transport.calls("tok"); got != 1 {
		t.Fatalf("%d questions, want exactly one within the interval", got)
	}
	if refusal, refused := ref.logins().of(ref.credentialSnapshot(account.Provider, account.ID)); !refused || refusal.Kind != loginRevoked || refusal.Source != "probe" {
		t.Fatalf("the probe left %+v, want a revoked login", refusal)
	}

	// A new sign-in is another login: it is asked with, and works.
	transport.set(http.StatusOK, `{"id":"msg_probe","type":"message"}`)
	if err := ref.claudeStore.ImportProfileCredential(account.ID, agentclaude.CredentialInfo{
		AccessToken: "tok-relogged", RefreshToken: "ref-relogged", SubscriptionType: "max",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	relogged := account
	relogged.Token = "tok-relogged"
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: account.ID, Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
	}))
	server.scoreAccounts(context.Background(), []accounts.Account{relogged})
	if transport.calls("tok-relogged") == 0 {
		t.Fatal("the new login was not asked")
	}
	if _, refused := ref.logins().of(relogged); refused {
		t.Fatal("the new login counts as refused")
	}
}

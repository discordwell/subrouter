package proxy

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// serve gives each part of a daemon a copy of the server: its two addresses, and the sampler that measures what a chat spends in an
// hour. Copies that counted turns for themselves let the public address put a chat on an account that was full, and measured nothing
// at all. And only a turn that has its place counts as one that spends: a burst that queues made each chat look cheap.
func TestEveryPartOfTheDaemonCountsTheSameTurns(t *testing.T) {
	box := newTargetBox(t)
	claudeStore := agentclaude.Store{Dir: t.TempDir()}
	for _, account := range box.accounts {
		if err := claudeStore.ImportProfileCredential(account.ID, agentclaude.CredentialInfo{AccessToken: account.Token, RefreshToken: "refresh-" + account.ID,
			ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	box.server.AccountRef.claudeStore, box.server.LocalProxyToken = claudeStore, "the-proxy-token"
	box.server.ActiveSessions, box.server.admission = nil, nil // as serve leaves them

	entered, release := make(chan struct{}, 8), make(chan struct{})
	box.upstream.respond = func(_ string, w http.ResponseWriter) {
		entered <- struct{}{}
		<-release
		w.Header().Set("anthropic-ratelimit-unified-status", "allowed")
		_, _ = w.Write([]byte(`{"id":"msg"}`))
	}
	private, public := newProxyTestServer(t, box.server.Handler()), newProxyTestServer(t, box.server.PublicHandler())
	ask := func(address *httptest.Server, chat, target string) (*http.Response, error) {
		request, _ := http.NewRequest(http.MethodPost, address.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
		request.Header = http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer the-proxy-token"}, "X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {chat}}
		if target != "" {
			request.Header.Set(remotePoolTargetAccountHeader, target)
		}
		return (&http.Client{Timeout: 20 * time.Second}).Do(request)
	}
	var turns sync.WaitGroup
	t.Cleanup(func() { close(release); turns.Wait() })
	send := func(chat, account string) {
		box.pin(t, chat, account)
		turns.Go(func() {
			if response, err := ask(private, chat, ""); err == nil {
				response.Body.Close()
			}
		})
	}
	enters := func(chat string) {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("the turn of %s never reached the provider", chat)
		}
	}

	gate, key := box.server.AccountRef.sharedAdmission(), opusKey("roomy")
	var others []*admissionLease
	for range gate.limits.Limit - 1 {
		lease, err := gate.acquire(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		others = append(others, lease)
	}
	defer func() {
		for _, lease := range others[1:] {
			lease.release()
		}
	}()
	send("admitted", "roomy")
	enters("admitted")
	send("queued-1", "roomy")
	send("queued-2", "roomy")
	(&filledQueue{gate: gate, key: key}).await(t, 2)
	box.pin(t, "parked", "roomy")
	now := time.Now()
	measures := func(after time.Duration, want float64) {
		t.Helper()
		box.server.samplePace(now.Add(after))
		if hours, sampled := box.server.SchedulerRef.LiveSessionHours(accounts.ProviderClaude, "roomy", now.Add(after)); !sampled || math.Abs(hours-want) > 1e-6 {
			t.Errorf("after %v it has measured %v hours of a chat, want %v", after, hours, want)
		}
	}
	measures(0, 0)
	others[0].release()
	enters("a queued one")
	measures(time.Hour, 1)
	measures(90*time.Minute, 2)

	send("busy", "chip-5")
	enters("busy")
	response, err := ask(public, "new", "chip-5")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if v := readRefusal(t, response, selectacct.VerdictAtCap).Target.Verdict; v == nil || v.LiveSessions != 1 || v.AllowedSessions != 1 {
		t.Errorf("at the public address the account has %+v, want one chat of one", v)
	}
}

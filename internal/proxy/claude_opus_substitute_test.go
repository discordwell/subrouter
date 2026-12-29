package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// standIn is what serves a Fable turn once no account has Fable left.
var standIn, _ = models.StandIn(models.Fable)

// opusPoolScores mirrors what scoreFromUsageWindows produces for a Claude
// subscription: account-wide windows with healthy headroom, plus a per-feature
// quota pool for fable and opus that can be cooked independently. That is the
// exact shape the substitution turns on - Anthropic meters Fable in its own
// weekly bucket, so "fable cooked, opus healthy" is the routine production state.
func opusPoolScores(fableHeadroom, opusHeadroom float64, accountIDs ...string) []selectacct.Score {
	scores := make([]selectacct.Score, 0, len(accountIDs))
	for _, id := range accountIDs {
		pool := func(headroom float64) selectacct.Score {
			return selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Headroom: headroom, ShortHeadroom: headroom}
		}
		scores = append(scores, selectacct.Score{
			AccountID:     id,
			Provider:      accounts.ProviderClaude,
			Headroom:      1,
			ShortHeadroom: 1,
			ModelScores: map[string]selectacct.Score{
				selectacct.ModelKey(models.Fable): pool(fableHeadroom),
				selectacct.ModelKey(models.Opus):  pool(opusHeadroom),
			},
		})
	}
	return scores
}

// opusPoolServer builds a two-account Claude subscription pool whose fable and
// opus quota headroom are set independently.
func opusPoolServer(t *testing.T, fableHeadroom, opusHeadroom float64) (Server, *session.Store, *bytes.Buffer) {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	logBuf := &bytes.Buffer{}
	server := Server{
		ClaudeUpstream: &url.URL{Scheme: "https", Host: "api.anthropic.com"},
		Accounts: []accounts.Account{
			{ID: "one@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"},
			{ID: "two@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-two"},
		},
		Sessions: store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(
			opusPoolScores(fableHeadroom, opusHeadroom, "one@example.com", "two@example.com"))),
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.NewTextHandler(logBuf, nil)),
	}
	return server, store, logBuf
}

func opusRejected429() *http.Response {
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
	return &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`)),
		Header:     h,
	}
}

const turnOfFable = `{"model":"claude-fable-5[1m]","max_tokens":8,"context_management":{"edits":[]},"messages":[{"role":"user","content":"claude-fable-5"}]}`

func opusHandlerRequest(t *testing.T, sessionID, body string) *http.Request {
	t.Helper()
	req := requestFromHere(http.MethodPost, "http://subrouter/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", sessionID)
	return req
}

// A Fable turn goes on as Opus once the accounts have no Fable left, whether that is known before it or each of them says
// so, and as nothing else changed: the same fields, and nothing that only subrouter reads. An overload says nothing of
// Fable. The chat moves only to an account that has answered to the end. When Opus helps no more, the client reads the refusal of
// what it asked for. A lease is for one model, so its turn stays with that.
func TestAFableTurnGoesOnAsOpusOnceNoFableIsLeft(t *testing.T) {
	says := func(status int, kind string) *http.Response {
		return paidAnswer(status, "application/json", []byte(`{"type":"error","error":{"type":"`+kind+`","message":"says the provider"}}`))
	}
	for _, row := range []struct {
		name          string
		fable, opus   float64 // what the accounts have left, as far as one knows
		noOpus        bool    // on the chat's own account
		answers       string  // one after the other, and then all is well
		leased, chain bool    // chain: the provider is another subrouter, which wants the chat's name
		status        int
		asked, pin    string
	}{
		{name: "none is left", opus: 1, status: 200, asked: "one:opus", pin: "one"},
		{name: "none is left, and Opus stumbles", opus: 1, answers: "overload", status: 200, asked: "one:opus one:opus", pin: "one"},
		{name: "none is left, and no Opus on its account", opus: 1, noOpus: true, status: 200, asked: "two:opus", pin: "two"},
		{name: "none is left, and the only account with Opus refuses", opus: 1, noOpus: true, answers: "spent", status: 429, asked: "two:opus", pin: "one"},
		{name: "nothing is left", status: 503, pin: "one"},
		{name: "each account says so", fable: 1, opus: 1, noOpus: true, answers: "spent spent", chain: true, status: 200, asked: "one:fable two:fable two:opus", pin: "two"},
		{name: "each says so, and Opus is spent too", fable: 1, opus: 1, noOpus: true, answers: "spent spent spent", status: 429, asked: "one:fable two:fable two:opus", pin: "one"},
		{name: "each says so, and that Opus is no more", fable: 1, opus: 1, noOpus: true, answers: "spent spent gone", status: 429, asked: "one:fable two:fable two:opus", pin: "one"},
		{name: "each says so, and Opus is spent in a 200", fable: 1, opus: 1, noOpus: true, answers: "spent spent rejected", status: 429, asked: "one:fable two:fable two:opus", pin: "one"},
		{name: "each says so, and the answer of Opus breaks off", fable: 1, opus: 1, noOpus: true, answers: "spent spent half", status: 200, asked: "one:fable two:fable two:opus", pin: "one"},
		{name: "an overload", fable: 1, opus: 1, answers: "overload overload overload", status: 529, asked: "one:fable one:fable one:fable", pin: "one"},
		{name: "none is left, and it is leased", opus: 1, answers: "spent", leased: true, status: 429, asked: "one:fable", pin: "one"},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, store, logs := opusPoolServer(t, 1, 1)
				if _, err := store.Put("claude", "s", "one@example.com", ""); err != nil {
					t.Fatal(err)
				}
				if row.chain {
					server.Upstream, server.ForwardSessionHeaders = mustURL(t, "https://another.example.com"), true
				}
				var asked []string
				server.Transport = bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					raw, _ := io.ReadAll(r.Body)
					sent, model := string(raw), "fable"
					if strings.Contains(sent, standIn+"[1m]") {
						sent, model = strings.Replace(sent, standIn, "claude-fable-5", 1), "opus"
					}
					var got, want map[string]any
					_, _ = json.Unmarshal([]byte(sent), &got), json.Unmarshal([]byte(turnOfFable), &want)
					if !reflect.DeepEqual(got, want) || r.ContentLength != int64(len(raw)) {
						t.Errorf("the provider is sent %s, and a length of %d", raw, r.ContentLength)
					}
					chat, wantChat := r.Header.Get("X-Subrouter-Agent")+"/"+r.Header.Get("X-Subrouter-Session"), "/"
					if row.chain {
						wantChat = "claude/s"
					}
					if r.URL.Path != "/v1/messages" || !strings.Contains(r.Header.Get("Anthropic-Beta"), claudeOAuthBetaHeader) || r.Header.Get("X-Subrouter-Model") != "" || chat != wantChat {
						t.Errorf("the provider reads %s %v", r.URL, r.Header)
					}
					asked = append(asked, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")+":"+model)
					said := "" // all is well
					if answers := strings.Fields(row.answers); len(asked) <= len(answers) {
						said = answers[len(asked)-1]
					}
					switch said {
					case "overload":
						return says(529, "overloaded_error"), nil
					case "gone":
						return says(404, "not_found_error"), nil
					case "spent":
						return opusRejected429(), nil
					case "rejected":
						return &http.Response{StatusCode: 200, Header: opusRejected429().Header, Body: http.NoBody}, nil
					case "half":
						half := paidAnswer(200, "application/json", nil)
						half.Body = io.NopCloser(io.MultiReader(strings.NewReader(`{"id":`), iotest.ErrReader(io.ErrUnexpectedEOF)))
						return half, nil
					}
					return paidAnswer(200, "application/json", []byte(`{"id":"msg_1","type":"message"}`)), nil
				})
				request := opusHandlerRequest(t, "s", turnOfFable)
				request.Header.Set("X-Subrouter-Model", "claude-fable-5[1m]") // a client may say so too
				if row.leased {
					server.Accounts, server.sessionLeases, server.AdminToken = server.Accounts[:1], newSessionLeaseStore(), "service-admin-token"
					lease, _ := issueSessionLease(t, server.Handler(), "claude", "claude-fable-5[1m]")
					request.Header = http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + lease.Environment["CLOUDMUX_SUBROUTER_LEASE_TOKEN"]}}
				}
				scores := opusPoolScores(row.fable, row.opus, "one@example.com", "two@example.com")
				if row.noOpus {
					scores[0].ModelScores[selectacct.ModelKey(models.Opus)] = selectacct.Score{AccountID: scores[0].AccountID, Provider: accounts.ProviderClaude}
				}
				server.SchedulerRef.Set(selectacct.NewScheduler(scores))
				client := handles(server, request)
				if got := strings.Join(asked, " "); client.Code != row.status || got != row.asked {
					t.Errorf("%d after %q, want %d after %q: %s\n%s", client.Code, got, row.status, row.asked, client.Body, logs)
				}
				if on, _ := store.Get("claude", "s"); on.AccountID != row.pin+"@example.com" {
					t.Errorf("the chat lives on %s, want %s", on.AccountID, row.pin)
				}
			})
		})
	}
}

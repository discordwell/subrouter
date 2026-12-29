package proxy

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
)

// When an account cannot take a turn, the next one of its provider does, and it may be of another kind: a key and a login of
// Codex or of Grok have addresses and headers of their own. The chat lives where its turn was answered whole. It stays where it
// was when the next account fails too, or when somebody has given it another place meanwhile, and goes on elsewhere when its
// account is here no more. A plan that is spent is so for each model and at both doors of Qwen's plan. One that lacks a model
// serves the others, one with too many turns at once is good for the next chat, and when a provider has no room for anybody the
// turn waits for its own account.
//
// What each provider's words mean has internal/providers, and what each vendor does to a key what-each-answer-does-to-a-turn-by-key.
func TestTheNextAccountOfAProviderTakesTheTurn(t *testing.T) {
	const spent, fails, lacks = `429 {"error":{"type":"usage_limit_reached","message":"quota exceeded"}}`, `503 {}`,
		`401 {"error":{"message":"Your current subscription does not have access to k3. Upgrade to an Moderato plan or above."}}`
	const many = `403 {"error":{"message":"You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again."}}`
	const full = `429 {"error":{"message":"The engine is currently overloaded"}}`
	const chat, turn = "/v1/chat/completions", `{"model":"m","messages":[]}`
	for _, row := range []struct {
		name    string
		of      accounts.Provider
		has     string // the accounts, a login (l) or a key (k) each. The chat lives on the first
		door    string // where the client asks
		says    string // what the first account answers. The others serve
		next    string // what the second one answers, if not that. "breaks off": half of an answer
		asks    string // the account that the client names
		gone    bool   // the account that the chat had is here no more
		moved   bool   // while the answer comes, somebody gives the chat another place
		asked   string // who was asked, and where
		lives   string
		then    string // another chat asks for another model there
		by      string // and who is asked for it
		most    string // the account that has much left, where a reading of the pages says that the others have not
		refused bool   // the client gets the refusal
	}{
		{name: "a login of Codex, then a key", of: "codex", has: "l1 k2", door: "/responses", says: spent, asked: "l1/codex/responses k2/api/v1/responses", lives: "k2"},
		{name: "a login of Grok, then a key", of: "grok", has: "l1 k2", door: "/grok" + chat, says: spent, asked: "l1/login/v1/chat/completions(cli) k2/key/v1/chat/completions", lives: "k2"},
		{name: "a key of Grok, then a login", of: "grok", has: "k1 l2", door: "/grok" + chat, says: spent, asked: "k1/key/v1/chat/completions l2/login/v1/chat/completions(cli)", lives: "l2"},
		{name: "a plan is spent", of: "kimi", has: "l1 l2", door: "/kimi/v1/messages", says: spent, asked: "l1/key/v1/messages l2/key/v1/messages", lives: "l2", then: "/kimi/v1/messages", by: "l2"},
		{name: "it is, and the other door of it", of: "qwen-token", has: "k1 k2", door: "/qwen-anthropic/v1/messages", says: spent, asked: "k1/key/v1/messages k2/key/v1/messages", lives: "k2", then: "/qwen-token" + chat, by: "k2"},
		{name: "a plan lacks the model", of: "kimi", has: "l1 l2", door: "/kimi/v1/messages", says: lacks, asked: "l1/key/v1/messages l2/key/v1/messages", lives: "l2", then: "/kimi/v1/messages", by: "l1"},
		{name: "too many turns at once", of: "kimi", has: "l1 l2", door: "/kimi/v1/messages", says: many, asked: "l1/key/v1/messages l2/key/v1/messages", lives: "l2", then: "/kimi/v1/messages", by: "l1"},
		{name: "Kimi has no room for anybody", of: "kimi", has: "l1 l2", door: "/kimi/v1/messages", says: full, asked: "l1/key/v1/messages l1/key/v1/messages l1/key/v1/messages", lives: "l1", refused: true},
		{name: "its account is here no more", of: "kimi", has: "l1 l2", gone: true, door: "/kimi/v1/messages", asked: "l1/key/v1/messages", lives: "l1"},
		{name: "the next one fails", of: "qwen-token", has: "k1 k2", door: "/qwen-token" + chat, says: spent, next: fails, asked: "k1/key/v1/chat/completions k2/key/v1/chat/completions", lives: "k1", refused: true},
		{name: "the next one breaks off", of: "qwen-token", has: "k1 k2", door: "/qwen-token" + chat, says: spent, next: "breaks off", asked: "k1/key/v1/chat/completions k2/key/v1/chat/completions", lives: "k1"},
		{name: "the client names its account", of: "qwen-token", has: "k1 k2", door: "/qwen-token" + chat, says: spent, asks: "k1", asked: "k1/key/v1/chat/completions", lives: "k1", refused: true},
		{name: "the chat has got another place", of: "qwen-token", has: "k1 k2 k3", door: "/qwen-token" + chat, says: spent, moved: true, asked: "k1/key/v1/chat/completions k2/key/v1/chat/completions", lives: "k3"},
		{name: "another chat of Kimi's begins where much is left", of: "kimi", has: "l1 l2 l3", most: "l3", door: "/kimi/v1/messages", asked: "l1/key/v1/messages", lives: "l1", then: "/kimi/v1/messages", by: "l3"},
		{name: "two doors, and one count of chats", of: "qwen-token", has: "k1 k2", door: "/qwen-anthropic/v1/messages", asked: "k1/key/v1/messages", lives: "k1", then: "/qwen-token" + chat, by: "k2"},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				has, store := strings.Fields(row.has), newSessionStore(t)
				agent, _, _ := strings.Cut(strings.TrimPrefix(row.door, "/"), "/")
				if row.of == "codex" {
					agent = "codex"
				}
				var asked []string
				provider := bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					who := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					if r.Header.Get("X-XAI-Token-Auth") != "" {
						asked = append(asked, who+r.URL.Path+"(cli)")
					} else {
						asked = append(asked, who+r.URL.Path)
					}
					if who == has[1] && row.next == "breaks off" {
						half := paidAnswer(200, "application/json", nil)
						half.Body = io.NopCloser(io.MultiReader(strings.NewReader(`{"id":"ser`), iotest.ErrReader(io.ErrUnexpectedEOF)))
						return half, nil
					}
					if status, words, refuses := strings.Cut(map[string]string{has[0]: row.says, has[1]: row.next}[who], " "); refuses {
						code, _ := strconv.Atoi(status)
						return paidAnswer(code, "application/json", []byte(words)), nil
					}
					if row.moved {
						_, _ = store.Put(agent, "chat", has[2], "")
					}
					return paidAnswer(200, "application/json", []byte(`{"id":"served"}`)), nil
				})
				at := func(path string) string { return "https://provider.example.com" + path }
				server := Server{
					Sessions: store, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), MaxBodyBytes: 1024, Transport: provider,
					CodexUpstream: mustURL(t, at("/codex")), APIUpstream: mustURL(t, at("/api")),
					ProviderUpstreams: providers.Set{"grok": mustURL(t, at("/key")), "grok-subscription": mustURL(t, at("/login")), "kimi": mustURL(t, at("/key")),
						"qwen-token": mustURL(t, at("/key")), "qwen-anthropic": mustURL(t, at("/key"))},
				}
				if row.most != "" {
					server.UsageScoreTTL = time.Hour
					server.SchedulerRef.SetUpdatedAt(time.Time{}) // nobody has read them yet
					server.ScoreAccounts = func(_ context.Context, all []accounts.Account) (scores []selectacct.Score, fresh int) {
						for _, a := range all {
							left := map[bool]float64{true: 0.9, false: 0.1}[a.ID == row.most]
							scores = append(scores, selectacct.Score{AccountID: a.ID, Provider: a.Provider, Headroom: left, ShortHeadroom: left, Fresh: true})
						}
						return scores, len(scores)
					}
				}
				for _, id := range has {
					server.Accounts = append(server.Accounts, accounts.Account{ID: id, Provider: row.of, Token: id,
						AuthMode: map[byte]accounts.AuthMode{'l': accounts.AuthModeOAuth, 'k': accounts.AuthModeAPIKey}[id[0]]})
				}
				first := has[0]
				if row.gone {
					first = "gone"
				}
				if _, err := store.Put(agent, "chat", first, ""); err != nil {
					t.Fatal(err)
				}
				ask := func(door, chat, body string) string {
					asked = nil
					r := requestFromHere(http.MethodPost, door, strings.NewReader(body))
					r.Header.Set("X-Subrouter-Session", chat)
					if row.asks != "" {
						r.Header.Set("X-Subrouter-Account-ID", row.asks)
					}
					client := handles(server, r)
					if served := client.Code == http.StatusOK; served == row.refused {
						t.Errorf("the client gets %d %s", client.Code, client.Body)
					}
					return strings.Join(asked, " ")
				}
				if got := ask(row.door, "chat", turn); got != row.asked {
					t.Errorf("asked %s, want %s", got, row.asked)
				}
				if on, _ := store.Get(agent, "chat"); on.AccountID != row.lives {
					t.Errorf("the chat lives on %s, want %s", on.AccountID, row.lives)
				}
				if row.then != "" {
					if got := ask(row.then, "another", strings.Replace(turn, `"m"`, `"n"`, 1)); !strings.HasPrefix(got, row.by+"/") {
						t.Errorf("another chat is asked of %s, want %s", got, row.by)
					}
				}
			})
		})
	}
}

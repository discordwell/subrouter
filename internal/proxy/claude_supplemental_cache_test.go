package proxy

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

func passiveClaudeAccount(token, version string) accounts.Account {
	return accounts.Account{ID: "claude-test", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: token, CredentialVersion: version}
}

// limits is how much of each limit is used, as Anthropic's answers name them: "5h 30, 7d 12, 7d_oi 40". The last is Fable's.
// "7d_oi -1" says that it is used up, and not until when.
type limits string

func (l limits) each(do func(name string, used float64, rolls time.Time)) {
	for part := range strings.SplitSeq(string(l), ", ") {
		if name, used, ok := strings.Cut(part, " "); ok {
			percent, _ := strconv.ParseFloat(used, 64)
			do(name, percent, time.Now().Add(map[bool]time.Duration{true: time.Hour, false: 72 * time.Hour}[name == "5h"]))
		}
	}
}

func (l limits) headers() http.Header {
	header := http.Header{}
	l.each(func(name string, used float64, rolls time.Time) {
		prefix := "Anthropic-Ratelimit-Unified-" + name
		if used < 0 {
			header.Set(prefix+"-Status", "rejected")
			return
		}
		header.Set(prefix+"-Status", map[bool]string{false: "allowed", true: "rejected"}[used >= 100])
		header.Set(prefix+"-Utilization", fmt.Sprint(used/100))
		header.Set(prefix+"-Reset", strconv.FormatInt(rolls.Unix(), 10))
	})
	return header
}

// page is the same as the usage page has it. It names what is paid for too.
func (l limits) page() string {
	fields := []string{`"extra_usage":{"is_enabled":true,"utilization":3}`}
	l.each(func(name string, used float64, rolls time.Time) {
		field := map[string]string{"5h": "five_hour", "7d": "seven_day", "7d_oi": "seven_day_oauth_apps"}[name]
		fields = append(fields, fmt.Sprintf(`%q:{"utilization":%v,"resets_at":%q}`, field, used, rolls.UTC().Format(time.RFC3339)))
	})
	return "{" + strings.Join(fields, ",") + "}"
}

// askedAnthropic is what Anthropic says of one account: its usage page, and an answer to the small turn that asks Fable
// or Sonnet for their limits. A word in place of limits is a refusal.
type askedAnthropic struct {
	page, fable, sonnet limits
	asked               []string
}

func (a *askedAnthropic) RoundTrip(r *http.Request) (*http.Response, error) {
	what, says, sent := "page", a.page, []byte(nil)
	if r.Body != nil {
		sent, _ = io.ReadAll(r.Body)
	}
	if strings.HasSuffix(r.URL.Path, "/v1/messages") {
		if what, says = "sonnet", a.sonnet; strings.Contains(string(sent), "fable") {
			what, says = "fable", a.fable
		}
	}
	a.asked = append(a.asked, what)
	refuse := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: fmt.Sprint(status, " ", http.StatusText(status)), Header: http.Header{"Retry-After": {"1800"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if strings.Contains(string(sent), `"claude-fable-5-`) || strings.Contains(string(sent), `"claude-sonnet-5-`) {
		// The question names Claude Code 2.1.199, and to that Anthropic refuses each model that came later. Until 2026-12-29 each look
		// of a new worker sent two such.
		return refuse(400, `{"type":"error","error":{"type":"invalid_request_error","message":"a newer version of Claude Code is required"}}`)
	}
	switch says {
	case "broken":
		return refuse(500, `{"error":{"type":"api_error"}}`)
	case "throttled":
		return refuse(429, `{"error":{"type":"rate_limit_error"}}`)
	case "for a sign-in alone": // a setup token may not read the page
		return refuse(403, `{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile","details":{"error_code":"oauth_scope_insufficient"}}}`)
	case "not in the plan":
		return refuse(429, `{"error":{"type":"rate_limit_error","details":{"error_code":"credits_required"}}}`)
	case "no such model":
		return refuse(404, `{"type":"error","error":{"type":"not_found_error","message":"model"}}`)
	}
	if what == "page" {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(says.page()))}, nil
	}
	return &http.Response{StatusCode: 200, Header: says.headers(), Body: io.NopCloser(strings.NewReader(`{"type":"message"}`))}, nil
}

// What the daemon asks Anthropic about an account, what it knows of it then, and who gets the next chat. Each question for
// a limit is a turn that the account pays, and a page that is asked too often refuses for an hour. So the answers to the
// chats' own turns count too, whatever each names and in whatever order they come.
func TestWhatIsAskedAndKnownOfAnAccount(t *testing.T) {
	type (
		look struct { // somebody wants to know how the account stands
			asks, knows string
			takes       string // which new chats it gets, beside an account that has used most of its week
		}
		answer struct { // to a turn that began so long ago
			limits limits
			ago    time.Duration
			login  string // under which it went out, when another one has taken its place
		}
		signsIn string
		change  func(*askedAnthropic)
	)
	const stale = usageWindowsTTL + time.Second
	sound := askedAnthropic{page: "5h 30, 7d 12", fable: "5h 100, 7d 100, 7d_oi 40"}
	setup := func(fable, sonnet limits) askedAnthropic {
		return askedAnthropic{page: "for a sign-in alone", fable: fable, sonnet: sonnet}
	}
	for _, row := range []struct {
		name  string
		at    askedAnthropic
		steps []any
		filed bool // the login lies in a file, which says what it may do
	}{
		// The page counts for the account and the small turn for Fable alone: its refusal says nothing of the week.
		{"a page without Fable", sound, []any{look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}, look{"", "5h 30, 7d 12, fable 40", "opus fable"},
			change(func(a *askedAnthropic) { a.page, a.fable = "5h 65, 7d 13", "7d_oi 50" }), stale, look{"page fable", "5h 65, 7d 13, fable 50", "opus fable"}}, false},
		{"a page with Fable", askedAnthropic{page: "5h 30, 7d 12, 7d_oi 100"}, []any{look{"page", "5h 30, 7d 12, fable 100", "opus"}}, false},
		{"nothing is said of Fable", askedAnthropic{page: "5h 30, 7d 12"}, []any{look{"page fable", "5h 30, 7d 12, fable 0", "opus fable"}, stale, look{"page", "5h 30, 7d 12, fable 0", "opus fable"},
			claudeSupplementalProbeTTL, look{"page fable", "5h 30, 7d 12, fable 0", "opus fable"}}, false},
		{"a page that refuses", askedAnthropic{page: "throttled"}, []any{look{"page", "", ""}, stale, look{"", "", ""}}, false},
		{"another login", sound, []any{look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}, signsIn("another"), look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}}, false},

		// What the answers tell.
		{"an answer names Fable", sound, []any{answer{"7d_oi 20", time.Second, ""}, look{"page", "5h 30, 7d 12, fable 20", "opus fable"}}, false},
		{"it took twenty minutes", sound, []any{answer{"7d_oi 20", 20 * time.Minute, ""}, look{"page", "5h 30, 7d 12, fable 20", "opus fable"}}, false},
		{"an older one comes later", sound, []any{answer{"7d_oi 80", time.Second, ""}, answer{"7d_oi 10", time.Minute, ""}, look{"page", "5h 30, 7d 12, fable 80", "opus fable"}}, false},
		{"an answer names Opus alone", sound, []any{answer{"7d_opus 60", time.Second, ""}, look{"page fable", "5h 30, 7d 12, fable 40, opus 60", "opus fable"}}, false},
		{"one names Opus, and the next one Fable", sound, []any{answer{"7d_opus 60", time.Minute, ""}, answer{"7d_oi 20", time.Second, ""}, look{"page", "5h 30, 7d 12, fable 20, opus 60", "opus fable"}}, false},
		{"one says that Fable is used up, and not until when", sound, []any{answer{"7d_oi 20", time.Minute, ""}, answer{"7d_oi -1", time.Second, ""}, look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}}, false},
		{"an answer names all, and the next one a part", sound, []any{answer{"5h 90, 7d 20, 7d_oi 40", time.Minute, ""}, answer{"5h 70", time.Second, ""}, answer{"5h 10", time.Minute, ""},
			look{"", "5h 70, 7d 20, fable 40", "opus fable"}}, false},
		{"a part does not make the rest new", sound, []any{answer{"5h 20, 7d 20, 7d_oi 20", time.Second, ""}, 90 * time.Second, answer{"5h 25", time.Second, ""}, time.Minute,
			look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}}, false},
		{"answers of the login before", sound, []any{answer{"7d_oi 90", time.Second, ""}, signsIn("another"), answer{"7d_oi 90", 0, "login"}, look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}}, false},
		// Only the page has the account's saved resets, and the answers of a busy account once kept it from being read (PATCHES §167).
		{"a busy account", sound, []any{look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}, stale, answer{"5h 31, 7d 13, 7d_oi 41", time.Second, ""}, look{"page", "5h 30, 7d 12, fable 41", "opus fable"},
			change(func(a *askedAnthropic) { a.page = "throttled" }), stale, answer{"5h 32, 7d 14, 7d_oi 42", time.Second, ""}, look{"page", "5h 32, 7d 14, fable 42", "opus fable"}, look{"", "5h 32, 7d 14, fable 42", "opus fable"}}, false},
		{"the page fails, and the small turn is refused as if all were spent", sound, []any{look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"},
			change(func(a *askedAnthropic) { a.page = "broken" }), stale, look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}, look{"", "5h 30, 7d 12, fable 40", "opus fable"},
			stale, answer{"5h 35, 7d 13, 7d_oi 41", time.Second, ""}, look{"page fable", "5h 35, 7d 13, fable 41", "opus fable"}}, false},
		{"a busy account whose page fails", askedAnthropic{page: "5h 30, 7d 12", fable: "7d_oi 40"}, []any{look{"page fable", "5h 30, 7d 12, fable 40", "opus fable"}, change(func(a *askedAnthropic) { a.page = "broken" }), stale,
			answer{"5h 31, 7d 13, 7d_oi 41", time.Second, ""}, look{"page fable", "5h 31, 7d 13, fable 41", "opus fable"}, look{"", "5h 31, 7d 13, fable 41", "opus fable"}}, false},

		// A setup token is good for a year and may not read the page: Anthropic answers a few tries with an hour's 429. The small
		// turn is all there is, and on 2026-09-27 three such accounts with the most room took 0 of 120 chats of Opus.
		{"a setup token", setup("5h 10, 7d 4, 7d_oi 5", ""), []any{look{"page fable", "5h 10, 7d 4, fable 5", "opus fable"}, stale, look{"fable", "5h 10, 7d 4, fable 5", "opus fable"},
			signsIn("another"), look{"page fable", "5h 10, 7d 4, fable 5", "opus fable"}}, false},
		{"a setup token, as its file says", setup("5h 10, 7d 4, 7d_oi 5", ""), []any{look{"fable", "5h 10, 7d 4, fable 5", "opus fable"}}, true},
		{"and the small turn says nothing for once", setup("5h 10, 7d 4, 7d_oi 5", ""), []any{look{"page fable", "5h 10, 7d 4, fable 5", "opus fable"},
			change(func(a *askedAnthropic) { a.fable = "throttled" }), stale, look{"fable", "5h 10, 7d 4, fable 5", "opus fable"}}, false},
		{"and it never said anything", setup("throttled", "5h 10, 7d 10"), []any{look{"page fable", "", ""}}, false},
		// Its plan has no Fable, or Anthropic serves the Fable no more that the daemon asks (found 2026-12-28): then it got no chat.
		{"its plan has no Fable", setup("not in the plan", "5h 10, 7d 10"), []any{look{"page fable sonnet", "5h 10, 7d 10, fable 100", "opus"}}, false},
		{"nor any week left", setup("not in the plan", "5h 10, 7d 100"), []any{look{"page fable sonnet", "5h 10, 7d 100, fable 100", ""}}, false},
		{"nor a word of the rest", setup("not in the plan", "throttled"), []any{look{"page fable sonnet", "", ""}}, false},
		{"no Fable is served any more", setup("no such model", "5h 10, 7d 10"), []any{look{"page fable sonnet", "5h 10, 7d 10, fable 100", "opus"}}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := passiveClaudeAccount("login", "login")
				ref := &AccountRef{accounts: []accounts.Account{account}, claudeStore: agentclaude.Store{Dir: t.TempDir()}}
				if row.filed {
					account.Token = testSetupToken
					if err := ref.claudeStore.ImportProfileCredential(account.ID, agentclaude.SetupTokenCredential(account.Token, time.Now())); err != nil {
						t.Fatal(err)
					}
					account.Source = ref.claudeStore.ClaudeConfigDir(account.ID)
				}
				anthropic := row.at
				for n, step := range row.steps {
					switch step := step.(type) {
					case time.Duration:
						time.Sleep(step)
					case change:
						step(&anthropic)
					case signsIn:
						before := ref.accounts
						account = passiveClaudeAccount(string(step), string(step))
						ref.accounts = []accounts.Account{account}
						ref.invalidateReplacedAccountUsage(before, ref.accounts)
					case answer:
						from := account
						if step.login != "" {
							from = passiveClaudeAccount(step.login, step.login)
						}
						ref.observeClaudeQuotaHeaders(from, step.limits.headers(), time.Now().Add(-step.ago))
						time.Sleep(time.Millisecond)
					case look:
						anthropic.asked = nil
						windows, _, err := ref.FetchUsageWindowsCached(t.Context(), &http.Client{Transport: &anthropic}, account)
						if err != nil && authLikeUsageError(err.Error()) {
							t.Errorf("step %d: %v reads as a login that is refused", n, err)
						}
						var knows, takes []string
						for _, w := range windows {
							if w.ExtraUsage == nil {
								knows = append(knows, fmt.Sprintf("%s %.0f", strings.TrimPrefix(cmp.Or(w.Feature, w.Name), "claude-"), w.UsedPercent))
							}
						}
						slices.Sort(knows)
						week := func(name, model string, used float64) accounts.UsageWindow {
							return accounts.UsageWindow{Name: name, Feature: model, UsedPercent: used, LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAt: time.Now().Add(72 * time.Hour)}
						}
						other := accounts.Account{ID: "other", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}
						scores := selectacct.NewScheduler([]selectacct.Score{scoreFromUsageWindows(accounts.ProviderClaude, account.ID, windows),
							scoreFromUsageWindows(accounts.ProviderClaude, other.ID, []accounts.UsageWindow{week("7d", "", 85), week("opus-weekly", models.Opus, 40), week(fableWindow, models.Fable, 80)})})
						for _, model := range []string{models.Opus, models.Fable} {
							if picked, err := scores.ForModel(models.Pool(model)).Pick([]accounts.Account{other, account}); len(windows) > 0 && err == nil && picked.ID == account.ID {
								takes = append(takes, strings.TrimPrefix(model, "claude-"))
							}
						}
						if got := (look{strings.Join(anthropic.asked, " "), strings.Join(knows, ", "), strings.Join(takes, " ")}); got != step {
							t.Errorf("step %d: it asks %q, knows %q and takes %q (%v), want %q, %q and %q", n, got.asks, got.knows, got.takes, err, step.asks, step.knows, step.takes)
						}
					}
				}
			})
		})
	}
}

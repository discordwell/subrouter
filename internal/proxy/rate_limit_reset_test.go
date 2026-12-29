package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// emailFromTestJWT extracts the embedded email from a test "alg:none" JWT so a
// fake transport can serve different accounts from the same bearer token set.
func emailFromTestJWT(bearer string) string {
	token := strings.TrimPrefix(bearer, "Bearer ")
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Profile struct {
			Email string `json:"email"`
		} `json:"https://api.openai.com/profile"`
	}
	_ = json.Unmarshal(payload, &claims)
	return claims.Profile.Email
}

// whamResponder returns a fake RoundTrip that serves the wham usage, credits,
// and consume endpoints based on request path. consumeCounter is incremented
// when the consume endpoint is hit, and usage responses adapt post-consume.
func whamResponder(t *testing.T, consumeCounter *int, cookedBeforeReset bool) proxyRoundTripFunc {
	t.Helper()
	return proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		var body []byte
		switch req.URL.Path {
		case "/backend-api/wham/usage":
			consumed := *consumeCounter > 0
			used := 100
			limitReached := cookedBeforeReset
			resetAfter := 250000
			if consumed {
				used = 0
				limitReached = false
				resetAfter = 604800
			}
			body, _ = json.Marshal(map[string]any{
				"plan_type": "pro",
				"rate_limit": map[string]any{
					"limit_reached": limitReached,
					"secondary_window": map[string]any{
						"used_percent":         used,
						"limit_window_seconds": 604800,
						"reset_after_seconds":  resetAfter,
					},
				},
				"rate_limit_reset_credits": map[string]any{"available_count": 2 - *consumeCounter},
			})
		case "/backend-api/wham/rate-limit-reset-credits":
			body = []byte(`{"credits":[{"id":"RateLimitResetCredit_test","reset_type":"codex_rate_limits","status":"available"}]}`)
		case "/backend-api/wham/rate-limit-reset-credits/consume":
			if req.Method != http.MethodPost {
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: header, Body: io.NopCloser(nil), Request: req}, nil
			}
			*consumeCounter++
			body = []byte(`{"code":"reset","credit":{"id":"RateLimitResetCredit_test","status":"redeemed"}}`)
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: header, Body: io.NopCloser(nil), Request: req}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
	})
}

// storedPoolAccounts resolves saved accounts the way the daemon does at
// startup, so the Server under test routes over the same pool shape.
func storedPoolAccounts(t *testing.T, store accounts.CodexStore) []accounts.Account {
	t.Helper()
	stored, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	out := make([]accounts.Account, 0, len(stored))
	for i := range stored {
		account, ok := stored[i].Account(stored[i].SourcePath(store))
		if !ok {
			t.Fatalf("could not resolve stored account %q", stored[i].Email)
		}
		out = append(out, account)
	}
	return out
}

func newTestSessionStore(t *testing.T) *session.Store {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// Somebody asks for a Codex reset twice, or the daemon and somebody do, while OpenAI's
// page still shows the spent week. One reset is used for it, where two were (2026-12-28), and
// `sr reset`, which picks the account itself, goes on to the next one.
func TestAskingTwiceUsesOneResetForOneWeek(t *testing.T) {
	for query, accountsReset := range map[string]int{"email=" + heldCodex: 1, "email=" + heldCodex + "&anytime=true": 1, "best=true": 2, "all=true": 2} {
		t.Run(query, func(t *testing.T) {
			f := newCodexClaimFake(t, map[string]*codexClaimAccount{
				heldCodex:  {used: 100, credits: heldCodexCredits("credit-0", "credit-1")},
				spareCodex: {used: 100, credits: heldCodexCredits("credit-2", "credit-3")},
			})
			f.behind = 1000
			ask := func() string {
				answer := httptest.NewRecorder()
				f.server.Handler().ServeHTTP(answer, loopbackAdminRequest(http.MethodPost, "/_subrouter/rate-limit-reset?"+query, nil))
				return answer.Body.String()
			}
			var both sync.WaitGroup
			both.Go(func() { ask() })
			both.Go(func() { ask() })
			both.Wait()
			last := ask()
			if consumes, _ := f.counts(); consumes != accountsReset || f.accounts[heldCodex].used != 0 {
				t.Errorf("%d resets used for %d spent weeks; the last answer is %s", consumes, accountsReset, last)
			}
			if !strings.HasPrefix(query, "email") {
				return
			}
			// A page that still says so later is right, and he gets the next one.
			memory := f.server.AccountRef.sharedAutoResets()
			memory.mu.Lock()
			memory.now = func() time.Time { return time.Now().Add(claimShownWithin) }
			memory.mu.Unlock()
			later := ask()
			if consumes, _ := f.counts(); consumes != 2 {
				t.Errorf("%d resets used when the page still shows a spent week %s later: %s", consumes, claimShownWithin, later)
			}
		})
	}
}

// Somebody asks for a reset and names no account. A credit goes to spent weeks alone, also where
// OpenAI says of one that no limit is reached (#363), and never to five spent hours, which come
// back by themselves. One that is lost soon goes first, and then the longest wait. The command
// sees by weekly_wait_seconds that the daemon knows min_wait_seconds. Who asks for nothing gets nothing.
func TestAResetWithoutANameGoesWhereItGivesMost(t *testing.T) {
	const day = 24 * time.Hour
	for query, want := range map[string]struct {
		used, listed string
		status       int
	}{
		"":          {"", "", http.StatusBadRequest},
		"best=true": {"ends", "ends", http.StatusOK},
		"all=true":  {"ends long soon", "ends long soon", http.StatusOK},
		"all=true&min_wait_seconds=86400&dry_run=1": {"", "ends long", http.StatusOK},
		"all=true&min_wait_seconds=-1":              {"", "", http.StatusBadRequest},
	} {
		t.Run(query, func(t *testing.T) {
			pool := map[string]*codexClaimAccount{}
			for _, a := range []struct {
				name             string
				used             float64
				window, wait, is time.Duration
			}{{"soon", 100, 7 * day, 5 * time.Hour, day}, {"long", 100, 7 * day, 5 * day, 20 * day}, {"ends", 100, 7 * day, 2 * day, 6 * time.Hour},
				{"hours", 100, 5 * time.Hour, 2 * time.Hour, day}, {"healthy", 5, 7 * day, 5 * day, day}} {
				pool[a.name+"@example.com"] = &codexClaimAccount{used: a.used, window: int64(a.window.Seconds()), resetAfter: int64(a.wait.Seconds()),
					credits: []accounts.RateLimitResetCredit{autoResetTestCredit("credit-"+a.name, a.is)}}
			}
			f := newCodexClaimFake(t, pool)
			f.server.AccountRef.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				response, err := f.chatgpt(req)
				body, _ := io.ReadAll(response.Body)
				if bytes.Contains(body, []byte(`"limit_window_seconds":604800`)) {
					body = bytes.Replace(body, []byte(`"limit_reached":true`), []byte(`"limit_reached":false`), 1)
				}
				response.Body = io.NopCloser(bytes.NewReader(body))
				return response, err
			})}
			answer := httptest.NewRecorder()
			f.server.Handler().ServeHTTP(answer, loopbackAdminRequest(http.MethodPost, "/_subrouter/rate-limit-reset?"+query, nil))
			var said struct {
				Results []struct {
					Email string `json:"email"`
					Wait  int64  `json:"weekly_wait_seconds"`
				} `json:"results"`
			}
			_ = json.Unmarshal(answer.Body.Bytes(), &said)
			var listed, used []string
			for _, result := range said.Results {
				name := strings.TrimSuffix(result.Email, "@example.com")
				if listed = append(listed, name); f.accounts[result.Email].credits[0].Status != "available" {
					used = append(used, name)
				}
				if result.Wait == 0 {
					t.Errorf("no wait is named for %s", name)
				}
			}
			if consumes, _ := f.counts(); answer.Code != want.status || strings.Join(listed, " ") != want.listed || strings.Join(used, " ") != want.used || consumes != len(used) {
				t.Errorf("%d: %v listed, %v and %d credits used, want %+v: %s", answer.Code, listed, used, consumes, want, answer.Body)
			}
		})
	}
}

// `sr reset --list` has the credits that are left, under the name that a redeem takes.
func TestTheListOfResetsHasTheOnesThatAreLeft(t *testing.T) {
	credits := heldCodexCredits("used", "left")
	credits[0].Status = "redeemed"
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 40, credits: credits}})
	answer := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(answer, loopbackAdminRequest(http.MethodGet, "/_subrouter/reset-credits", nil))
	var page struct{ Accounts []ResetCreditsAccount }
	if err := json.Unmarshal(answer.Body.Bytes(), &page); err != nil || len(page.Accounts) != 1 || page.Accounts[0].Email != heldCodex ||
		page.Accounts[0].Count != 1 || len(page.Accounts[0].Credits) != 1 || page.Accounts[0].Credits[0].ID != "left" {
		t.Errorf("the list says %s, %v", answer.Body, err)
	}
}

// The daemon finds an account whose key is a hash by its address too, which is the name that lists
// show (2026-12-23, §170.3). Our own command sends the key, so no story comes by here.
func TestARedeemByNameFindsAnOwnerKeyedRecord(t *testing.T) {
	stored := proxyStoredOAuthAccount("alice@example.com", "alice", time.Now().Add(time.Hour))
	stored.Email = "codex-owner-aaaa"
	store := accounts.CodexStore{Dir: t.TempDir()}
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(store, nil, nil)
	for name, want := range map[string]bool{"alice@example.com": true, "Alice@example.com": true, "codex-owner-aaaa": true, "alice": false} {
		if account, ok, err := ref.ResolvedAccount(t.Context(), name); err != nil || ok != want || ok && account.ID != "codex-owner-aaaa" {
			t.Errorf("%q: %q, %v, %v", name, account.ID, ok, err)
		}
	}
}

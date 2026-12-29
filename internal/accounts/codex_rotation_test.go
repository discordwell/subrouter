package accounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// rotatingOAuthServer gives a new refresh token for the one that it gave last, and refuses every other, as OpenAI does.
type rotatingOAuthServer struct {
	mu                       sync.Mutex
	live                     string
	exchanges, reuseAttempts atomic.Int32
}

func newRotatingOAuthServer(initial string) *rotatingOAuthServer {
	return &rotatingOAuthServer{live: initial}
}

func (s *rotatingOAuthServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var asked struct {
			RefreshToken string `json:"refresh_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		s.mu.Lock()
		defer s.mu.Unlock()
		if asked.RefreshToken != s.live {
			s.reuseAttempts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"refresh_token_reused","message":"Your refresh token has already been used to generate a new access token."}}`)
			return
		}
		s.live = fmt.Sprintf("refresh-gen-%d", s.exchanges.Add(1))
		token := testJWT("chain@example.com", time.Now().Add(time.Hour))
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": token, "refresh_token": s.live, "id_token": token})
	}))
	previous := codexOAuthTokenURL
	codexOAuthTokenURL = server.URL
	t.Cleanup(func() { codexOAuthTokenURL = previous; server.Close() })
	return server
}

func testJWT(email string, expiry time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	claims := fmt.Sprintf(`{"email":%q,"exp":%d}`, email, expiry.Unix())
	return header + "." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
}

func seedChainAccount(t *testing.T, store CodexStore, email, refresh string) {
	t.Helper()
	if err := store.SaveStored(StoredCodexAccount{
		Email:    email,
		Provider: ProviderCodex,
		Auth: CodexAuthFile{Tokens: &CodexTokens{
			// Already expired, so every refresh call actually exchanges.
			AccessToken:  testJWT(email, time.Now().Add(-time.Hour)),
			RefreshToken: refresh,
			IDToken:      testJWT(email, time.Now().Add(time.Hour)),
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

func storedRefreshToken(t *testing.T, store CodexStore, email string) string {
	t.Helper()
	account, ok, err := store.FindStored(email)
	if err != nil || !ok {
		t.Fatalf("account missing after refresh: ok=%v err=%v", ok, err)
	}
	if account.Auth.Tokens == nil {
		t.Fatal("account has no tokens after refresh")
	}
	return account.Auth.Tokens.RefreshToken
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Ten turns find one login over, and OpenAI is asked once: whoever sends a spent refresh token ends the login. 11 of 12 shared
// accounts died of that.
func TestTenTurnsRenewALoginOnce(t *testing.T) {
	openAI := newRotatingOAuthServer("refresh-gen-0")
	openAI.start(t)
	store := CodexStore{Dir: t.TempDir()}
	seedChainAccount(t, store, "chain@example.com", "refresh-gen-0")
	account, _, err := store.FindStoredKey("chain@example.com")
	if err != nil {
		t.Fatal(err)
	}
	var turns sync.WaitGroup
	for range 10 {
		turns.Go(func() {
			if _, _, err := store.RefreshStoredIfExpired(context.Background(), nil, account); err != nil {
				t.Error(err)
			}
		})
	}
	turns.Wait()
	if renewed, refused := openAI.exchanges.Load(), openAI.reuseAttempts.Load(); renewed != 1 || refused != 0 {
		t.Errorf("renewed %d times and refused %d times, want once", renewed, refused)
	}
	// The worker of the build before waits at the same file while the new one takes over.
	if _, err := os.Stat(filepath.Join(store.Dir, ".chain@example.com.json.lock")); err != nil {
		t.Errorf("a worker of another build knows no such lock: %v", err)
	}
}

// OpenAI has spent the old refresh token, so the new one gets into the record: though the turn that asked has gone, whatever lies
// beside the record (one torn file cost every other login its renewal, 2026-12-22), and when the folder is there again only after
// a moment.
func TestARenewedLoginIsKept(t *testing.T) {
	const email = "chain@example.com"
	write := func(name, body string) func(string) error {
		return func(dir string) error { return os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600) }
	}
	for name, spoil := range map[string]func(dir string) error{
		"a torn record":                 write("tin@example.com.json", `{"email":"tin@exa`),
		"an empty record":               write("tin@example.com.json", ""),
		"a torn list of Claude's costs": write(ClaudeCostStateFile, `{"keys":`),
		"a folder":                      func(dir string) error { return os.Mkdir(filepath.Join(dir, "tin@example.com.json"), 0o700) },
		"a second record of one name": func(dir string) error {
			if _, err := os.Stat(filepath.Join(dir, "CHAIN@example.com.json")); err == nil {
				return nil // this file system knows no case
			}
			return write("CHAIN@example.com.json", `{"email":"CHAIN@example.com"}`)(dir)
		},
		"no folder for a moment": nil,
	} {
		t.Run(name, func(t *testing.T) {
			store := CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
			newRotatingOAuthServer("refresh-gen-0").start(t)
			seedChainAccount(t, store, email, "refresh-gen-0")
			account, _, err := store.FindStoredKey(email)
			if spoil != nil {
				err = errors.Join(err, spoil(store.Dir))
			}
			if err != nil {
				t.Fatal(err)
			}
			ctx, leave := context.WithCancel(context.Background())
			client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				leave()
				if spoil == nil {
					away := store.Dir + "-away"
					if err := errors.Join(os.Rename(store.Dir, away), os.WriteFile(store.Dir, nil, 0o600)); err != nil {
						t.Error(err)
					}
					time.AfterFunc(400*time.Millisecond, func() { _ = errors.Join(os.Remove(store.Dir), os.Rename(away, store.Dir)) })
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			if _, _, err := store.RefreshStored(ctx, client, account); err != nil {
				t.Errorf("the renewal failed: %v", err)
			}
			if got := storedRefreshToken(t, store, email); got != "refresh-gen-1" {
				t.Errorf("the record holds %q, and OpenAI has spent that one", got)
			}
		})
	}
}

// Until the request is on its way its clock is short, and then it is long: the refresh token is spent and the answer has the
// next one. Neither is endless, and a worker that is told to leave has two minutes for both (cmd/subrouter/supervisor.go).
func TestAnExchangeHasTwoClocks(t *testing.T) {
	if exchangeAnswer < 90*time.Second || exchangeAnswer+codexSaveTimeout > 115*time.Second {
		t.Errorf("%s for the answer and %s to save it", exchangeAnswer, codexSaveTimeout)
	}
	reach, answer := exchangeReach, exchangeAnswer
	defer func() { exchangeReach, exchangeAnswer = reach, answer }()
	gone := roundTrip(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	const never = time.Hour
	for name, c := range map[string]struct {
		transport             http.RoundTripper
		thinks, reach, answer time.Duration
		answers               bool
	}{
		"a network that is gone":          {transport: gone, reach: 50 * time.Millisecond, answer: never},
		"a provider that thinks for long": {transport: http.DefaultTransport, thinks: 400 * time.Millisecond, reach: 100 * time.Millisecond, answer: never, answers: true},
		"a provider that says nothing":    {transport: http.DefaultTransport, thinks: 5 * time.Second, reach: never, answer: 100 * time.Millisecond},
	} {
		exchangeReach, exchangeAnswer = c.reach, c.answer
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(c.thinks):
			case <-r.Context().Done():
			}
			_, _ = io.WriteString(w, "answer")
		}))
		req, _ := http.NewRequest(http.MethodPost, server.URL, nil)
		done := make(chan error, 1)
		go func() {
			_, body, err := Exchange(context.Background(), &http.Client{Transport: c.transport}, req)
			if err == nil && string(body) != "answer" {
				err = errors.New("another answer")
			}
			done <- err
		}()
		select {
		case err := <-done:
			if (err == nil) != c.answers {
				t.Errorf("%s: the exchange ended with %v", name, err)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("%s: the exchange has no end", name)
		}
		server.Close()
	}
}

// A new sign-in finds a torn record again under its old name, and the torn file is kept beside it (2026-12-22).
func TestASignInRepairsARecordThatCannotBeRead(t *testing.T) {
	const id = "tin@example.com"
	store := CodexStore{Dir: t.TempDir()}
	record := StoredCodexAccount{Email: id, Auth: ownerAuth(id, "user-tin", "ws-tin", "1")}
	path := record.SourcePath(store)
	if err := errors.Join(store.SaveStored(record), os.Truncate(path, 200)); err != nil {
		t.Fatal(err)
	}
	torn, _ := os.ReadFile(path)
	again := ownerAuth(id, "user-tin", "ws-tin", "2")
	account, _, err := store.ResolveCodexOAuthAccount(again)
	if err := errors.Join(err, store.SaveStored(account)); err != nil {
		t.Fatal(err)
	}
	if got := storedRefreshToken(t, store, id); got != again.Tokens.RefreshToken {
		t.Errorf("the account holds %q, want the new login under its old name", got)
	}
	kept, _ := filepath.Glob(path + ".corrupt-*")
	if len(kept) != 1 {
		t.Fatalf("kept %v, want the old file beside the new one", kept)
	}
	if body, _ := os.ReadFile(kept[0]); string(body) != string(torn) {
		t.Error("the kept file is not the old one")
	}
}

// Upstream's guard for a state folder that was copied to a second server that runs too (its #129): both would show OpenAI the same
// refresh token, and the login ends. With host_id only the host that has the login renews it, or gives it to Codex, and config.json,
// which lies in the folder and is copied with it, names no other machine.
func TestACopiedFolderRenewsNoClaimedLogin(t *testing.T) {
	const email = "chain@example.com"
	state := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", state)
	t.Setenv("CODEX_HOME", t.TempDir())
	is := func(file string) {
		if err := os.WriteFile(filepath.Join(state, "config.json"), []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	openAI := newRotatingOAuthServer("refresh-gen-0")
	openAI.start(t)
	store := CodexStore{Dir: t.TempDir()}
	is(`{}`)
	seedChainAccount(t, store, email, "refresh-gen-0") // from before the setting
	name := "one"
	if err := config.Change(state, "", func(set *config.Settings) error { return config.Set(set, "host_id", &name) }); err != nil {
		t.Fatal(err)
	}
	if claimed, err := store.ClaimLogins(); claimed != 1 || err != nil {
		t.Fatalf("%d logins are claimed (%v), want the one that there is", claimed, err)
	}
	here, err := os.ReadFile(filepath.Join(state, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for machine, c := range map[string]struct {
		file   string
		renews bool
	}{
		"this one":                      {string(here), true},
		"a copy of the folder":          {`{"host_id":"one@00000000"}`, false},
		"another name":                  {`{"host_id":"two"}`, false},
		"no name":                       {`{}`, false},
		"the name, in a file by itself": {`{"host_id":"ONE"}`, true},
	} {
		is(c.file)
		account, _, _ := store.FindStored(email)
		asked := openAI.exchanges.Load() + openAI.reuseAttempts.Load()
		_, renewed, err := store.RefreshStored(t.Context(), nil, account)
		if renewed != c.renews || errors.As(err, new(*CodexForeignHostClaimError)) == c.renews || (openAI.exchanges.Load()+openAI.reuseAttempts.Load() > asked) != c.renews {
			t.Errorf("%s: renewed %t, %v", machine, renewed, err)
		}
		if _, _, err := store.SwitchActiveStored(email); (err == nil) != c.renews {
			t.Errorf("%s: a switch gives the login to Codex: %v", machine, err)
		}
	}
	// Whoever signs in again has a login of its own.
	is(`{"host_id":"two"}`)
	fresh := testJWT(email, time.Now().Add(time.Hour))
	if err := store.SaveStored(StoredCodexAccount{Email: email, Provider: ProviderCodex, Auth: CodexAuthFile{Tokens: &CodexTokens{AccessToken: fresh, RefreshToken: "of-its-own", IDToken: fresh}}}); err != nil {
		t.Fatal(err)
	}
	if account, _, _ := store.FindStored(email); account.HostClaim == nil || account.HostClaim.Host != "two" {
		t.Errorf("after a sign-in there the login is claimed by %+v", account.HostClaim)
	}
}

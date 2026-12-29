package claude

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two processes find one login over at the same moment: the worker that leaves and the one that comes at each update, or the
// daemon and `sr`. Anthropic takes a refresh token once, so one of them sends it and the other goes by what that one has got.
func TestTwoProcessesRenewALoginOnce(t *testing.T) {
	const at, in = "SUBROUTER_TEST_TOKEN_URL", "SUBROUTER_TEST_STORE"
	swapKeychain(t, newFakeKeychain())
	store := Store{Dir: cmp.Or(os.Getenv(in), t.TempDir())}
	if url := os.Getenv(at); url != "" { // one of the two
		oauthTokenURL = url
		profile, _ := store.FindProfile("pool")
		if err := os.WriteFile(filepath.Join(store.Dir, fmt.Sprintf("begins-%d", os.Getpid())), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if account, _, err := store.RefreshCredentialIfExpired(t.Context(), http.DefaultClient, profile); err != nil || account.Token != "access-1" {
			t.Fatalf("it goes on with %q (%v)", account.Token, err)
		}
		return
	}
	if err := store.ImportProfileCredential("pool", CredentialInfo{AccessToken: "access-0", RefreshToken: "refresh-0", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]string
		_ = json.NewDecoder(r.Body).Decode(&request)
		if asked.Add(1) > 1 || request["refresh_token"] != "refresh-0" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		for begun := 0; begun < 2 && r.Context().Err() == nil; time.Sleep(10 * time.Millisecond) {
			both, _ := filepath.Glob(filepath.Join(store.Dir, "begins-*"))
			begun = len(both)
		}
		time.Sleep(200 * time.Millisecond) // for the second to ask as well, if nothing holds it back
		_, _ = fmt.Fprint(w, `{"access_token":"access-1","refresh_token":"refresh-1","expires_in":3600}`)
	}))
	defer anthropic.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var two sync.WaitGroup
	for range 2 {
		two.Go(func() {
			process := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
			process.Env = append(os.Environ(), at+"="+anthropic.URL, in+"="+store.Dir)
			if out, err := process.CombinedOutput(); err != nil {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
	two.Wait()
	if stored, err := store.ReadCredential(t.Context(), store.ClaudeConfigDir("pool")); err != nil || stored == nil || stored.RefreshToken != "refresh-1" || asked.Load() != 1 {
		t.Errorf("Anthropic was asked %d times, and the login is %+v (%v)", asked.Load(), stored, err)
	}
}

// Anthropic has spent the old refresh token, so the new one is kept though the turn that asked has gone, and though Claude Code
// writes the plan of the same login into its file meanwhile. That stays too.
func TestARenewedLoginIsKeptWhateverHappensMeanwhile(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	ctx, leave := context.WithCancel(context.Background())
	endpoint := &countingEndpoint{during: func() {
		leave()
		if err := writeLoginFile(configDir, &CredentialInfo{
			AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(30 * time.Second).UnixMilli(),
			SubscriptionType: "max", RateLimitTier: "default_claude_max_20x", Scopes: []string{"user:inference", "user:profile"},
		}); err != nil {
			t.Error(err)
		}
	}}
	if account, renewed, err := store.RefreshCredentialIfExpired(ctx, endpoint.client(), profile); err != nil || !renewed || account.Token != "subrouter-access" {
		t.Errorf("renewed %v, and served with %q (%v)", renewed, account.Token, err)
	}
	stored, err := store.ReadCredential(context.Background(), configDir)
	if err != nil || stored == nil || stored.AccessToken != "subrouter-access" || stored.RefreshToken != "subrouter-refresh" || stored.ExpiresAt < time.Now().Add(7*time.Hour).UnixMilli() ||
		stored.SubscriptionType != "max" || stored.RateLimitTier != "default_claude_max_20x" || len(stored.Scopes) != 2 {
		t.Errorf("the login is %+v (%v), want the new tokens with their eight hours, and the plan", stored, err)
	}
}

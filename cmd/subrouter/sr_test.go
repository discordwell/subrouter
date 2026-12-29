package main

import (
	"bytes"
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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	baseaccount "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/mattn/go-runewidth"
)

type fakeGrokStore struct {
	authorized bool
	saved      bool
	removed    bool
	credential agentgrok.CredentialInfo
	account    baseaccount.Account
}

func (s *fakeGrokStore) Authorize(context.Context, *http.Client, io.Writer) (agentgrok.CredentialInfo, error) {
	s.authorized = true
	return s.credential, nil
}

func (s *fakeGrokStore) SaveCredential(credential agentgrok.CredentialInfo) (baseaccount.Account, error) {
	s.saved = true
	s.credential = credential
	return s.account, nil
}

func (s *fakeGrokStore) RemoveCredential() (baseaccount.Account, bool, error) {
	if s.account.ID == "" {
		return baseaccount.Account{}, false, nil
	}
	removed := s.account
	s.account = baseaccount.Account{}
	s.removed = true
	return removed, true, nil
}

func (s *fakeGrokStore) ListAccounts(context.Context) ([]baseaccount.Account, error) {
	if s.account.ID == "" {
		return nil, nil
	}
	return []baseaccount.Account{s.account}, nil
}

func TestGrokSignInAuthorizesThenPublishesWithoutPrintingIdentityOrTokens(t *testing.T) {
	root := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	fake := &fakeGrokStore{
		credential: agentgrok.CredentialInfo{
			AccessToken: "secret-access", RefreshToken: "secret-refresh",
			ExpiresAt: time.Now().Add(time.Hour), Email: "private@example.com",
		},
		account: baseaccount.Account{
			ID: "grok-subscription", Provider: baseaccount.ProviderGrok,
			AuthMode: baseaccount.AuthModeOAuth, Token: "secret-access",
		},
	}
	var out bytes.Buffer
	runner := srRunner{store: store, out: &out, grok: fake}
	if err := runner.grokSignIn(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !fake.authorized || !fake.saved {
		t.Fatalf("authorize=%v saved=%v, want both lifecycle stages", fake.authorized, fake.saved)
	}
	if _, err := os.Stat(filepath.Join(store.StoreDir(), ".account-generation")); err != nil {
		t.Fatalf("Grok add did not publish account generation: %v", err)
	}
	message := out.String()
	for _, secret := range []string{"secret-access", "secret-refresh", "private@example.com"} {
		if strings.Contains(message, secret) {
			t.Fatalf("public success text leaked %q: %q", secret, message)
		}
	}
	if !strings.Contains(message, "Added Grok subscription account") {
		t.Fatalf("success text = %q", message)
	}
}

func TestListHidesStableCodexKeysUnlessRequested(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.CodexStore{Dir: filepath.Join(home, "accounts")}
	for index, workspace := range []string{"workspace-one", "workspace-two"} {
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email:   fmt.Sprintf("codex-owner-%d", index+1),
			AddedAt: "2026-01-01T00:00:00Z",
			Auth:    testCodexAuth("owner@example.com", workspace),
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.SaveStored(accounts.StoredCodexAccount{Email: "apikey:work", AddedAt: "2026-01-01T00:00:00Z", Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-test"}}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	runner := srRunner{program: "sr", store: store, out: &out}
	if err := runner.list(nil); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	// One email's two workspaces are told apart by workspace, as sr status
	// names them (PATCHES §136), so no IDs hint is needed to tell them apart.
	if !strings.Contains(text, "owner@example.com (workspace workspace-one)") || !strings.Contains(text, "owner@example.com (workspace workspace-two)") {
		t.Fatalf("default list = %q, want email with each workspace", text)
	}
	if strings.Contains(text, "codex-owner-1") || strings.Contains(text, "codex-owner-2") {
		t.Fatalf("default list leaked stable IDs: %q", text)
	}

	out.Reset()
	if err := runner.list([]string{"--ids"}); err != nil {
		t.Fatal(err)
	}
	text = out.String()
	if !strings.Contains(text, ") [codex-owner-1]") || !strings.Contains(text, ") [codex-owner-2]") || !strings.Contains(text, "work (api key) [apikey:work]") {
		t.Fatalf("ID list = %q, want explicit stable IDs", text)
	}

	// Two records no workspace tells apart still share a name, and the list
	// points at --ids.
	for _, key := range []string{"codex-owner-3", "codex-owner-4"} {
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email: key, AddedAt: "2026-01-01T00:00:00Z", Auth: testCodexAuth("same@example.com", ""),
		}); err != nil {
			t.Fatal(err)
		}
	}
	out.Reset()
	if err := runner.list(nil); err != nil {
		t.Fatal(err)
	}
	text = out.String()
	if strings.Count(text, "  same@example.com (") != 2 || !strings.Contains(text, "sr list --ids") {
		t.Fatalf("default list = %q, want the shared email and the IDs hint", text)
	}
	if strings.Contains(text, "codex-owner-3") || strings.Contains(text, "codex-owner-4") {
		t.Fatalf("default list leaked stable IDs: %q", text)
	}
}

// A login that is made here for a box arrives there whole: three tokens under the account's own key. Its command once took the word
// codex for an unexpected argument.
func TestRemoteAddCodexUploadsTheNewLogin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var uploaded serverAccountImportRequest
	var uploadCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/_subrouter/accounts" { // whether it held the account already (PATCHES §136)
			_, _ = io.WriteString(w, `[]`)
			return
		}
		if req.URL.Path != "/_subrouter/account-import" {
			t.Errorf("path = %q, want account import endpoint", req.URL.Path)
			http.NotFound(w, req)
			return
		}
		switch req.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"ok":true}`)
		case http.MethodPost:
			if err := json.NewDecoder(req.Body).Decode(&uploaded); err != nil {
				t.Error("could not decode account import payload")
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			uploadCount++
			_, _ = io.WriteString(w, `{"ok":true}`)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	auth := testCodexAuth("device@example.com", "acct_device")
	identifier, err := accounts.CodexOAuthIdentifier(auth)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "codex", "--device-auth"}, {"add", "codex"}} {
		uploadCount = 0
		fake := &recordingSRCommandRunner{loginAuth: auth}
		runner := srRunner{program: "sr", out: io.Discard, errOut: io.Discard, cmd: fake}
		if err := runner.addCodexToServer(t.Context(), srServerConfig{Name: "test", URL: server.URL}, args[2:]); err != nil {
			t.Fatalf("sr %v: %v", args, err)
		}
		if device := fake.hasCommand("codex", "login", "--device-auth"); device != (len(args) == 3) || !device && !fake.hasCommand("codex", "login") {
			t.Fatalf("sr %v ran %#v", args, fake.commands)
		}
	}
	codexPresent := uploaded.Codex != nil
	accountIDMatches := codexPresent && uploaded.Codex.Email == identifier
	completeTokens := codexPresent && uploaded.Codex.Auth.Tokens != nil &&
		uploaded.Codex.Auth.Tokens.AccessToken != "" &&
		uploaded.Codex.Auth.Tokens.RefreshToken != "" &&
		uploaded.Codex.Auth.Tokens.IDToken != ""
	if uploadCount != 1 || uploaded.Provider != accounts.ProviderCodex || !codexPresent || !accountIDMatches || !completeTokens {
		// Never include the decoded request in a failure message: it contains the
		// OAuth access, refresh, and ID tokens sent for account import.
		t.Fatalf("account import validation failed: count=%d providerMatches=%t codexPresent=%t accountIDMatches=%t completeTokens=%t", uploadCount, uploaded.Provider == accounts.ProviderCodex, codexPresent, accountIDMatches, completeTokens)
	}
}

func TestGrokRemovePublishesAccountGeneration(t *testing.T) {
	root := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	fake := &fakeGrokStore{account: baseaccount.Account{
		ID: "grok-subscription", Provider: baseaccount.ProviderGrok, AuthMode: baseaccount.AuthModeOAuth,
	}}
	var out bytes.Buffer
	runner := srRunner{store: store, out: &out, grok: fake}
	if err := runner.remove(t.Context(), "grok-subscription", false); err != nil {
		t.Fatal(err)
	}
	if !fake.removed {
		t.Fatal("Grok credential was not removed")
	}
	if _, err := os.Stat(filepath.Join(store.StoreDir(), ".account-generation")); err != nil {
		t.Fatalf("Grok removal did not publish account generation: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "Removed account: grok-subscription") {
		t.Fatalf("removal output = %q", got)
	}
}

func TestGrokRemoveAcceptsDisplayedEmail(t *testing.T) {
	root := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	fake := &fakeGrokStore{account: baseaccount.Account{
		ID: "grok-subscription", Provider: baseaccount.ProviderGrok,
		AuthMode: baseaccount.AuthModeOAuth, Email: "shown@example.com",
		Label: "Grok (shown@example.com)",
	}}
	runner := srRunner{store: store, out: io.Discard, grok: fake}
	if err := runner.remove(t.Context(), "shown@example.com", false); err != nil {
		t.Fatal(err)
	}
	if !fake.removed {
		t.Fatal("displayed Grok email did not remove the subscription account")
	}
}

func TestGrokRemoveRejectsEmailSharedWithStoredAccount(t *testing.T) {
	root := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "shared@example.com",
		Auth:  accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "codex-key"},
	}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGrokStore{account: baseaccount.Account{
		ID: "grok-subscription", Provider: baseaccount.ProviderGrok,
		AuthMode: baseaccount.AuthModeOAuth, Email: "shared@example.com",
	}}
	runner := srRunner{store: store, out: io.Discard, grok: fake}
	err := runner.remove(t.Context(), "shared@example.com", false)
	if err == nil || !strings.Contains(err.Error(), "matches both") || !strings.Contains(err.Error(), "grok-subscription") {
		t.Fatalf("ambiguous removal error = %v", err)
	}
	if fake.removed {
		t.Fatal("ambiguous selector removed the Grok credential")
	}
	if _, ok, err := store.FindStored("shared@example.com"); err != nil || !ok {
		t.Fatalf("ambiguous selector removed stored account: ok=%v err=%v", ok, err)
	}
}

func TestLocalKimiRemovalPublishesAccountGeneration(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("SUBROUTER_STATE_DIR", root)
	store := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
	if _, err := agentkimi.DefaultStore().SaveManagedCredential("work", agentkimi.CredentialInfo{
		AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runner := srRunner{store: store, out: &out}
	if err := runner.kimiCommand(t.Context(), []string{"remove", "work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(store.StoreDir(), ".account-generation")); err != nil {
		t.Fatalf("Kimi removal did not publish the shared account generation: %v", err)
	}
	if _, ok, err := agentkimi.DefaultStore().ReadManagedCredential("work", time.Now()); err != nil || ok {
		t.Fatalf("Kimi profile remains after removal (ok=%v err=%v)", ok, err)
	}
}

func srJSONResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

// Nothing else holds that sr names a login of Kimi that is torn, and shows the others beside it.
func TestKimiListPrintsHealthyProfilesAlongsidePartialWarning(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(root, "state"))
	store := agentkimi.DefaultStore()
	if _, err := store.SaveManagedCredential("healthy", agentkimi.CredentialInfo{
		AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	brokenName := base64.RawURLEncoding.EncodeToString([]byte("broken")) + ".json"
	brokenPath := filepath.Join(root, "state", "kimi", brokenName)
	if err := os.WriteFile(brokenPath, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	runner := srRunner{store: accounts.CodexStore{Dir: filepath.Join(root, "state", "codex", "accounts")}, out: &out, errOut: &errOut}
	if err := runner.kimiCommand(t.Context(), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "kimi-subscription:healthy") {
		t.Fatal("Kimi list hid the healthy managed profile")
	}
	if !strings.Contains(errOut.String(), "Warning: some Kimi credentials are unavailable") {
		t.Fatal("Kimi list did not surface the partial credential error")
	}
}

func TestKimiListMarksInteractiveCLICredentialNotRouted(t *testing.T) {
	root := t.TempDir()
	kimiHome := filepath.Join(root, "kimi-home")
	t.Setenv("KIMI_CODE_HOME", kimiHome)
	t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(root, "state"))
	path := filepath.Join(kimiHome, "credentials", "kimi-code.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"access_token":"cli-access","refresh_token":"cli-refresh","expires_at":4102444800}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runner := srRunner{store: accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}, out: &out}
	if err := runner.kimiCommand(t.Context(), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "kimi-code (Kimi CLI; not routed; Kimi Code)") {
		t.Fatalf("Kimi list did not mark the interactive credential CLI-only:\n%s", out.String())
	}
}

func TestImportActiveRejectsMissingAuthBeforePublishingGeneration(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	store := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
	var out bytes.Buffer
	runner := srRunner{store: store, out: &out}
	if err := runner.importActive(t.Context()); err == nil || !strings.Contains(err.Error(), "no active Codex OAuth auth") {
		t.Fatalf("import error = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("failed import printed success: %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(store.StoreDir(), ".account-generation")); !os.IsNotExist(err) {
		t.Fatalf("failed import published a mutation: %v", err)
	}
}

// A key that is typed here is stored here: the daemon shares the store, and is asked for nothing, whichever storage the machine is set to.
func TestAKeyTypedHereIsStoredHere(t *testing.T) {
	for _, storage := range []string{"local", "legacy"} {
		sandboxHostConfig(t)
		store := accounts.DefaultCodexStore()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/_subrouter/health" {
				t.Errorf("with %s storage the daemon was asked for %s", storage, request.URL.Path)
			}
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer server.Close()
		t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL)
		if err := os.WriteFile(os.Getenv("SUBROUTER_CLOUD_CONFIG"), []byte(`{"version":1,"baseUrl":"https://cmux.com","credentialSource":"`+storage+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := srRunner{store: store, in: strings.NewReader("work\nsk-or-v1-test\n"), out: io.Discard, errOut: io.Discard, client: server.Client()}
		for _, args := range [][]string{{"add-key", "--provider", "openrouter"}, {"kimi", "list"}} {
			if err := runner.run(t.Context(), args); err != nil {
				t.Fatalf("sr %v with %s storage: %v", args, storage, err)
			}
		}
		if stored, ok, err := store.FindStored("openrouter:work"); err != nil || !ok || stored.Provider != accounts.ProviderOpenRouter || stored.Auth.OpenAIAPIKey != "sk-or-v1-test" {
			t.Fatalf("with %s storage the key is not in this machine's store: %t, %v", storage, ok, err)
		}
	}
}

func TestReadyLocalServingServerStartsColdDaemon(t *testing.T) {
	var healthy atomic.Bool
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "cli-state")}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/_subrouter/health" {
			http.NotFound(w, request)
			return
		}
		if !healthy.Load() {
			http.Error(w, "cold", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL)

	var starts atomic.Int32
	runner := srRunner{store: store, errOut: io.Discard, client: server.Client()}
	resolved, err := runner.readyLocalDaemon(t.Context(), func() error {
		starts.Add(1)
		healthy.Store(true)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 1 || !sameEndpoint(resolved.URL, server.URL) {
		t.Fatalf("ready local server = %+v starts=%d", resolved, starts.Load())
	}
}

func TestSRAddKeyForAnotherProviderDoesNotImportActiveCodexAuth(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	store := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
	storedAuth := testCodexAuth("isolated@example.com", "stored")
	storedAuth.LastRefresh = "2026-08-28T00:00:00Z"
	stored := accounts.StoredCodexAccount{
		Email:   "isolated@example.com",
		AddedAt: "2026-08-28T00:00:00Z",
		Auth:    storedAuth,
	}
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(stored.SourcePath(store))
	if err != nil {
		t.Fatal(err)
	}
	activeAuth := testCodexAuth("isolated@example.com", "active")
	activeAuth.LastRefresh = "2026-08-29T00:00:00Z"
	if err := accounts.WriteActiveCodexAuth(activeAuth); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	runner := srRunner{
		store: store, in: strings.NewReader("work\nsk-or-v1-test\n"),
		out: &out, errOut: &out,
	}
	if err := runner.run(t.Context(), []string{"add-key", "--provider", "openrouter"}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(stored.SourcePath(store))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatal("unrelated provider add rewrote the isolated Codex credential")
	}
	persisted, ok, err := store.FindStored(stored.Email)
	if err != nil || !ok {
		t.Fatalf("stored Codex account found=%t err=%v", ok, err)
	}
	if persisted.Auth.Tokens.RefreshToken != storedAuth.Tokens.RefreshToken {
		t.Fatal("unrelated provider add replaced the isolated Codex token generation")
	}
	if _, err := os.Stat(filepath.Join(store.StoreDir(), ".account-generation")); err != nil {
		t.Fatalf("provider add did not publish its account generation: %v", err)
	}
}

func TestSRAddKeyRejectedInputDoesNotMutateCodexOrPublishGeneration(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		args  []string
	}{
		{name: "empty label", input: "\n", args: []string{"add-key", "--provider", "openrouter"}},
		{name: "empty key", input: "work\n\n", args: []string{"add-key", "--provider", "openrouter"}},
		{name: "invalid Codex key", input: "work\nnot-an-api-key\n", args: []string{"add-key"}},
		{name: "unknown vendor", input: "work\nsk-test\n", args: []string{"add-key", "--provider", "not/a/provider"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", filepath.Join(root, "home"))
			store := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}
			stored := accounts.StoredCodexAccount{
				Email:   "isolated@example.com",
				AddedAt: "2026-08-28T00:00:00Z",
				Auth:    testCodexAuth("isolated@example.com", "stored"),
			}
			if err := store.SaveStored(stored); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(stored.SourcePath(store))
			if err != nil {
				t.Fatal(err)
			}
			activeAuth := testCodexAuth("isolated@example.com", "active")
			activeAuth.LastRefresh = "2026-08-29T00:00:00Z"
			if err := accounts.WriteActiveCodexAuth(activeAuth); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			runner := srRunner{store: store, in: strings.NewReader(test.input), out: &out, errOut: &out}
			if err := runner.run(t.Context(), test.args); err == nil {
				t.Fatal("rejected add-key input unexpectedly succeeded")
			}
			after, err := os.ReadFile(stored.SourcePath(store))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, before) {
				t.Fatal("rejected add-key input rewrote the isolated Codex credential")
			}
			if _, err := os.Stat(filepath.Join(store.StoreDir(), ".account-generation")); !os.IsNotExist(err) {
				t.Fatalf("rejected add-key input published an account generation: %v", err)
			}
		})
	}
}

func TestSRAddKeyStoresSharedSubscriptionUnderCredentialOwner(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()
	var out bytes.Buffer
	runner := srRunner{
		store:  store,
		in:     strings.NewReader("work\ntest-provider-key\n"),
		out:    &out,
		errOut: &out,
	}

	if err := runner.run(context.Background(), []string{"add-key", "--provider", "qwen-anthropic"}); err != nil {
		t.Fatal(err)
	}
	stored, ok, err := store.FindStored("qwen-token:work")
	if err != nil || !ok {
		t.Fatalf("shared credential owner found=%t err=%v", ok, err)
	}
	if stored.Provider != accounts.ProviderQwenToken {
		t.Fatalf("stored provider = %q, want qwen-token", stored.Provider)
	}
	if _, duplicate, err := store.FindStored("qwen-anthropic:work"); err != nil || duplicate {
		t.Fatalf("protocol-specific duplicate exists=%t err=%v", duplicate, err)
	}
}

// What a box or the hosted storage cannot take is refused with what does work, and no key of another vendor is uploaded as an OpenAI key.
func TestWhatIsStoredElsewhereIsRefusedWhereItCannotBe(t *testing.T) {
	runner := srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	for want, err := range map[string]error{
		"does not support openrouter API keys":    index["add-key"].team(runner, t.Context(), []string{"--provider", "openrouter"}),
		"'sr add grok' on this machine":           index["add grok"].box(runner, t.Context(), srServerConfig{Name: "test", URL: "https://example.invalid"}, nil),
		"Grok subscription accounts are not supp": runner.cloudAccountAdd(t.Context(), nil, []string{"grok"}),
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q in it", err, want)
		}
	}
}

func TestSRQwenKeyAccountsCanBeAddedListedAndRemoved(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := accounts.DefaultCodexStore()
	for _, input := range []string{
		"large-plan\nsk-sp-large-test\n",
		"small-plan\nsk-sp-small-test\n",
	} {
		var out bytes.Buffer
		runner := srRunner{store: store, in: strings.NewReader(input), out: &out, errOut: &out}
		if err := runner.run(context.Background(), []string{"add-key", "--provider", "qwen-token"}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "(sk-...)") {
			t.Fatalf("Qwen prompt claimed a Codex-specific key format: %s", out.String())
		}
	}
	stored, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 {
		t.Fatalf("stored Qwen accounts = %+v", stored)
	}
	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(context.Background(), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"qwen-token:large-plan", "qwen-token:small-plan"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("list is missing %q:\n%s", want, out.String())
		}
	}
	root := agentqwen.ConsoleRootForStore(store)
	for _, accountID := range []string{"qwen-token:large-plan", "qwen-token:small-plan"} {
		if err := agentqwen.SaveConsoleCredentialIn(root, accountID, agentqwen.ConsoleCredential{AccessToken: "console-secret"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := runner.run(context.Background(), []string{"remove", "qwen-token:small-plan"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(store.StoreDir(), ".account-generation")); err != nil {
		t.Fatalf("Qwen removal did not publish account generation: %v", err)
	}
	if _, ok, err := store.FindStored("qwen-token:small-plan"); err != nil || ok {
		t.Fatalf("removed Qwen account remains: ok=%v err=%v", ok, err)
	}
	if _, ok, err := store.FindStored("qwen-token:large-plan"); err != nil || !ok {
		t.Fatalf("unrelated Qwen account was removed: ok=%v err=%v", ok, err)
	}
	if _, err := agentqwen.ExportConsoleCredentialIn(root, "qwen-token:small-plan"); err == nil {
		t.Fatal("removed Qwen account retained its console credential")
	}
	if _, err := agentqwen.ExportConsoleCredentialIn(root, "qwen-token:large-plan"); err != nil {
		t.Fatalf("unrelated Qwen console credential was removed: %v", err)
	}
}

func TestSRQwenRemovalKeepsAccountWhenConsoleCredentialCannotBeRemoved(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()
	account, _, err := store.AddProviderAPIKey(accounts.ProviderQwenToken, "retry-safe", "sk-sp-test")
	if err != nil {
		t.Fatal(err)
	}
	root := agentqwen.ConsoleRootForStore(store)
	consoleDir := agentqwen.ConsoleConfigDirIn(root, account.Email)
	if err := os.MkdirAll(filepath.Dir(consoleDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(consoleDir, []byte("not a safe credential directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := srRunner{store: store, out: io.Discard, errOut: io.Discard}
	err = runner.remove(t.Context(), account.Email, false)
	if err == nil || !strings.Contains(err.Error(), "account remains and removal can be retried") {
		t.Fatalf("remove error = %v, want retryable console-cleanup failure", err)
	}
	if _, ok, findErr := store.FindStored(account.Email); findErr != nil || !ok {
		t.Fatalf("Qwen account disappeared before console cleanup: ok=%v err=%v", ok, findErr)
	}
	if body, readErr := os.ReadFile(consoleDir); readErr != nil || !strings.Contains(string(body), "credential") {
		t.Fatalf("failed cleanup changed console artifact: body=%q err=%v", body, readErr)
	}

	if err := os.Remove(consoleDir); err != nil {
		t.Fatal(err)
	}
	if err := runner.remove(t.Context(), account.Email, false); err != nil {
		t.Fatalf("retry removal: %v", err)
	}
	if _, ok, findErr := store.FindStored(account.Email); findErr != nil || ok {
		t.Fatalf("retried Qwen removal left account: ok=%v err=%v", ok, findErr)
	}
}

// `sr usage` says what each API key cost, which is what README and the help promise of it. It fetched the sums and printed none.
// OpenAI writes an amount as a number or as text.
func TestUsageSaysWhatAKeyCost(t *testing.T) {
	sandboxHostConfig(t)
	store := accounts.DefaultCodexStore()
	if err := errors.Join(store.SaveStored(accounts.StoredCodexAccount{Email: "apikey:work", AddedAt: "2026-01-01T00:00:00Z", Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-test"}}),
		store.SaveAdminKey(accounts.AdminKeyEntry{Label: "main", Key: "sk-admin-test"})); err != nil {
		t.Fatal(err)
	}
	openAI := &http.Client{Transport: srRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"data":[]}`
		if strings.HasSuffix(req.URL.Path, "/costs") {
			body = fmt.Sprintf(`{"data":[{"start_time":%d,"results":[{"amount":{"value":100,"currency":"usd"}},{"amount":{"value":"23.4500000000000000000000","currency":"usd"}}]}]}`, time.Now().UTC().Truncate(24*time.Hour).Unix())
		}
		return srJSONResponse(req, http.StatusOK, body), nil
	})}
	var out bytes.Buffer
	if err := (srRunner{program: "sr", store: store, out: &out, errOut: &out, client: openAI}).run(t.Context(), []string{"usage"}); err != nil || !strings.Contains(out.String(), "$123.45") {
		t.Errorf("sr usage: %v, without the sum\n%s", err, out.String())
	}
}

func TestAdditionalKeyedProvidersCanBeAddedListedAndRemoved(t *testing.T) {
	for _, provider := range []accounts.Provider{
		accounts.ProviderKimi,
		accounts.ProviderOpenRouter,
		accounts.ProviderDeepSeek,
		accounts.ProviderTogether,
		accounts.ProviderFireworks,
		accounts.ProviderOpenCodeZen,
	} {
		t.Run(string(provider), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			store := accounts.DefaultCodexStore()
			var out bytes.Buffer
			runner := srRunner{
				store: store, in: strings.NewReader("primary\nprovider-test-key\n"),
				out: &out, errOut: &out,
			}
			word := string(provider)
			if provider == accounts.ProviderOpenRouter {
				word = "open-router"
			}
			if err := runner.run(t.Context(), []string{"add-key", "--provider", word}); err != nil {
				t.Fatal(err)
			}
			if all, err := store.ListStored(); err != nil || len(all) != 1 {
				t.Fatalf("one key was added, and there are %+v (%v)", all, err)
			}
			if strings.Contains(out.String(), "provider-test-key") {
				t.Fatal("add-key output leaked the API key")
			}
			accountID := string(provider) + ":primary"
			stored, ok, err := store.FindStored(accountID)
			if err != nil || !ok || stored.Provider != provider {
				t.Fatalf("stored account = %+v ok=%v err=%v", stored, ok, err)
			}
			generationPath := filepath.Join(store.StoreDir(), ".account-generation")
			generationAfterAdd, err := os.ReadFile(generationPath)
			if err != nil || len(generationAfterAdd) == 0 {
				t.Fatalf("add did not publish account generation: %q err=%v", generationAfterAdd, err)
			}
			out.Reset()
			runner.in = strings.NewReader("")
			if err := runner.run(t.Context(), []string{"list"}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), accountID) {
				t.Fatalf("list omitted %q: %s", accountID, out.String())
			}
			if strings.Contains(out.String(), "provider-test-key") {
				t.Fatal("list output leaked the API key")
			}
			out.Reset()
			if err := runner.run(t.Context(), []string{"remove", accountID}); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := store.FindStored(accountID); err != nil || ok {
				t.Fatalf("removed account remains: ok=%v err=%v", ok, err)
			}
			generationAfterRemove, err := os.ReadFile(generationPath)
			if err != nil {
				t.Fatalf("read removal generation: %v", err)
			}
			if bytes.Equal(generationAfterAdd, generationAfterRemove) {
				t.Fatal("remove did not publish a new account generation")
			}
			if strings.Contains(out.String(), "provider-test-key") {
				t.Fatal("account lifecycle output leaked the API key")
			}
		})
	}
}

func TestAddKeyHelpListsEveryAdditionalKeyedProvider(t *testing.T) {
	var out bytes.Buffer
	runner := srRunner{store: accounts.DefaultCodexStore(), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"add-key", "--help"}); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"deepseek", "together", "fireworks", "opencode-zen"} {
		if !strings.Contains(out.String(), provider) {
			t.Fatalf("add-key --help omits %q:\n%s", provider, out.String())
		}
	}
}

func TestRemoteQwenConsoleRootIsTenantScopedWithoutExposingTenantKey(t *testing.T) {
	serverA := srServerConfig{Name: "shared", URL: "https://router.example", TenantKey: "srt_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	serverB := srServerConfig{Name: "shared", URL: "https://router.example", TenantKey: "srt_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	rootA := qwenRemoteConsoleRoot(serverA)
	rootB := qwenRemoteConsoleRoot(serverB)
	if rootA == rootB {
		t.Fatal("different tenants reused one remote Qwen console credential root")
	}
	if strings.Contains(rootA, serverA.TenantKey) || strings.Contains(rootB, serverB.TenantKey) {
		t.Fatal("tenant key was exposed in a remote Qwen console credential path")
	}
}

func TestSRQwenLoginPreparesBrowserAuthAndStoresIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:    "qwen-token:work",
		Provider: accounts.ProviderQwenToken,
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: "model-secret",
		},
	}); err != nil {
		t.Fatal(err)
	}
	command := &qwenLoginCommandRunner{}
	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out, cmd: command}
	if err := runner.run(context.Background(), []string{"qwen", "login", "--console-account", "person@example.com", "qwen-token:work"}); err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{"auth", "login", "--console", "--console-site", "international"}
	if command.name != "bl" || !slices.Equal(command.args, wantArgs) {
		t.Fatalf("Bailian command = %q %v", command.name, command.args)
	}
	if got := agentqwen.ConsoleAccountIn(agentqwen.DefaultConsoleRoot(), "qwen-token:work"); got != "person@example.com" {
		t.Fatalf("console account = %q", got)
	}
	body, err := os.ReadFile(agentqwen.ConsoleConfigPathIn(agentqwen.DefaultConsoleRoot(), "qwen-token:work"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "model-secret") || !strings.Contains(string(body), "console-secret") {
		t.Fatalf("console config did not strip the temporary model key: %s", body)
	}
}

func TestSRQwenReauthPreservesSavedConsoleIdentity(t *testing.T) {
	root := t.TempDir()
	accountID := "qwen-token:work"
	if err := agentqwen.SaveConsoleCredentialIn(root, accountID, agentqwen.ConsoleCredential{
		AccessToken: "expired-console-token",
		Account:     "person@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	command := &qwenLoginCommandRunner{}
	runner := srRunner{in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, cmd: command}
	stored := accounts.StoredCodexAccount{
		Email: accountID, Provider: accounts.ProviderQwenToken,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "model-secret"},
	}
	// This is the exact no-flag command suggested by an expired-login status.
	if err := runner.qwenLoginStored(t.Context(), root, stored, "", nil); err != nil {
		t.Fatal(err)
	}
	credential, err := agentqwen.ExportConsoleCredentialIn(root, accountID)
	if err != nil {
		t.Fatal(err)
	}
	if credential.AccessToken != "console-secret" || credential.Account != "person@example.com" {
		t.Fatalf("reauthorized credential = %+v", credential)
	}
}

func TestSRQwenLoginPreservesCompletedAuthorizationWhenDurableSaveFails(t *testing.T) {
	root := filepath.Join(t.TempDir(), "blocked-root")
	if err := os.WriteFile(root, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := &qwenLoginCommandRunner{}
	runner := srRunner{in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, cmd: command}
	stored := accounts.StoredCodexAccount{
		Email: "qwen-token:work", Provider: accounts.ProviderQwenToken,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "model-secret"},
	}
	err := runner.qwenLoginStored(t.Context(), root, stored, "person@example.com", nil)
	if err == nil || !strings.Contains(err.Error(), "authorization preserved at") {
		t.Fatalf("login error = %v, want preserved-authorization location", err)
	}
	stageRoot := filepath.Dir(command.configDir)
	t.Cleanup(func() { _ = os.RemoveAll(stageRoot) })
	credential, exportErr := agentqwen.ExportConsoleCredentialIn(stageRoot, stored.Email)
	if exportErr != nil {
		t.Fatalf("completed staged authorization was removed: %v", exportErr)
	}
	if credential.AccessToken != "console-secret" || credential.Account != "person@example.com" {
		t.Fatalf("preserved credential = %+v", credential)
	}
}

func TestQwenConsoleCredentialSyncNeverFollowsRedirects(t *testing.T) {
	root := t.TempDir()
	if err := agentqwen.SaveConsoleCredentialIn(root, "qwen-token:work", agentqwen.ConsoleCredential{
		AccessToken: "console-secret", ConsoleRegion: "ap-southeast-1", ConsoleSite: "international",
	}); err != nil {
		t.Fatal(err)
	}
	var redirected atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Add(1)
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", destination.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	runner := srRunner{client: source.Client(), out: io.Discard}
	err := runner.syncQwenConsoleToServer(t.Context(), root, srServerConfig{
		Name: "team", URL: source.URL, AccountImportToken: "admin-secret",
	}, "qwen-token:work")
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("Qwen redirect error = %v", err)
	}
	if redirected.Load() != 0 {
		t.Fatalf("Qwen credential request followed redirect %d time(s)", redirected.Load())
	}
}

func TestQwenConsoleCredentialSyncRedactsTenantKeyFromTransportError(t *testing.T) {
	root := t.TempDir()
	if err := agentqwen.SaveConsoleCredentialIn(root, "qwen-token:work", agentqwen.ConsoleCredential{
		AccessToken: "console-secret", ConsoleRegion: "ap-southeast-1", ConsoleSite: "international",
	}); err != nil {
		t.Fatal(err)
	}
	const tenantKey = "srt_tenant_secret"
	runner := srRunner{client: &http.Client{}, out: io.Discard}
	err := runner.syncQwenConsoleToServer(t.Context(), root, srServerConfig{
		Name: "tenant", URL: deadServerURL, TenantKey: tenantKey,
	}, "qwen-token:work")
	if err == nil {
		t.Fatal("sync unexpectedly succeeded against a server that is not there")
	}
	if strings.Contains(err.Error(), tenantKey) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("sync transport error exposed tenant credential: %v", err)
	}
}

func TestSRQwenLoginTargetsSelectedRemoteAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()
	accountID := "qwen-token:work"
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:    accountID,
		Provider: accounts.ProviderQwenToken,
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: "model-secret",
		},
	}); err != nil {
		t.Fatal(err)
	}
	received := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer admin-secret" {
			t.Fatalf("authorization = %q", req.Header.Get("Authorization"))
		}
		switch req.URL.Path {
		case "/_subrouter/accounts":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id": accountID, "provider": "qwen-token", "auth_mode": "apikey",
			}})
		case "/_subrouter/usage-status":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "qwen-token:other", "provider": "qwen-token", "auth_mode": "apikey", "key_fingerprint": "key:1111111111"},
				{"id": accountID, "provider": "qwen-token", "auth_mode": "apikey", "key_fingerprint": accounts.APIKeyFingerprint("sk-sp-remote-test")},
			})
		case "/_subrouter/qwen-console":
			var sent struct {
				AccountID  string                      `json:"account_id"`
				Credential agentqwen.ConsoleCredential `json:"credential"`
			}
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil || sent.AccountID != accountID || sent.Credential.AccessToken == "" {
				t.Errorf("the box got the console login of %q, with a token %t (%v)", sent.AccountID, sent.Credential.AccessToken != "", err)
			}
			received = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	boxesHere(t, config.Box{Name: "test", Address: server.URL, AdminToken: "admin-secret"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "test")
	command := &qwenLoginCommandRunner{}
	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader("sk-sp-remote-test\n"), out: &out, errOut: &out, client: server.Client(), cmd: command}
	if err := runner.run(context.Background(), []string{"qwen", "login", "--console-account", "person@example.com", accountID}); err != nil {
		t.Fatal(err)
	}
	if !received || !strings.Contains(out.String(), "Synced Qwen quota authorization to server: test") {
		t.Fatalf("sync output = %q received=%v", out.String(), received)
	}
}

type qwenLoginCommandRunner struct {
	name      string
	args      []string
	configDir string
}

func (r *qwenLoginCommandRunner) Run(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return r.RunWithEnv(ctx, name, args, nil, stdin, stdout, stderr)
}

func (r *qwenLoginCommandRunner) RunWithEnv(_ context.Context, name string, args, env []string, _ io.Reader, _, _ io.Writer) error {
	r.name = name
	r.args = append([]string(nil), args...)
	var configDir string
	for _, value := range env {
		if strings.HasPrefix(value, "BAILIAN_CONFIG_DIR=") {
			configDir = strings.TrimPrefix(value, "BAILIAN_CONFIG_DIR=")
		}
	}
	r.configDir = configDir
	body, err := os.ReadFile(filepath.Join(configDir, "config.json"))
	if err != nil {
		return err
	}
	var config map[string]any
	if err := json.Unmarshal(body, &config); err != nil {
		return err
	}
	config["access_token"] = "console-secret"
	body, err = json.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(configDir, "config.json"), body, 0o600)
}

func (r *qwenLoginCommandRunner) Output(context.Context, string, []string) ([]byte, error) {
	return nil, nil
}

func TestSRTraceShowsOAuthBreadcrumbs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "a@example.com",
		AddedAt: "2026-04-28T00:00:00Z",
		Auth: accounts.CodexAuthFile{AuthMode: "chatgpt", Tokens: &accounts.CodexTokens{
			AccessToken:  "access-token",
			RefreshToken: "raw-refresh-token",
			IDToken:      "id-token",
			AccountID:    "acct_123",
		}},
		Breadcrumbs: []accounts.CodexAuthBreadcrumb{{
			At:              "2026-05-19T08:00:00Z",
			Event:           "refresh_terminal_failure",
			Source:          "oauth_refresh",
			Reason:          "proxy.score-accounts",
			Host:            "subrouter-team",
			PID:             123,
			PPID:            1,
			Executable:      "/usr/local/bin/subrouter",
			WorkingDir:      "/var/lib/subrouter",
			SourcePath:      "/var/lib/subrouter/codex/accounts/a@example.com.json",
			RefreshFP:       "refreshfp",
			OldRefreshFP:    "oldrefreshfp",
			StatusCode:      http.StatusUnauthorized,
			ProviderType:    "invalid_request_error",
			ProviderCode:    "refresh_token_reused",
			ProviderMessage: "Your refresh token has already been used to generate a new access token. Please try signing in again.",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(context.Background(), []string{"trace", "a@example.com"}); err != nil {
		t.Fatal(err)
	}

	got := out.String()
	for _, want := range []string{
		"OAuth breadcrumbs for a@example.com",
		"refresh_terminal_failure",
		"reason=\"proxy.score-accounts\"",
		"host=\"subrouter-team\"",
		"pid=\"123\"",
		"refresh=\"refreshfp\"",
		"old_refresh=\"oldrefreshfp\"",
		"provider_code=\"refresh_token_reused\"",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("trace output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "raw-refresh-token") {
		t.Fatalf("trace output leaked raw refresh token:\n%s", got)
	}
}

func TestSRSwitchAPIKeyWritesCodexAuthJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	// OpenCode has a key of another company, and pi a login of its own.
	openCode, pi := filepath.Join(home, ".local/share/opencode/auth.json"), filepath.Join(home, ".pi/agent/auth.json")
	putFile(t, openCode, `{"anthropic":{"type":"api","key":"theirs"}}`)
	putFile(t, pi, `{"openai":{"type":"oauth","refresh":"theirs"}}`)
	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "apikey:paid",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: "sk-test",
			Tokens:       &accounts.CodexTokens{IDToken: ""},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(context.Background(), []string{"switch", "paid"}); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Join(home, ".codex", "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	var active map[string]any
	if err := json.Unmarshal(body, &active); err != nil {
		t.Fatal(err)
	}
	if active["auth_mode"] != "apikey" {
		t.Fatalf("auth_mode = %v, want apikey", active["auth_mode"])
	}
	if active["OPENAI_API_KEY"] != "sk-test" {
		t.Fatalf("OPENAI_API_KEY = %v, want sk-test", active["OPENAI_API_KEY"])
	}
	if _, ok := active["tokens"]; ok {
		t.Fatal("tokens should be stripped for API-key auth")
	}
	if !strings.Contains(out.String(), "Switched to apikey:paid") {
		t.Fatalf("missing switch confirmation:\n%s", out.String())
	}
	for file, want := range map[string]string{openCode: `{"anthropic":{"type":"api","key":"theirs"},"openai":{"key":"sk-test","type":"api"}}`, pi: `{"openai":{"type":"oauth","refresh":"theirs"}}`} {
		var has bytes.Buffer
		body, _ := os.ReadFile(file)
		if err := json.Compact(&has, body); err != nil || has.String() != want {
			t.Errorf("%s has %s (%v), want %s", file, body, err, want)
		}
	}
}

func TestSRSwitchPublishesOAuthIsolationDowngradeToRunningServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()
	auth := testCodexAuth("isolated@example.test", "acct_isolated")
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:                 "isolated@example.test",
		AddedAt:               time.Now().UTC().Format(time.RFC3339),
		OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin,
		Auth:                  auth,
	}); err != nil {
		t.Fatal(err)
	}

	servingStore := store
	servingStore.DisableActiveAuthSync = true
	servingStore.RequireIsolatedOAuth = true
	ref, err := proxy.OpenAccountRef(servingStore, agentclaude.Store{Dir: filepath.Join(home, "claude-store")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	beforeGeneration := ref.Generation()
	handler := (proxy.Server{AccountRef: ref}).Handler()

	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.switchAccount(context.Background(), "isolated@example.test", srSwitchOptions{}); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "http://subrouter.local/_subrouter/accounts", nil)
	request.RemoteAddr = "127.0.0.1:12345"
	// Loopback trust needs a loopback Host (PATCHES §29), as the sr CLI sends.
	request.Host = "127.0.0.1:31415"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("account reload status = %d, want 200: %s", response.Code, response.Body.String())
	}
	if got := ref.Generation(); got <= beforeGeneration {
		t.Fatalf("running server generation = %d, want > %d after switch", got, beforeGeneration)
	}

	stored, ok, err := store.FindStored("isolated@example.test")
	if err != nil || !ok {
		t.Fatalf("stored account found = %v, err = %v", ok, err)
	}
	if stored.OAuthCredentialOrigin != accounts.CodexOAuthOriginInteractiveImport {
		t.Fatalf("stored OAuth origin = %q, want interactive import", stored.OAuthCredentialOrigin)
	}
	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil || !ok {
		t.Fatalf("active auth found = %v, err = %v", ok, err)
	}
	if active.Tokens == nil || active.Tokens.RefreshToken != auth.Tokens.RefreshToken {
		t.Fatal("active auth does not contain switched credential")
	}

	loaded := ref.All()
	if len(loaded) != 1 {
		t.Fatalf("running server account count = %d, want one", len(loaded))
	}
	_, refreshErr := ref.Refresh(context.Background(), loaded[0])
	var unisolated *accounts.CodexUnisolatedCredentialError
	if !errors.As(refreshErr, &unisolated) {
		t.Fatalf("running server refresh error = %v, want isolation rejection", refreshErr)
	}
}

// A switch that the daemon cannot be told of changes nothing: not your own login, not the stored one, and no refresh token is spent.
func TestASwitchThatFailsChangesNothing(t *testing.T) {
	expired := testCodexAuth("isolated@example.test", "acct_isolated")
	expired.Tokens.AccessToken = testJWT(map[string]any{"exp": time.Now().Add(-time.Hour).Unix(), "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct_isolated"}})
	for name, test := range map[string]struct {
		stored accounts.CodexAuthFile
		own    bool
	}{
		"no login of one's own":       {testCodexAuth("isolated@example.test", "acct_isolated"), false},
		"one of the same address":     {testCodexAuth("isolated@example.test", "acct_isolated"), true},
		"a stored token that ran out": {expired, false},
	} {
		t.Run(name, func(t *testing.T) {
			sandboxHostConfig(t)
			store, own := accounts.DefaultCodexStore(), testCodexAuth("isolated@example.test", "acct_interactive")
			account := accounts.StoredCodexAccount{Email: "isolated@example.test", AddedAt: "2026-01-01T00:00:00Z", OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin, Auth: test.stored}
			if err := store.SaveStored(account); err != nil {
				t.Fatal(err)
			}
			if test.own {
				if err := accounts.WriteActiveCodexAuth(own); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(store.StoreDir(), ".account-generation"), 0o700); err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: srRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				t.Errorf("a refresh token was spent at %s", request.URL.Host)
				return nil, errors.New("no network in this test")
			})}
			runner := srRunner{store: store, client: client, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
			if err := runner.switchAccount(t.Context(), account.Email, srSwitchOptions{}); err == nil {
				t.Fatal("the switch went through")
			}
			stored, ok, err := store.FindStored(account.Email)
			if err != nil || !ok || stored.OAuthCredentialOrigin != account.OAuthCredentialOrigin || stored.Auth.Tokens.RefreshToken != account.Auth.Tokens.RefreshToken {
				t.Errorf("the stored login changed: %t, %v", ok, err)
			}
			left, ok, err := accounts.ReadActiveCodexAuth()
			if ok != test.own || ok && left.Tokens.RefreshToken != own.Tokens.RefreshToken {
				t.Errorf("your own login changed: %t, %v", ok, err)
			}
		})
	}
}

func TestSRSwitchDoesNotActivateStaleAuthAfterCommittedRefreshTeardownFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()

	activeAccount := accounts.StoredCodexAccount{
		Email:   "active@example.test",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    testCodexAuth("active@example.test", "acct_active"),
	}
	if err := store.SaveStored(activeAccount); err != nil {
		t.Fatal(err)
	}
	if err := accounts.WriteActiveCodexAuth(activeAccount.Auth); err != nil {
		t.Fatal(err)
	}

	staleAuth := testCodexAuth("target@example.test", "acct_target")
	staleAuth.Tokens.AccessToken = testJWT(map[string]any{
		"exp": time.Now().Add(-time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct_target",
		},
	})
	target := accounts.StoredCodexAccount{
		Email:   "target@example.test",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    staleAuth,
	}
	if err := store.SaveStored(target); err != nil {
		t.Fatal(err)
	}

	freshAccess := testJWT(map[string]any{
		"exp": time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct_target",
		},
	})
	freshID := testJWT(map[string]any{
		"exp":                         time.Now().Add(time.Hour).Unix(),
		"email":                       target.Email,
		"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "user:" + target.Email, "chatgpt_account_id": "acct_target"},
	})
	client := &http.Client{Transport: srRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "auth.openai.com" && request.URL.Path == "/oauth/token" {
			return srJSONResponse(request, http.StatusOK, fmt.Sprintf(
				`{"access_token":%q,"refresh_token":%q,"id_token":%q}`,
				freshAccess, "fresh-refresh", freshID,
			)), nil
		}
		return nil, errors.New("usage unavailable")
	})}

	teardownErr := errors.New("close account publication transaction")
	var out bytes.Buffer
	runner := srRunner{
		store: store, client: client, in: strings.NewReader(""), out: &out, errOut: &out,
		withCodexRefreshPublication: func(
			ctx context.Context,
			storeDir string,
			mutate func(func() error) error,
		) error {
			if err := proxy.WithAccountDiskMutationPublication(ctx, storeDir, mutate); err != nil {
				return err
			}
			return teardownErr
		},
	}

	err := runner.switchAccount(context.Background(), target.Email, srSwitchOptions{})
	if !errors.Is(err, teardownErr) {
		t.Fatalf("switch error = %v, want committed-refresh teardown error", err)
	}
	stored, ok, err := store.FindStored(target.Email)
	if err != nil || !ok {
		t.Fatalf("stored target found = %v, err = %v", ok, err)
	}
	if stored.Auth.Tokens == nil || stored.Auth.Tokens.RefreshToken != "fresh-refresh" {
		t.Fatalf("stored refresh token = %v, want committed fresh credential", stored.Auth.Tokens)
	}
	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil || !ok {
		t.Fatalf("active auth found = %v, err = %v", ok, err)
	}
	if active.Tokens == nil || active.Tokens.RefreshToken != activeAccount.Auth.Tokens.RefreshToken {
		t.Fatal("failed switch replaced active auth after refresh transaction teardown")
	}
	if _, err := os.Stat(filepath.Join(store.StoreDir(), ".account-generation")); err != nil {
		t.Fatalf("committed refresh generation was not published: %v", err)
	}
	if strings.Contains(out.String(), "Switched to") {
		t.Fatalf("failed switch reported success:\n%s", out.String())
	}
}

// A refresh token works once. A switch gave the same login to Codex, OpenCode
// and pi, installed or not, and the first of them to renew it signed the others
// out.
func TestSRSwitchPutsALoginInOnePlace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	for _, folder := range []string{".local/share/opencode", ".pi/agent"} { // both are installed
		if err := os.MkdirAll(filepath.Join(home, folder), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "one@example.com", AddedAt: time.Now().UTC().Format(time.RFC3339), Auth: testCodexAuth("one@example.com", "acct_test"),
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(context.Background(), []string{"switch", "one@example.com"}); err != nil {
		t.Fatal(err)
	}
	var written []string
	err := filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.Name() == "auth.json" {
			written = append(written, strings.TrimPrefix(path, home))
		}
		return err
	})
	if err != nil || len(written) != 1 || written[0] != "/.codex/auth.json" {
		t.Fatalf("the switch wrote %q, %v; want ~/.codex/auth.json alone", written, err)
	}
	if strings.Contains(out.String(), "OpenCode") {
		t.Fatalf("the switch still speaks of OpenCode:\n%s", out.String())
	}
}

// Adding an account must not write to the machine's Codex home at all. The
// login is what revokes a session, so "restore it afterwards" is not good
// enough: by the time the restore runs the displaced account has already been
// superseded server-side. Asserting the active auth file was never touched is
// the only check that distinguishes an isolated login from a clobber-and-repair.
// The new record must also carry upstream's isolated-login provenance, or the
// serving daemon (RequireIsolatedOAuth) refuses it on its first request.
func TestSRAddUsesIsolatedLoginAndLeavesActiveAccountUnchanged(t *testing.T) {
	home := t.TempDir()
	xdgData := t.TempDir()
	piDir := filepath.Join(home, "pi-agent")
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("PI_CODING_AGENT_DIR", piDir)

	store := accounts.DefaultCodexStore()
	activeAuth := testCodexAuth("alice@example.com", "acct_active")
	addedAuth := testCodexAuth("founders@example.com", "acct_added")
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "alice@example.com",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    activeAuth,
	}); err != nil {
		t.Fatal(err)
	}
	if err := accounts.WriteActiveCodexAuth(activeAuth); err != nil {
		t.Fatal(err)
	}
	installFakeCodexLogin(t, home, addedAuth)

	activePath := accounts.DefaultCodexAuthPath()
	before, err := os.Stat(activePath)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(context.Background(), []string{"add", "codex"}); err != nil {
		t.Fatal(err)
	}

	after, err := os.Stat(activePath)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("active auth file was rewritten during add (%s -> %s); the login was not isolated",
			before.ModTime(), after.ModTime())
	}

	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("missing active auth")
	}
	email, err := accounts.ExtractEmailFromJWT(active.Tokens.IDToken)
	if err != nil {
		t.Fatal(err)
	}
	if email != "alice@example.com" {
		t.Fatalf("active email = %q, want alice@example.com", email)
	}
	added, found, err := store.FindStored("founders@example.com")
	if err != nil {
		t.Fatal(err)
	} else if !found {
		t.Fatal("newly logged-in account was not imported")
	}
	if added.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin {
		t.Fatalf("OAuth origin = %q, want isolated server login", added.OAuthCredentialOrigin)
	}
	if !strings.Contains(out.String(), "Your own Codex login (~/.codex) was not touched.") {
		t.Fatalf("missing isolation message:\n%s", out.String())
	}

	// On a machine without a login of its own the first account does not become it.
	if err := os.Remove(activePath); err != nil {
		t.Fatal(err)
	}
	if err := runner.run(t.Context(), []string{"add", "codex"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := accounts.ReadActiveCodexAuth(); err != nil || ok {
		t.Fatalf("the added account was written into ~/.codex: %v", err)
	}
}

// Upstream's bare `sr` switched automatically when the active Codex login was
// exhausted. A switch exports the target's refresh-token chain to ~/.codex and
// demotes pool records out of serving, which the
// isolated-Codex model (decision 1) allows only on an explicit request. So
// bare `sr` recommends and changes nothing; the answer typed at the prompt is
// the explicit switch.
func TestSRRecommendsButDoesNotSwitchWhenActiveCodexLoginIsExhausted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"))

	store := accounts.DefaultCodexStore()
	// alice's pool chain and ~/.codex are separate logins (isolated model), so
	// ~/.codex holds a personal chain of alice's account.
	poolAlice := testCodexAuth("alice@example.com", "acct_active")
	poolAlice.Tokens.RefreshToken = "pool-isolated-alice"
	personalAlice := testCodexAuth("alice@example.com", "acct_active")
	personalAlice.Tokens.RefreshToken = "personal-chain-alice"
	poolBob := testCodexAuth("bob@example.com", "acct_best")
	poolBob.Tokens.RefreshToken = "pool-isolated-bob"
	for email, auth := range map[string]accounts.CodexAuthFile{
		"alice@example.com": poolAlice,
		"bob@example.com":   poolBob,
	} {
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email:                 email,
			AddedAt:               time.Now().UTC().Format(time.RFC3339),
			Auth:                  auth,
			OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := accounts.WriteActiveCodexAuth(personalAlice); err != nil {
		t.Fatal(err)
	}
	personal := [...]string{
		filepath.Join(home, ".codex", "auth.json"),
		filepath.Join(home, ".local", "share", "opencode", "auth.json"),
		filepath.Join(home, ".pi", "agent", "auth.json"),
	}
	read := func(path string) string {
		body, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return "<missing>"
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	var before [len(personal)]string
	for i, path := range personal {
		before[i] = read(path)
	}

	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{
		codexRow("alice@example.com", true, 100, 100),
		codexRow("bob@example.com", false, 1, 1),
	}, true, nil)
	newRunner := func(in string, out *bytes.Buffer) srRunner {
		return srRunner{
			program: "sr",
			store:   store,
			in:      strings.NewReader(in),
			out:     out,
			errOut:  out,
		}
	}

	var out bytes.Buffer
	if err := newRunner("", &out).run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	for i, path := range personal {
		if after := read(path); after != before[i] {
			t.Fatalf("bare sr rewrote %s:\nbefore %q\nafter  %q", path, before[i], after)
		}
	}
	for email, refresh := range map[string]string{
		"alice@example.com": "pool-isolated-alice",
		"bob@example.com":   "pool-isolated-bob",
	} {
		record, found, err := store.FindStored(email)
		if err != nil || !found {
			t.Fatalf("%s: found=%v err=%v", email, found, err)
		}
		if record.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin {
			t.Fatalf("bare sr demoted %s: origin %q", email, record.OAuthCredentialOrigin)
		}
		if record.Auth.Tokens == nil || record.Auth.Tokens.RefreshToken != refresh {
			t.Fatalf("bare sr replaced %s's pool chain: %+v", email, record.Auth.Tokens)
		}
	}
	if strings.Contains(out.String(), "Auto-switched") || strings.Contains(out.String(), "Switched to") {
		t.Fatalf("bare sr switched on its own:\n%s", out.String())
	}
	for _, want := range []string{
		"Active Codex login alice@example.com is exhausted; recommended: bob@example.com",
		"takes it out of serving",
		"`sr switch bob@example.com`",
		"Switch to (#):",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}

	// Answering the prompt IS the explicit switch.
	out.Reset()
	if err := newRunner("bob@example.com\n", &out).run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil || !ok {
		t.Fatalf("active auth: ok=%v err=%v", ok, err)
	}
	email, err := accounts.ExtractEmailFromJWT(active.Tokens.IDToken)
	if err != nil {
		t.Fatal(err)
	}
	if email != "bob@example.com" || !strings.Contains(out.String(), "Switched to bob@example.com") {
		t.Fatalf("the typed answer did not switch: active=%q\n%s", email, out.String())
	}
}

// The recommendation is about ~/.codex, so only the active CODEX row counts: an
// exhausted active Claude profile says nothing about it.
func TestRecommendOverExhaustedActiveReadsOnlyTheActiveCodexRow(t *testing.T) {
	oauth := accounts.AuthModeOAuth
	bob := srUsageRow{email: "bob@example.com", provider: accounts.ProviderCodex, authMode: oauth, gtoRecommended: true,
		headroom: 0.9}
	claudeSpent := srUsageRow{email: "work", provider: accounts.ProviderClaude, authMode: oauth, active: true,
		headroom: 0}
	aliceFresh := srUsageRow{email: "alice@example.com", provider: accounts.ProviderCodex, authMode: oauth, active: true,
		headroom: 0.8}
	aliceSpent := srUsageRow{email: "alice@example.com", provider: accounts.ProviderCodex, authMode: oauth, active: true,
		headroom: 0}
	// gtoRecommended marks one row per provider heading: with every Codex row
	// spent, the recommended row is a Claude profile ~/.codex cannot hold, and
	// the recommendation must not name it (recommendedForNewSession refuses
	// non-Codex rows).
	claudeFresh := srUsageRow{email: "spare", provider: accounts.ProviderClaude, authMode: oauth, gtoRecommended: true,
		headroom: 0.9}
	for _, tc := range []struct {
		name string
		rows []srUsageRow
		want string
	}{
		{"spent Claude profile, no active Codex login", []srUsageRow{claudeSpent, bob}, ""},
		{"spent Claude profile, fresh Codex login", []srUsageRow{claudeSpent, aliceFresh, bob}, ""},
		{"spent Codex login", []srUsageRow{claudeSpent, aliceSpent, bob}, "Active Codex login alice@example.com is exhausted; recommended: bob@example.com"},
		{"spent Codex login, only a Claude profile recommended", []srUsageRow{aliceSpent, claudeFresh}, ""},
		{"spent Codex login, Claude recommended first", []srUsageRow{claudeFresh, aliceSpent, bob}, "recommended: bob@example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			srRunner{program: "sr", out: &out}.recommendOverExhaustedActive(tc.rows)
			if tc.want == "" && out.Len() != 0 {
				t.Fatalf("recommended over a login that is not spent: %q", out.String())
			}
			if tc.want != "" && !strings.Contains(out.String(), tc.want) {
				t.Fatalf("output %q lacks %q", out.String(), tc.want)
			}
		})
	}
}

// An empty pool plus a personal ~/.codex login: status, statusOne, bare `sr`
// and pick must never pull that login into the pool (upstream auto-imported it
// in all four). `sr import` stays the explicit way.
func TestSRViewsNeverImportThePersonalCodexLogin(t *testing.T) {
	// `sr <email>` is statusOne.
	for _, args := range [][]string{{"status"}, {"alice@example.com"}, nil, {"pick"}, {"switch"}} {
		t.Run(strings.Join(append([]string{"sr"}, args...), " "), func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			t.Setenv("HOME", home)
			t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
			t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(root, "state"))
			t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(root, "cloud.json"))
			t.Setenv("SUBROUTER_SESSIONS", "")
			if err := accounts.WriteActiveCodexAuth(testCodexAuth("alice@example.com", "acct_personal")); err != nil {
				t.Fatal(err)
			}
			store := accounts.CodexStore{Dir: filepath.Join(root, "state", "codex", "accounts")}
			var out bytes.Buffer
			runner := srRunner{
				program: "sr",
				store:   store,
				in:      strings.NewReader(""),
				out:     &out,
				errOut:  &out,
				grok:    &fakeGrokStore{},
				client: &http.Client{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) {
					return usageResponse(1), nil
				})},
			}
			// pick and `sr <email>` refuse an empty pool; the error is not the point.
			_ = runner.run(context.Background(), args)
			stored, err := store.ListStored()
			if err != nil {
				t.Fatal(err)
			}
			if len(stored) != 0 {
				t.Fatalf("sr %v imported the personal ~/.codex login into the pool: %+v\n%s", args, stored, out.String())
			}
			if strings.Contains(out.String(), "Auto-imported") {
				t.Fatalf("sr %v reported an import:\n%s", args, out.String())
			}
		})
	}
}

func TestSRPickSwitchesToRecommendedAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	store := accounts.DefaultCodexStore()
	activeAuth := testCodexAuth("alice@example.com", "acct_active")
	bestAuth := testCodexAuth("bob@example.com", "acct_best")
	for email, auth := range map[string]accounts.CodexAuthFile{
		"alice@example.com": activeAuth,
		"bob@example.com":   bestAuth,
	} {
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email:   email,
			AddedAt: time.Now().UTC().Format(time.RFC3339),
			Auth:    auth,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := accounts.WriteActiveCodexAuth(activeAuth); err != nil {
		t.Fatal(err)
	}

	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{
		codexRow("alice@example.com", true, 0, 80),
		codexRow("bob@example.com", false, 0, 1),
	}, true, nil)
	var out bytes.Buffer
	runner := srRunner{
		store:  store,
		in:     strings.NewReader(""),
		out:    &out,
		errOut: &out,
	}

	if err := runner.run(context.Background(), []string{"pick"}); err != nil {
		t.Fatal(err)
	}

	active, ok, err := accounts.ReadActiveCodexAuth()
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("missing active auth")
	}
	email, err := accounts.ExtractEmailFromJWT(active.Tokens.IDToken)
	if err != nil {
		t.Fatal(err)
	}
	if email != "bob@example.com" {
		t.Fatalf("active email = %q, want bob@example.com", email)
	}
	if !strings.Contains(out.String(), "Picked recommended account: bob@example.com") {
		t.Fatalf("missing pick confirmation:\n%s", out.String())
	}
	if strings.Contains(out.String(), "alice@example.com") {
		t.Fatalf("successful pick should only display the picked row:\n%s", out.String())
	}

	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{codexRow("bob@example.com", true, 20, 20)}, true, nil)
	if err := runner.run(t.Context(), []string{"pick"}); err != nil || !strings.Contains(out.String(), "Already using recommended account: bob@example.com") {
		t.Fatalf("the one in use is the best: %v\n%s", err, out.String())
	}
	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{codexRow("bob@example.com", true, 100, 100)}, true, nil)
	if err := runner.run(t.Context(), []string{"pick"}); err == nil || !strings.Contains(err.Error(), "no recommended account has quota") {
		t.Fatalf("none is left, and pick says %v", err)
	}
}

func TestSRDefaultShowsCookedAccountAndDoesNotPromptWhenAllCooked(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	store := accounts.DefaultCodexStore()
	activeAuth := testCodexAuth("alice@example.com", "acct_active")
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "alice@example.com",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    activeAuth,
	}); err != nil {
		t.Fatal(err)
	}
	if err := accounts.WriteActiveCodexAuth(activeAuth); err != nil {
		t.Fatal(err)
	}

	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{codexRow("alice@example.com", true, 0, 100)}, true, nil)
	var out bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   store,
		in:      strings.NewReader(""),
		out:     &out,
		errOut:  &out,
	}

	if err := runner.run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	got := out.String()
	// The owner, 2026-12-27, with six more Codex accounts on a box: "All of your
	// OAuth accounts are unavailable" was said of the one login here.
	if strings.Contains(got, "All of your") {
		t.Fatalf("one login here is called all accounts:\n%s", got)
	}
	// The Status cell names the spent week (PATCHES §113); the State and
	// Use cells said "active, cooked" and "cooked, cannot switch".
	if !strings.Contains(got, "week out") {
		t.Fatalf("missing cooked row state:\n%s", got)
	}
	if strings.Contains(got, "Switch to (#):") {
		t.Fatalf("should not prompt when all OAuth accounts are cooked:\n%s", got)
	}

	serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{codexRow("alice@example.com", true, 100, 55)}, true, nil)
	out.Reset()
	if err := runner.run(t.Context(), nil); err != nil || !strings.Contains(out.String(), "5h out, back ") || strings.Contains(out.String(), "week out") || strings.Contains(out.String(), "Switch to (#):") {
		t.Fatalf("with its 5h out alone: %v\n%s", err, out.String())
	}
}

// No switch goes to a spent account, named or picked by its number, and a refused one leaves your own login as it is.
func TestNoSwitchGoesToASpentAccount(t *testing.T) {
	for _, test := range []struct {
		in          string
		args        []string
		short, week float64
		says        string
	}{
		{"", []string{"switch", "spent@example.com"}, 0, 100, "account is cooked"},
		{"2\n", nil, 0, 100, "account is cooked"},
		{"2\n", nil, 100, 20, "account is temporarily cooked"},
	} {
		sandboxHostConfig(t)
		store, own := accounts.DefaultCodexStore(), testCodexAuth("active@example.com", "acct_active")
		for email, auth := range map[string]accounts.CodexAuthFile{"active@example.com": own, "spent@example.com": testCodexAuth("spent@example.com", "acct_spent")} {
			if err := store.SaveStored(accounts.StoredCodexAccount{Email: email, AddedAt: "2026-01-01T00:00:00Z", Auth: auth}); err != nil {
				t.Fatal(err)
			}
		}
		if err := accounts.WriteActiveCodexAuth(own); err != nil {
			t.Fatal(err)
		}
		serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{codexRow("active@example.com", true, 0, 0), codexRow("spent@example.com", false, test.short, test.week)}, true, nil)
		var out bytes.Buffer
		err := srRunner{program: "sr", store: store, in: strings.NewReader(test.in), out: &out, errOut: &out}.run(t.Context(), test.args)
		if err == nil || !strings.Contains(err.Error(), test.says) {
			t.Errorf("sr %v, then %q: %v, want %s", test.args, test.in, err, test.says)
		}
		if left, ok, err := accounts.ReadActiveCodexAuth(); err != nil || !ok || left.Tokens.IDToken != own.Tokens.IDToken {
			t.Errorf("sr %v changed the login of ~/.codex: %v", test.args, err)
		}
	}
}

// A plan is spent before a key that costs money, and an account that does not work is recommended to nobody.
func TestTheRecommendedAccount(t *testing.T) {
	plan := func(email string, left float64) srUsageRow {
		return srUsageRow{email: email, authMode: accounts.AuthModeOAuth, headroom: left, authChecked: true, authValid: true}
	}
	key := func(email string) srUsageRow {
		return srUsageRow{email: email, authMode: accounts.AuthModeAPIKey, headroom: 1}
	}
	with := func(row srUsageRow, change func(*srUsageRow)) srUsageRow { change(&row); return row }
	refused := with(plan("refused", 1), func(r *srUsageRow) { r.err = errors.New("401 Unauthorized") })
	for name, test := range map[string]struct {
		rows []srUsageRow
		want string
	}{
		"the fuller plan": {[]srUsageRow{key("key"), plan("less", 0.9), plan("more", 1)}, "more"},
		"a key once the plans are out": {[]srUsageRow{with(plan("out", 0), func(r *srUsageRow) {
			r.verdict = &selectacct.NewSessionVerdict{Reason: selectacct.VerdictExhausted}
		}), key("key")}, "key"},
		"none that is spent":    {[]srUsageRow{with(plan("week", 0), func(r *srUsageRow) { r.cooked = true }), with(plan("5h", 0), func(r *srUsageRow) { r.tempCooked = true })}, ""},
		"none that was refused": {[]srUsageRow{refused, plan("works", 0.1)}, "works"},
		"no Claude account":     {[]srUsageRow{with(plan("claude", 1), func(r *srUsageRow) { r.provider = accounts.ProviderClaude }), plan("codex", 0.1)}, "codex"},
	} {
		rankUsageRows(test.rows)
		if got := strings.Join(recommendedUsageRowEmails(test.rows), " "); got != test.want {
			t.Errorf("%s: recommended %q, want %q", name, got, test.want)
		}
	}
}

func recommendedUsageRowEmails(rows []srUsageRow) []string {
	var emails []string
	for _, row := range rows {
		if row.gtoRecommended {
			emails = append(emails, row.email)
		}
	}
	return emails
}

// weekUsageRow is an OAuth row with a 10%-used 5h window and a weekly window
// weeklyUsed% used that resets in weeklyReset (0: no reset time reported).
func weekUsageRow(provider accounts.Provider, email string, weeklyUsed float64, weeklyReset time.Duration) srUsageRow {
	short, long := "primary", "secondary"
	if provider == accounts.ProviderClaude {
		short, long = "5h", "7d"
	}
	windows := []accounts.UsageWindow{
		{Name: short, UsedPercent: 10, LimitWindowSeconds: int64(5 * time.Hour / time.Second), ResetAfterSeconds: int64(2 * time.Hour / time.Second)},
		{Name: long, UsedPercent: weeklyUsed, LimitWindowSeconds: int64(7 * 24 * time.Hour / time.Second), ResetAfterSeconds: int64(weeklyReset / time.Second)},
	}
	return srUsageRow{email: email, provider: provider, authMode: accounts.AuthModeOAuth, windows: windows, headroom: leastLeft(windows)}
}

func requireListedInOrder(t *testing.T, text string, names ...string) {
	t.Helper()
	last := -1
	for _, name := range names {
		at := strings.Index(text, name)
		if at < 0 || at < last {
			t.Fatalf("want rows listed as %v:\n%s", names, text)
		}
		last = at
	}
}

var recStateMarker = regexp.MustCompile(`\brec\b`)

func TestSRStatusListsEachHeadingByWeeklyRollLongestFirst(t *testing.T) {
	day := 24 * time.Hour
	rows := []srUsageRow{
		weekUsageRow(accounts.ProviderCodex, "cx-1h", 10, time.Hour),
		weekUsageRow(accounts.ProviderClaude, "cl-3d", 30, 3*day),
		weekUsageRow(accounts.ProviderCodex, "cx-6d", 50, 6*day),
		weekUsageRow(accounts.ProviderClaude, "cl-1h", 10, time.Hour),
		weekUsageRow(accounts.ProviderCodex, "cx-3d", 30, 3*day),
		weekUsageRow(accounts.ProviderClaude, "cl-6d", 50, 6*day),
	}

	rankUsageRows(rows)
	var out bytes.Buffer
	displayUsageRows(&out, "sr", rows, true)
	text := out.String()

	requireListedInOrder(t, text, "cx-6d", "cx-3d", "cx-1h", "cl-6d", "cl-3d", "cl-1h")
	// The recommendation is unchanged by the display order: the Codex account
	// with the most headroom whose week rolls soonest, now listed last. The
	// table does not print it; `sr status --json` says "rec".
	var recommended []string
	for _, row := range rows {
		if row.gtoRecommended && usageProvider(row) == accounts.ProviderCodex {
			recommended = append(recommended, row.email)
		}
	}
	if len(recommended) != 1 || recommended[0] != "cx-1h" || recStateMarker.MatchString(text) {
		t.Fatalf("rows recommended = %q, want only cx-1h, and no rec in the table:\n%s", recommended, text)
	}
	if target := recommendedUsableUsageRow(rows); target == nil || target.email != "cx-1h" {
		t.Fatalf("sr pick target = %+v, want cx-1h", target)
	}

	// Below them the rows whose week has no roll, then those without a week, then those that do not work.
	broken, refused, noWeek := weekUsageRow(accounts.ProviderCodex, "broken", 10, 6*day), weekUsageRow(accounts.ProviderCodex, "refused", 10, time.Hour), weekUsageRow(accounts.ProviderCodex, "no-week", 0, 0)
	broken.err, refused.authChecked, noWeek.windows = errors.New("401 Unauthorized"), true, noWeek.windows[:1]
	rows = []srUsageRow{refused, broken, noWeek, weekUsageRow(accounts.ProviderCodex, "no-roll", 30, 0),
		weekUsageRow(accounts.ProviderCodex, "less-left", 70, 2*day), weekUsageRow(accounts.ProviderCodex, "more-left", 20, 2*day)}
	rankUsageRows(rows)
	out.Reset()
	displayUsageRows(&out, "sr", rows, false)
	requireListedInOrder(t, out.String(), "more-left", "less-left", "no-roll", "no-week", "broken", "refused")
}

// The table stays whole at any width: no line is wider than the terminal, whatever the names and however many columns there are, and
// nothing is cut within a letter.
func TestNoLineOfTheTableIsWiderThanTheTerminal(t *testing.T) {
	meter := func(name string, used float64) accounts.UsageWindow {
		return accounts.UsageWindow{Name: name, UsedPercent: used, ResetAfterSeconds: 4*3600 + 34*60}
	}
	all := []accounts.UsageWindow{meter("5h", 0), meter("7d", 20), meter("oauth-apps-weekly", 100), meter("opus-weekly", 0), meter("sonnet-weekly", 0), meter("extra", 0)}
	codex := codexWindows(33)
	rows := []srUsageRow{
		{email: "工程师-👩🏽‍💻-équipe@example.com", planType: "max", provider: accounts.ProviderClaude, authMode: accounts.AuthModeOAuth, windows: all[:3]},
		{email: strings.Repeat("a", 60) + "@example.com", planType: "enterprise", provider: accounts.ProviderClaude, authMode: accounts.AuthModeOAuth, windows: all, active: true},
		{email: strings.Repeat("b", 60) + "@example.com", planType: "pro", provider: accounts.ProviderCodex, authMode: accounts.AuthModeOAuth, windows: codex},
		{email: "kimi-subscription:" + strings.Repeat("c", 60), provider: accounts.ProviderKimi, authMode: accounts.AuthModeOAuth, windows: all[:2]},
		{email: "qwen-token:" + strings.Repeat("d", 60), provider: accounts.ProviderQwenToken, authMode: accounts.AuthModeAPIKey, planType: "Standard", providerHealth: "auth ok", windows: codex, quotaUsageKnown: true},
		{email: "deepseek:界界界" + strings.Repeat("界", 30), provider: accounts.ProviderDeepSeek, authMode: accounts.AuthModeAPIKey, providerHealth: "auth ok"},
	}
	for _, width := range []int{200, 137, 100, 80} {
		t.Setenv("COLUMNS", strconv.Itoa(width))
		var out bytes.Buffer
		displayUsageRows(&out, "sr", rows, true)
		if !utf8.ValidString(out.String()) {
			t.Fatalf("at %d columns a letter was cut:\n%q", width, out.String())
		}
		assertUsageGridLineWidths(t, out.String(), width)
		if width >= 137 && (!strings.Contains(out.String(), "Token Plan Standard") || !strings.Contains(out.String(), "Opus")) {
			t.Errorf("at %d columns there is room for all:\n%s", width, out.String())
		}
	}
}

func mustAtoi(t *testing.T, value string) int {
	t.Helper()
	parsed, err := strconv.Atoi(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func assertUsageGridLineWidths(t *testing.T, output string, width int) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSuffix(output, "\n"), "\n") {
		if lineWidth := runewidth.StringWidth(line); lineWidth > width {
			t.Fatalf("line width = %d, want <= %d:\n%s", lineWidth, width, line)
		}
	}
}

func srFloatPtr(v float64) *float64 { return &v }

func testJWT(claims map[string]any) string {
	header, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func testCodexAuth(email, accountID string) accounts.CodexAuthFile {
	access := testJWT(map[string]any{
		"exp": time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": accountID,
			"chatgpt_user_id":    "user:" + email,
		},
		"https://api.openai.com/profile": map[string]any{
			"email": email,
		},
	})
	id := testJWT(map[string]any{
		"exp":                         time.Now().Add(time.Hour).Unix(),
		"email":                       email,
		"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "user:" + email, "chatgpt_account_id": accountID},
	})
	return accounts.CodexAuthFile{AuthMode: "chatgpt", Tokens: &accounts.CodexTokens{
		AccessToken:  access,
		RefreshToken: "refresh-" + accountID,
		IDToken:      id,
	}}
}

func installFakeCodexLogin(t *testing.T, home string, auth accounts.CodexAuthFile) {
	t.Helper()
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body, err := json.MarshalIndent(auth, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	// Real codex writes into CODEX_HOME when it is set, falling back to
	// ~/.codex. The fake has to honor the same precedence or it cannot show
	// whether a login was correctly isolated away from the active session.
	script := "#!/bin/sh\n" +
		"test \"$1\" = login || exit 2\n" +
		"codex_home=${CODEX_HOME:-$HOME/.codex}\n" +
		"mkdir -p \"$codex_home\"\n" +
		"cat > \"$codex_home/auth.json\" <<'JSON'\n" +
		string(body) + "\nJSON\n"
	path := filepath.Join(binDir, "codex")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

type srRoundTripFunc func(*http.Request) (*http.Response, error)

func (f srRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func usageResponse(usedPercent float64) *http.Response {
	return usageResponseWindows(usedPercent, 0)
}

func usageResponseWindows(primaryUsedPercent, secondaryUsedPercent float64) *http.Response {
	body, _ := json.Marshal(map[string]any{
		"plan_type": "pro",
		"rate_limit": map[string]any{
			"primary_window": map[string]any{
				"used_percent":         primaryUsedPercent,
				"limit_window_seconds": int64((5 * time.Hour) / time.Second),
				"reset_after_seconds":  int64((3 * time.Hour) / time.Second),
			},
			"secondary_window": map[string]any{
				"used_percent":         secondaryUsedPercent,
				"limit_window_seconds": int64((7 * 24 * time.Hour) / time.Second),
				"reset_after_seconds":  int64((6 * 24 * time.Hour) / time.Second),
			},
		},
	})
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

// A credential Anthropic revoked is published with no error, so the error
// footnote never covered it, and the table said "re-add" -- the setup-token
// verb, which on 2026-09-27 minted setup tokens for OAuth accounts (PATCHES
// §36). A revoked OAuth row says re-auth and names the command.
func TestRevokedClaudeServerRowNamesTheReauthCommand(t *testing.T) {
	t.Setenv("COLUMNS", "200")
	rows := usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{{
		AccountStatus: proxy.AccountStatus{ID: "chip-6", Email: "chip-6@corp.example", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		RevokedSince:  time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC),
		RevokedKind:   "revoked",
	}})
	if len(rows) != 1 || rows[0].err != nil {
		t.Fatalf("rows = %+v, want one revoked row without an error", rows)
	}
	var out bytes.Buffer
	displayUsageRows(&out, "sr", rows, false)
	text := out.String()
	if !strings.Contains(text, "chip-6@corp.example [claude]: revoked since 10-09 01:00Z (re-auth with: sr claude addr chip-6)") {
		t.Fatalf("revoked row names no repair command:\n%s", text)
	}
	if strings.Contains(text, "re-add") || strings.Contains(text, "sr claude add ") {
		t.Fatalf("revoked OAuth row names the setup-token verb:\n%s", text)
	}
}

func TestUsageErrorFootnoteShowsProviderAndReaddCommand(t *testing.T) {
	t.Setenv("COLUMNS", "200")
	// A server's rows are profiles on that server, built the way `sr status`
	// builds them. The daemon publishes a Claude profile's oauthAccount address
	// as its email, and the row shows that; the hint must name the profile ID,
	// or `sr claude addr <email>` on the server signs in a new profile beside
	// the dead one.
	serverRows := usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{
		{AccountStatus: proxy.AccountStatus{ID: "chip-5", Email: "user@corp.example", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Error: "Claude OAuth refresh failed: 400 Bad Request: invalid_grant"}},
		{AccountStatus: proxy.AccountStatus{ID: "old-token", Email: "old@corp.example", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Error: `Claude profile "old-token" has no usable credential: setup token expired 2026-09-01; re-add with 'sr claude add old-token'`}},
		{
			AccountStatus: proxy.AccountStatus{ID: "codex-owner-1a", Label: "tin@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth},
			LoginUnusable: "the provider answered 401 Unauthorized to a turn",
		},
	}, "box")
	// Calibration: the rows show the emails, so a hint built from what the
	// row shows would name them. Since upstream #406 a server row keeps the
	// stable ID in email and shows the login address (displayUsageAccountName).
	if len(serverRows) != 3 || !slices.ContainsFunc(serverRows, func(row srUsageRow) bool { return displayUsageAccountName(row) == "user@corp.example" }) {
		t.Fatalf("server rows = %+v, want three rows displaying the account emails", serverRows)
	}
	var out bytes.Buffer
	displayUsageRows(&out, "sr", append([]srUsageRow{
		{
			email:    "codex-broken@example.com",
			authMode: accounts.AuthModeOAuth,
			err:      errors.New("usage fetch failed: 401 Unauthorized"),
		},
		{
			email:         "seven-alpha",
			provider:      accounts.ProviderClaude,
			claudeProfile: "seven-alpha",
			err:           errors.New("Claude OAuth refresh failed: 400 Bad Request: invalid_grant"),
		},
		{
			email:         "year-token",
			provider:      accounts.ProviderClaude,
			claudeProfile: "year-token",
			err:           errors.New(`Claude profile "year-token" has no usable credential: setup token expired 2026-09-01`),
		},
		{
			email:    "codex-flaky@example.com",
			authMode: accounts.AuthModeOAuth,
			err:      errors.New("usage fetch failed: connection refused"),
		},
		{email: "kimi-subscription:work", provider: accounts.ProviderKimi, authMode: accounts.AuthModeOAuth, err: errors.New("401 Unauthorized")},
		{email: "grok-subscription", provider: accounts.ProviderGrok, authMode: accounts.AuthModeOAuth, err: errors.New("401 Unauthorized")},
	}, serverRows...), false)
	text := out.String()
	// A Codex row names the isolated add pinned to its login (PATCHES §136);
	// it said `sr add`, a bare add that prompts for a provider.
	if !strings.Contains(text, "codex-broken@example.com [codex]: usage fetch failed: 401 Unauthorized (re-add with: sr codex add codex-broken@example.com)") {
		t.Fatalf("codex 401 footnote missing provider/re-add hint:\n%s", text)
	}
	// The Claude hint names the repair for the row's login, with its name
	// (PATCHES §36). It said `sr add claude` for all of them: the setup-token
	// verb, nameless, which minted setup tokens for OAuth accounts on 2026-09-27.
	for _, want := range []string{
		"seven-alpha [claude]: Claude OAuth refresh failed: 400 Bad Request: invalid_grant (re-auth with: sr claude addr seven-alpha)",
		"setup token expired 2026-09-01 (re-add with: sr claude add year-token)",
		"user@corp.example [claude]: Claude OAuth refresh failed: 400 Bad Request: invalid_grant (re-auth with: sr claude addr chip-5)",
		"(re-add with: sr claude add old-token && sr claude push old-token box)",
		"(re-add with: SUBROUTER_CODEX_SERVER=box sr codex add tin@example.com)",
		"(re-add with: sr add kimi work)", // the bare `sr add` offers Codex and Claude alone
		"(re-add with: sr add grok)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("claude footnote missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "addr user@corp.example") || strings.Contains(text, "add old@corp.example") {
		t.Fatalf("a server row's hint names the account email, not the server's profile:\n%s", text)
	}
	if strings.Contains(text, "sr add claude") {
		t.Fatalf("a Claude footnote still names the nameless setup-token verb:\n%s", text)
	}
	// Hosted cmux storage is the exception: there `sr add claude` is that
	// storage's own add, the only way back in.
	hosted := usageRowsFromHostedStatuses([]proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{
		ID: "team-claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth,
		Error: "Claude OAuth refresh failed: 400 Bad Request: invalid_grant",
	}}})
	out.Reset()
	displayUsageRows(&out, "sr", hosted, false)
	if !strings.Contains(out.String(), "invalid_grant (re-add with: sr add claude)") {
		t.Fatalf("hosted Claude footnote lost the hosted add:\n%s", out.String())
	}
	if strings.Contains(text, "codex-flaky@example.com [codex]: usage fetch failed: connection refused (re-add") {
		t.Fatalf("transient error should not suggest re-add:\n%s", text)
	}
	if !strings.Contains(text, "codex-flaky@example.com [codex]: usage fetch failed: connection refused") {
		t.Fatalf("transient error footnote should still show provider:\n%s", text)
	}
}

func TestRankUsageRowsKeepsProviderHeadingsContiguous(t *testing.T) {
	rows := []srUsageRow{
		{email: "qwen-token:z", provider: accounts.ProviderQwenToken, authMode: accounts.AuthModeAPIKey},
		{email: "kimi:z-api", provider: accounts.ProviderKimi, authMode: accounts.AuthModeAPIKey},
		{email: "qwen-token:a", provider: accounts.ProviderQwenToken, authMode: accounts.AuthModeAPIKey},
		{email: "kimi:a-oauth", provider: accounts.ProviderKimi, authMode: accounts.AuthModeOAuth},
	}
	rankUsageRows(rows)
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, usageProviderLabel(row))
	}
	want := []string{
		"Kimi API-key accounts",
		"Kimi subscription accounts",
		"Qwen accounts",
		"Qwen accounts",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("provider groups = %v, want %v", got, want)
	}
}

// Both meters of a Kimi plan are shown, and a key's only when the vendor told of them.
func TestTheMetersOfAKimiPlan(t *testing.T) {
	t.Setenv("COLUMNS", "120")
	windows := []accounts.UsageWindow{
		{Name: "5h", UsedPercent: 25, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600},
		{Name: "weekly", UsedPercent: 40, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: 2 * 86400},
	}
	for _, mode := range []accounts.AuthMode{accounts.AuthModeOAuth, accounts.AuthModeAPIKey} {
		var out bytes.Buffer
		displayUsageRows(&out, "sr", []srUsageRow{{email: "kimi-code", provider: accounts.ProviderKimi, authMode: mode, windows: windows, quotaUsageKnown: true}}, false)
		if !strings.Contains(out.String(), "75%/1h") || !strings.Contains(out.String(), "60%/2d") {
			t.Errorf("%s:\n%s", mode, out.String())
		}
	}
	var out bytes.Buffer
	displayUsageRows(&out, "sr", []srUsageRow{{email: "kimi:key", provider: accounts.ProviderKimi, authMode: accounts.AuthModeAPIKey}}, false)
	if strings.Contains(out.String(), "5h") || strings.Contains(out.String(), "Weekly") {
		t.Errorf("a key without a quota has empty meters:\n%s", out.String())
	}
}

func TestAPIKeyProviderStatusUsesCompactRoutingColumns(t *testing.T) {
	t.Setenv("COLUMNS", "120")
	var out bytes.Buffer
	rows := []srUsageRow{
		{email: "deepseek:primary", provider: accounts.ProviderDeepSeek, authMode: accounts.AuthModeAPIKey, providerHealth: "auth ok", planType: "credits, per token", assignedSessions: 2, sessionsKnown: true},
		{email: "deepseek:reserve", provider: accounts.ProviderDeepSeek, authMode: accounts.AuthModeAPIKey, providerHealth: "auth ok", planType: "credits, per token", sessionsKnown: true},
	}
	// Of a vendor that `serve` was told of, sr knows the name alone.
	rows = append(rows, srUsageRow{email: "acme-relay:one", provider: "acme-relay", authMode: accounts.AuthModeAPIKey})
	rankUsageRows(rows)
	displayUsageRows(&out, "sr", rows, false)
	text := out.String()
	for _, want := range []string{"Acme-relay accounts", "Deepseek accounts", "Account", "Plan", "State", "Use", "credits", "active", "rec", "ready", "quota not exposed"} {
		if !strings.Contains(text, want) {
			t.Fatalf("compact API-key provider status should show %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"Key ID", "Sessions", "Models", "Endpoints", "Quota", "5h", "7d"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("compact API-key provider status should not show %q:\n%s", unwanted, text)
		}
	}
}

func TestQwenStatusKeepsMultipleKeysAsSeparateAccounts(t *testing.T) {
	var out bytes.Buffer
	rows := []srUsageRow{
		{email: "qwen-token:team-a", provider: accounts.ProviderQwenToken, authMode: accounts.AuthModeAPIKey, planType: "Lite", providerHealth: "auth ok", quotaStatus: "live", accountIdentity: "first@example.com", assignedSessions: 2, sessionsKnown: true, windows: []accounts.UsageWindow{{Name: "7d", UsedPercent: 25, LimitWindowSeconds: int64((7 * 24 * time.Hour) / time.Second), ResetAfterSeconds: 2 * 86400}}},
		{email: "qwen-token:team-b", provider: accounts.ProviderQwenToken, authMode: accounts.AuthModeAPIKey, planType: "Pro", providerHealth: "auth ok", quotaStatus: "live", accountIdentity: "second@example.com", assignedSessions: 0, sessionsKnown: true, windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 10, LimitWindowSeconds: int64((5 * time.Hour) / time.Second), ResetAfterSeconds: 3600}, {Name: "7d", UsedPercent: 40, LimitWindowSeconds: int64((7 * 24 * time.Hour) / time.Second), ResetAfterSeconds: 3 * 86400}}},
	}
	for i := range rows {
		rows[i].quotaUsageKnown = true
		rows[i].headroom = leastLeft(rows[i].windows)
	}
	rankUsageRows(rows)
	displayUsageRows(&out, "sr", rows, false)
	text := out.String()
	for _, want := range []string{"Lite", "Pro", "active", "rec", "75% left", "60% left", "75%/2d", "90%/1h", "60%/3d", "first@example.com", "second@example.com"} {
		if !strings.Contains(text, want) {
			t.Fatalf("Qwen status should show %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"qwen-token:team-", "unknown"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("Qwen status should not show %q:\n%s", unwanted, text)
		}
	}
	// A meter that the vendor did not report has no column, and one that is spent since its roll says that it is old.
	out.Reset()
	weekly := rows[:1]
	weekly[0].windows = []accounts.UsageWindow{{Name: "7d", UsedPercent: 100, ResetAt: time.Now().Add(-time.Minute)}}
	displayUsageRows(&out, "sr", weekly, false)
	if strings.Contains(out.String(), "5h") || !strings.Contains(out.String(), "0%/stale") {
		t.Errorf("a plan with a week alone, read before its roll:\n%s", out.String())
	}
}

func TestQwenStatusDisambiguatesSharedLoginWithSavedLabel(t *testing.T) {
	t.Setenv("COLUMNS", "160")
	var out bytes.Buffer
	displayUsageRows(&out, "sr", []srUsageRow{
		{email: "qwen-token:large", provider: accounts.ProviderQwenToken, authMode: accounts.AuthModeAPIKey, accountIdentity: "same@example.com"},
		{email: "qwen-token:small", provider: accounts.ProviderQwenToken, authMode: accounts.AuthModeAPIKey, accountIdentity: "same@example.com"},
	}, false)
	for _, want := range []string{"same@example.com (large)", "same@example.com (small)"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("duplicate Qwen login should retain saved-label disambiguation %q:\n%s", want, out.String())
		}
	}
}

// What other vendors' accounts show in State and Use, and whether one is recommended. Qwen has two logins: the one that shows its
// figures says nothing of the key that turns go with, so its end does not take the key out.
func TestTheStateOfOtherVendorsAccounts(t *testing.T) {
	spent := []accounts.UsageWindow{{Name: "7d", UsedPercent: 100, LimitWindowSeconds: 7 * 86400}}
	for name, test := range map[string]struct {
		status      proxy.AccountUsageStatus
		state, use  string
		recommended bool
	}{
		"a Qwen key whose console login ended": {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true, Error: "Qwen console login needed"},
			QuotaStatus: "login needed", Windows: []accounts.UsageWindow{{Name: "7d", UsedPercent: 20, ResetAfterSeconds: 3600}}}, "rec", "quota login needed", true},
		"a Qwen key that nobody tried": {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey}, QuotaStatus: "login needed"}, "login needed", "quota not exposed", false},
		"a Qwen key without figures":   {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true}}, "rec", "quota not exposed", true},
		"a Qwen plan that is out": {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true},
			QuotaStatus: "live", QuotaUsageKnown: true, Windows: spent}, "ready", "cooked, cannot switch", false},
		"a Kimi key whose figures were refused, with the last ones": {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true, Error: "usage fetch failed: 429 Too Many Requests"},
			QuotaUsageKnown: true, Windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 26, ResetAfterSeconds: 3600}}}, "error", "74% left", false},
		"a Kimi key that works": {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true},
			QuotaUsageKnown: true, Windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 10, LimitWindowSeconds: 5 * 3600}}}, "rec", "90% left", true},
		"a Kimi key whose 5h is out": {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true},
			QuotaUsageKnown: true, Windows: []accounts.UsageWindow{{Name: "5h", UsedPercent: 100, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 900}}}, "ready", "temp cooked, cannot start", false},
		"a Kimi login in use":                  {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth}, Active: true}, "active, rec", "OAuth quota only", true},
		"a Grok login, which nobody can check": {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderGrok, AuthMode: accounts.AuthModeOAuth}}, "stored", "quota not exposed", false},
		"a key that was refused":               {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true}}, "bad key", "quota not exposed", false},
	} {
		test.status.ID = "one"
		row := usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{test.status})[0]
		if state, use := usageGridState(row), compactPickReason(row); state != test.state || use != test.use || row.gtoRecommended != test.recommended {
			t.Errorf("%s: %q, %q, recommended %t, want %q, %q, %t", name, state, use, row.gtoRecommended, test.state, test.use, test.recommended)
		}
	}
}

func TestUsageRowsFromServerApplyKimiAPIKeyQuota(t *testing.T) {
	rows := usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{{
		AccountStatus:   proxy.AccountStatus{ID: "kimi:work-key", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true},
		QuotaUsageKnown: true,
		Windows: []accounts.UsageWindow{
			{Name: "5h", UsedPercent: 100, LimitWindowSeconds: int64((5 * time.Hour) / time.Second), ResetAfterSeconds: 900},
			{Name: "weekly", UsedPercent: 20, LimitWindowSeconds: int64((7 * 24 * time.Hour) / time.Second)},
		},
	}})
	if len(rows) != 1 || rows[0].providerHealth != "auth ok" || !rows[0].tempCooked || rows[0].headroom != 0 {
		t.Fatalf("remote Kimi quota was not applied: %+v", rows)
	}
}

// The name that sr list prints is one that the commands take, for one email's two workspaces too: until 2026-12-29 sr remove alone did.
func TestTheNameThatListPrintsIsTaken(t *testing.T) {
	sandboxHostConfig(t)
	store := accounts.DefaultCodexStore()
	for _, workspace := range []string{"11111111-one", "22222222-two"} {
		saveCodexRecord(t, store, "codex-owner-"+workspace, "", testCodexAuthOnPlan("owner@example.com", workspace, "pro"))
	}
	sr := func(args ...string) string {
		out, err := runCodexSwitch(store, "sr", "", accounts.CodexAuthFile{}, args...)
		if err != nil {
			t.Errorf("sr %q: %v", args, err)
		}
		return out
	}
	for _, name := range []string{"owner@example.com (workspace 11111111)", "owner@example.com (workspace 22222222)"} {
		if listed := sr("list"); !strings.Contains(listed, "  "+name+"  ") {
			t.Fatalf("sr list says %q", listed)
		}
		sr("trace", name)
		sr("switch", name)
		if listed := sr("list"); !strings.Contains(listed, "  "+name+" *") {
			t.Errorf("after sr switch %q sr list says %q", name, listed)
		}
	}
}

// Two workspaces that list as the same text are ambiguous, not missing, so
// the error points at sr list --ids instead of "no account found".
func TestFindStoredReportsDuplicateDisplayNameAsAmbiguous(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	for _, key := range []string{"codex-owner-a", "codex-owner-b"} {
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email: key, AddedAt: "2026-01-01T00:00:00Z",
			Auth: testCodexAuth("shared@example.com", "workspace-"+key),
		}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := store.ListStored()
	if err != nil || len(all) != 2 {
		t.Fatalf("ListStored = %d, %v", len(all), err)
	}
	listed := localAccountDisplayName(all[0], false)
	if other := localAccountDisplayName(all[1], false); other != listed {
		t.Skipf("fixture accounts list differently (%q, %q)", listed, other)
	}
	_, ok, err := store.FindStored(listed)
	if ok || err == nil || !strings.Contains(err.Error(), "multiple accounts match") {
		t.Fatalf("FindStored(%q) = %v, %v; want an ambiguity error", listed, ok, err)
	}
}

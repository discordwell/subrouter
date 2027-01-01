package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/mattn/go-runewidth"
)

// fakeGrokStore is Grok's sign-in and the one login that a machine has of it.
type fakeGrokStore struct {
	removed    bool
	credential agentgrok.CredentialInfo
	account    baseaccount.Account
}

func (s *fakeGrokStore) Authorize(context.Context, *http.Client, io.Writer) (agentgrok.CredentialInfo, error) {
	return s.credential, nil
}

func (s *fakeGrokStore) SaveCredential(credential agentgrok.CredentialInfo) (baseaccount.Account, error) {
	s.account = baseaccount.Account{ID: "grok-subscription", Provider: baseaccount.ProviderGrok, AuthMode: baseaccount.AuthModeOAuth, Email: credential.Email}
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

// generationOf is what the running daemon looks at beside the accounts to learn that one of them came or went.
func generationOf(store accounts.CodexStore) string {
	body, _ := os.ReadFile(filepath.Join(store.StoreDir(), ".account-generation"))
	return string(body)
}

// The running daemon hears of each account that comes, gets another key or goes, for every provider that there is. No secret is printed,
// a removal takes that account alone, with the second secret that one of Qwen has, and the key of one provider never brings your own
// Codex login into the pool.
func TestTheDaemonHearsOfEachAccountThatComesOrGoes(t *testing.T) {
	grok := &fakeGrokStore{credential: agentgrok.CredentialInfo{AccessToken: "secret-access", RefreshToken: "secret-refresh", Email: "shown@example.com"}}
	kimi := func(t *testing.T, r srRunner) error {
		r.client = &http.Client{Transport: srRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			return srJSONResponse(request, http.StatusOK, `{"device_code":"d","user_code":"u","verification_uri":"https://kimi.example","expires_in":3600,"interval":1,
				"access_token":"secret-access","refresh_token":"secret-refresh","token_type":"Bearer"}`), nil
		})}
		return r.run(t.Context(), []string{"add", "kimi", "work"})
	}
	stored := func(t *testing.T, r srRunner) error { // the same without the second that a sign-in waits
		return proxy.PublishAccountDiskMutation(t.Context(), r.store.StoreDir(), func() (bool, error) {
			_, err := agentkimi.DefaultStore().SaveManagedCredential("work", agentkimi.CredentialInfo{AccessToken: "secret-access", RefreshToken: "secret-refresh", ExpiresAt: time.Now().Add(time.Hour)})
			return true, err
		})
	}
	type way struct {
		id  string
		add func(*testing.T, srRunner) error
		// remove is what somebody types who has read the name in a list.
		remove string
	}
	ways := []way{
		{"grok-subscription", func(t *testing.T, r srRunner) error { return r.grokSignIn(t.Context()) }, "remove grok-subscription"},
		{"grok-subscription", func(t *testing.T, r srRunner) error { return r.grokSignIn(t.Context()) }, "remove shown@example.com"},
		{"kimi-subscription:work", kimi, "kimi remove work"},
		{"kimi-subscription:work", stored, "remove kimi-subscription:work"},
	}
	var help bytes.Buffer
	if err := (srRunner{program: "sr", out: &help, errOut: &help}).run(t.Context(), []string{"add-key", "--help"}); err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{"add-key": "apikey", "add-key --provider open-router": "openrouter", "add-key --provider qwen-anthropic": "qwen-token", "add-key --provider acme-relay": "acme-relay", "add-key --provider groq --new": "groq"}
	for _, provider := range providers.All() {
		if keys["add-key --provider "+string(provider.Name)] = string(provider.Name); !strings.Contains(help.String(), string(provider.Name)) {
			t.Errorf("sr add-key --help does not name %s", provider.Name)
		}
	}
	for line, stored := range keys {
		ways = append(ways, way{stored + ":primary", func(t *testing.T, r srRunner) error { return r.run(t.Context(), strings.Fields(line)) }, "remove " + stored + ":primary"})
	}
	for _, way := range ways {
		t.Run(way.id+" "+way.remove, func(t *testing.T) {
			sandboxHostConfig(t)
			store := accounts.DefaultCodexStore()
			grok.account = baseaccount.Account{}
			saveCodexRecord(t, store, "me@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, testCodexAuth("me@example.com", "stored"))
			other, _, err := store.AddProviderAPIKey(accounts.ProviderQwenToken, "other", "sk-secret-other")
			if err != nil {
				t.Fatal(err)
			}
			if err := accounts.WriteActiveCodexAuth(testCodexAuth("me@example.com", "active")); err != nil {
				t.Fatal(err)
			}
			pool, err := os.ReadFile((accounts.StoredCodexAccount{Email: "me@example.com"}).SourcePath(store))
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			typed := "primary\nsecret-key\n"
			if strings.HasPrefix(way.id, "apikey:") {
				typed = "primary\nsk-secret-key\n"
			}
			r := srRunner{program: "sr", store: store, in: strings.NewReader(typed), out: &out, errOut: &out, grok: grok}
			before := generationOf(store)
			if err := way.add(t, r); err != nil {
				t.Fatal(err)
			}
			added := generationOf(store)
			if added == before {
				t.Error("the daemon does not hear that it came")
			}
			r.in = strings.NewReader(typed) // the same again, since the vendor refuses the old key
			if err := way.add(t, r); err != nil || generationOf(store) == added {
				t.Errorf("the daemon does not hear of its new key or login (%v)", err)
			}
			added = generationOf(store)
			consoles := agentqwen.ConsoleRootForStore(store)
			for _, id := range []string{way.id, other.Email} {
				if strings.HasPrefix(id, "qwen-token:") {
					if err := agentqwen.SaveConsoleCredentialIn(consoles, id, agentqwen.ConsoleCredential{AccessToken: "secret-console"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !strings.Contains(way.id, "subscription") {
				if err := r.run(t.Context(), []string{"list", "--ids"}); err != nil || !strings.Contains(out.String(), way.id) {
					t.Errorf("the list does not have it: %v\n%s", err, out.String())
				}
			}
			if err := r.run(t.Context(), strings.Fields(way.remove)); err != nil {
				t.Fatal(err)
			}
			if generationOf(store) == added {
				t.Error("the daemon does not hear that it went")
			}
			_, stored, _ := store.FindStored(way.id)
			_, kimi, _ := agentkimi.DefaultStore().ReadManagedCredential("work", time.Now())
			if stored || kimi || grok.account.ID != "" {
				t.Error("it is still there")
			}
			if _, err := agentqwen.ExportConsoleCredentialIn(consoles, way.id); err == nil {
				t.Error("its console login is still there")
			}
			if _, err := agentqwen.ExportConsoleCredentialIn(consoles, other.Email); err != nil {
				t.Errorf("another account lost its console login: %v", err)
			}
			if left, err := store.ListStored(); err != nil || len(left) != 2 {
				t.Errorf("the accounts beside it are now %+v (%v)", left, err)
			}
			if now, err := os.ReadFile((accounts.StoredCodexAccount{Email: "me@example.com"}).SourcePath(store)); err != nil || !bytes.Equal(now, pool) {
				t.Errorf("your own Codex login came into the pool: %v", err)
			}
			for _, secret := range []string{"secret-", "sk-"} {
				if text := strings.ReplaceAll(out.String(), "(sk-...)", ""); strings.Contains(text, secret) {
					t.Errorf("it printed a secret:\n%s", text)
				}
			}
		})
	}
}

// A command that is refused changes no account, and a removal that failed can be done again.
func TestARefusedCommandChangesNoAccount(t *testing.T) {
	for line, test := range map[string]struct{ typed, says string }{
		"add-key --provider openrouter": {"\n", "label is required"},
		"add-key --provider deepseek":   {"work\n\n", "API key is required"},
		"add-key":                       {"work\nnot-an-api-key\n", "sk-"},
		"add-key --provider not/a/one":  {"work\nsk-test\n", "openrouter"},
		"add-key --provider grok":       {"work\nxai-\x1btest\n", "no key has"},
		"add-key --provider gemini.":    {"work\nsk-test\n", "did you mean gemini"}, // copied out of a sentence on 2027-01-01, and saved for a provider of that name
		"import":                        {"", "no active Codex OAuth auth"},
		"add":                           {"", "sr add claude"}, // without a terminal nobody can say whose, and it is not guessed
		"add gemini":                    {"", "sr agy login"},
		"remove shown@example.com":      {"", "matches both"},
		"remove qwen-token:stuck":       {"", "removal can be retried"},
	} {
		t.Run(line, func(t *testing.T) {
			sandboxHostConfig(t)
			store := accounts.DefaultCodexStore()
			saveCodexRecord(t, store, "shown@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, testCodexAuth("shown@example.com", "stored"))
			stuck, _, err := store.AddProviderAPIKey(accounts.ProviderQwenToken, "stuck", "sk-sp-test")
			if err != nil {
				t.Fatal(err)
			}
			console := agentqwen.ConsoleConfigDirIn(agentqwen.ConsoleRootForStore(store), stuck.Email)
			putFile(t, console, "in the way of the folder of its console login")
			grok := &fakeGrokStore{account: baseaccount.Account{ID: "grok-subscription", Provider: baseaccount.ProviderGrok, AuthMode: baseaccount.AuthModeOAuth, Email: "shown@example.com"}}
			runner := srRunner{program: "sr", store: store, in: strings.NewReader(test.typed), out: io.Discard, errOut: io.Discard, grok: grok}
			before := snapshotTree(t, store.Dir)
			if err := runner.run(t.Context(), strings.Fields(line)); err == nil || !strings.Contains(err.Error(), test.says) {
				t.Errorf("it says %v, want %q", err, test.says)
			}
			if after := snapshotTree(t, store.Dir); !maps.Equal(before, after) || grok.removed {
				t.Errorf("the accounts changed (Grok's removed: %t)", grok.removed)
			}
			if err := os.Remove(console); err != nil {
				t.Fatal(err)
			}
			if err := runner.run(t.Context(), []string{"remove", stuck.Email}); err != nil {
				t.Errorf("with the way free the removal fails too: %v", err)
			}
		})
	}
}

// Each name that sr list prints selects its account for sr switch, sr trace and sr remove, or the list says that it takes --ids: two
// workspaces of one address have names of their own. sr remove knew those and the others did not (2026-12-29). The stable keys are
// shown to nobody who did not ask.
func TestTheListNamesEachAccountSoThatItCanBeChosen(t *testing.T) {
	sandboxHostConfig(t)
	store := accounts.DefaultCodexStore()
	for key, login := range map[string][2]string{
		"codex-owner-1": {"owner@example.com", "one"}, "codex-owner-2": {"owner@example.com", "two"},
		"codex-owner-3": {"same@example.com", ""}, "codex-owner-4": {"same@example.com", ""},
		"codex-owner-5": {"alone@example.com", "workspace-five"}, "codex-owner-8": {"not-alone@example.com", "workspace-eight"},
		"codex-owner-6": {"twin@example.com", "workspace-six"}, "codex-owner-7": {"twin@example.com", "workspace-seven"}, // that begin alike
	} {
		saveCodexRecord(t, store, key, accounts.CodexOAuthOriginIsolatedServerLogin, testCodexAuth(login[0], login[1]))
	}
	serveLocalDaemonUsage(t, nil, true, nil)
	sr := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, grok: &fakeGrokStore{}}.run(t.Context(), args)
		return out.String(), err
	}
	text, err := sr("list")
	if err != nil || strings.Contains(text, "codex-owner") || !strings.Contains(text, "sr list --ids") {
		t.Errorf("the list shows keys, or does not say how to see them (%v):\n%s", err, text)
	}
	if withIDs, err := sr("list", "--ids"); err != nil || strings.Count(withIDs, "[codex-owner-") != 8 {
		t.Errorf("with --ids (%v):\n%s", err, withIDs)
	}
	for _, name := range []string{"same@example.com", "owner@example.com", "twin@example.com [workspace workspac]"} {
		for _, verb := range []string{"switch", "trace", "remove"} {
			if said, err := sr(verb, name); err == nil || !strings.Contains(err.Error(), "multiple accounts match") && !strings.Contains(err.Error(), "more than one account") {
				t.Errorf("sr %s %q, a name that two have: %v\n%s", verb, name, err, said)
			}
		}
	}
	for name, want := range map[string][2]string{
		"owner@example.com (workspace one)": {"codex-owner-1", "one"}, "owner@example.com (workspace two)": {"codex-owner-2", "two"},
		"twin@example.com (workspace workspace-six)": {"codex-owner-6", "workspace-six"}, "twin@example.com (workspace workspace-seven)": {"codex-owner-7", "workspace-seven"},
		"alone@example.com": {"codex-owner-5", "workspace-five"}, "not-alone@example.com [workspace workspac]": {"codex-owner-8", "workspace-eight"},
	} {
		if !strings.Contains(text, "  "+name) {
			t.Errorf("the list has no %q:\n%s", name, text)
		}
		if said, err := sr("switch", name); err != nil || !bytes.Contains(codexFile(t), []byte(`"refresh-`+want[1]+`"`)) {
			t.Errorf("sr switch %q leaves another login in ~/.codex (%v)\n%s", name, err, said)
		}
		if said, err := sr("trace", name); err != nil || !strings.Contains(said, want[0]+".json") { // the switch left a line there
			t.Errorf("sr trace %q (%v):\n%s", name, err, said)
		}
		said, err := sr("remove", name)
		if _, still, _ := store.FindStoredKey(want[0]); err != nil || still {
			t.Errorf("sr remove %q left it there: %t (%v)\n%s", name, still, err, said)
		}
	}
	if left, err := store.ListStored(); err != nil || len(left) != 2 {
		t.Errorf("%d are left, want the two that have one name (%v)", len(left), err)
	}
}

// sr kimi list shows the logins that serve beside one whose file is torn, and says of the login of Kimi's own program that the pool
// does not use it.
func TestTheListOfKimiLogins(t *testing.T) {
	home := sandboxHostConfig(t)
	t.Setenv("KIMI_CODE_HOME", filepath.Join(home, "kimi-home"))
	if _, err := agentkimi.DefaultStore().SaveManagedCredential("healthy", agentkimi.CredentialInfo{AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(home, "state", "kimi", base64.RawURLEncoding.EncodeToString([]byte("broken"))+".json"), "not-json")
	putFile(t, filepath.Join(home, "kimi-home", "credentials", "kimi-code.json"), `{"access_token":"cli-access","refresh_token":"cli-refresh","expires_at":4102444800}`)
	var out bytes.Buffer
	if err := (srRunner{program: "sr", store: accounts.DefaultCodexStore(), out: &out, errOut: &out}).run(t.Context(), []string{"kimi", "list"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"kimi-subscription:healthy (managed", "kimi-code (Kimi CLI; not routed", "Warning: some Kimi credentials are unavailable"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q:\n%s", want, out.String())
		}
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

// A key for a box lands there, under the provider that was named and no other, or the box would show it to OpenAI. The box is the real one.
func TestAKeyForABoxLandsThereUnderItsProvider(t *testing.T) {
	sandboxHostConfig(t)
	there := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "codex", "accounts")}
	ref, err := proxy.OpenAccountRef(there, agentclaude.Store{Dir: filepath.Join(t.TempDir(), "claude")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	box := httptest.NewServer((proxy.Server{AccountRef: ref, AdminToken: "admin-secret"}).Handler())
	defer box.Close()
	boxesHere(t, config.Box{Name: "home", Address: box.URL, AdminToken: "admin-secret"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	for line, want := range map[string]accounts.StoredCodexAccount{
		"add-key":                       {Email: "apikey:work", Provider: accounts.ProviderCodex},
		"add-key --provider openrouter": {Email: "openrouter:work", Provider: accounts.ProviderOpenRouter},
	} {
		runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader("work\nsk-or-v1-test\n"), out: io.Discard, errOut: io.Discard, client: box.Client()}
		if err := runner.run(t.Context(), strings.Fields(line)); err != nil {
			t.Fatalf("sr %s: %v", line, err)
		}
		if has, ok, err := there.FindStoredKey(want.Email); err != nil || !ok || has.ProviderOrDefault() != want.Provider || has.Auth.OpenAIAPIKey != "sk-or-v1-test" {
			t.Errorf("after sr %s the box has %s of %q: %t (%v)", line, want.Email, has.ProviderOrDefault(), ok, err)
		}
	}
	if here, err := accounts.DefaultCodexStore().ListStored(); err != nil || len(here) > 0 {
		t.Errorf("this machine kept %d (%v)", len(here), err)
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

// Two teams of one server keep their sign-ins at Alibaba apart on this machine, in folders whose names tell nobody their keys.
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

// A command that needs the daemon starts it when it does not run.
func TestACommandStartsADaemonThatDoesNotRun(t *testing.T) {
	var runs atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !runs.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL)
	runner := srRunner{store: accounts.CodexStore{Dir: t.TempDir()}, errOut: io.Discard, client: server.Client()}
	daemon, err := runner.readyLocalDaemon(t.Context(), func() error { runs.Store(true); return nil })
	if err != nil || !runs.Load() || !sameEndpoint(daemon.URL, server.URL) {
		t.Fatalf("started %t, and the command goes to %q (%v)", runs.Load(), daemon.URL, err)
	}
}

// A sign-in at Alibaba's console leaves the new login, under the name that the account had there, and not the key that turns go with,
// which the page needed for a moment. The hint for a login that has ended gives no name, so the name is kept. A login that cannot be
// put where it belongs is not thrown away: somebody did it by hand in a browser.
func TestASignInAtAlibabasConsole(t *testing.T) {
	sandboxHostConfig(t)
	store, root, id := accounts.DefaultCodexStore(), agentqwen.DefaultConsoleRoot(), "qwen-token:work"
	if _, _, err := store.AddProviderAPIKey(accounts.ProviderQwenToken, "work", "model-secret"); err != nil {
		t.Fatal(err)
	}
	command := &qwenLoginCommandRunner{}
	runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, cmd: command}
	signedIn := func(root string) {
		t.Helper()
		body, _ := os.ReadFile(agentqwen.ConsoleConfigPathIn(root, id))
		if credential, err := agentqwen.ExportConsoleCredentialIn(root, id); err != nil || credential.AccessToken != "console-secret" || credential.Account != "person@example.com" || strings.Contains(string(body), "model-secret") {
			t.Errorf("signed in as %q, %v:\n%s", credential.Account, err, body)
		}
	}
	for _, line := range []string{"qwen login " + id + " --console-account person@example.com", "qwen login " + id} {
		if err := runner.run(t.Context(), strings.Fields(line)); err != nil {
			t.Fatalf("sr %s: %v", line, err)
		}
		signedIn(root)
		if err := agentqwen.SaveConsoleCredentialIn(root, id, agentqwen.ConsoleCredential{AccessToken: "ended", Account: "person@example.com"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	putFile(t, root, "in the way")
	err := runner.run(t.Context(), strings.Fields("qwen login --console-account person@example.com "+id))
	stage := filepath.Dir(command.configDir)
	t.Cleanup(func() { _ = os.RemoveAll(stage) })
	if err == nil || !strings.Contains(err.Error(), stage) {
		t.Errorf("it does not say where the login is: %v", err)
	}
	signedIn(stage)
}

// For an account on a box somebody signs in here, with the key of that account and no other, and the box gets the login.
func TestASignInAtAlibabasConsoleForABox(t *testing.T) {
	sandboxHostConfig(t)
	const id, key = "qwen-token:work", "sk-sp-remote-test"
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		row := proxy.AccountStatus{ID: id, Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey}
		switch req.URL.Path {
		case "/_subrouter/accounts":
			_ = json.NewEncoder(w).Encode([]proxy.AccountStatus{row})
		case "/_subrouter/usage-status":
			_ = json.NewEncoder(w).Encode([]proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{ID: "qwen-token:other"}, KeyFingerprint: "key:1111111111"}, {AccountStatus: row, KeyFingerprint: accounts.APIKeyFingerprint(key)}})
		case "/_subrouter/qwen-console":
			var sent struct {
				AccountID  string                      `json:"account_id"`
				Credential agentqwen.ConsoleCredential `json:"credential"`
			}
			_ = json.NewDecoder(req.Body).Decode(&sent)
			got = append(got, sent.AccountID+" "+sent.Credential.AccessToken+" "+req.Header.Get("Authorization"))
		}
	}))
	defer server.Close()
	boxesHere(t, config.Box{Name: "test", Address: server.URL, AdminToken: "admin-secret"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "test")
	for _, test := range []struct {
		name, typed string
		want        int
	}{{"work", "sk-sp-of-another\n", 0}, {"work", key + "\n", 1}, {id, key + "\n", 1}} {
		typed, want := test.typed, test.want
		got = nil
		command := &qwenLoginCommandRunner{}
		runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(typed), out: io.Discard, errOut: io.Discard, client: server.Client(), cmd: command}
		err := runner.run(t.Context(), []string{"qwen", "login", test.name})
		if len(got) != want || (err == nil) != (want == 1) || (command.name != "") != (want == 1) {
			t.Errorf("with the key %q the box got %q (%v)", typed, got, err)
		}
		if want == 1 && got[0] != id+" console-secret Bearer admin-secret" {
			t.Errorf("the box got %q", got)
		}
	}
}

// sr trace is what somebody shows who asks for help with a login: it says what became of the login, and no token.
func TestTheTraceOfALoginShowsNoToken(t *testing.T) {
	sandboxHostConfig(t)
	store := accounts.DefaultCodexStore()
	auth := testCodexAuth("a@example.com", "acct_123")
	auth.Tokens.IDToken = "torn" // so nothing but the name in the pool says whose it is
	if err := store.SaveStored(accounts.StoredCodexAccount{Email: "a@example.com", AddedAt: "2026-04-28T00:00:00Z", Auth: auth, Breadcrumbs: []accounts.CodexAuthBreadcrumb{
		{At: "2026-05-19T08:00:00Z", Event: "refresh_terminal_failure", Reason: "proxy.score-accounts", Host: "box", PID: 123, RefreshFP: "refreshfp", OldRefreshFP: "oldrefreshfp", ProviderCode: "refresh_token_reused"},
	}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := (srRunner{program: "sr", store: store, out: &out, errOut: &out}).run(t.Context(), []string{"trace", "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a@example.com", "refresh_terminal_failure", "proxy.score-accounts", "box", "123", "refreshfp", "oldrefreshfp", "refresh_token_reused"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), auth.Tokens.RefreshToken) || strings.Contains(out.String(), auth.Tokens.AccessToken) {
		t.Errorf("a token:\n%s", out.String())
	}
}

// Whose login ~/.codex has after sr, sr pick and sr switch. Bare sr only shows (the owner, 2026-12-31: "I don't like it forcing me onto the
// 'switch to this account'"). To look changes nothing: a switch takes the account out of the pool, so
// it needs a word for it, typed or chosen. None goes to an account that is spent, nor to one whose address has the digits of a number
// that is not in the list. OpenCode and pi are here too, and get no login: a refresh token works once, and the first of three that
// renewed it signed the others out. A key they get, unless they have a login of their own.
func TestWhoseLoginASwitchLeavesInCodex(t *testing.T) {
	const alice, bob, key = "alice@example.com", "user12@example.com", "apikey:paid"
	spent := func(active bool) proxy.AccountUsageStatus {
		return proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}, Active: active, Windows: claudeWindows(0, 100)}
	}
	fresh := spent(false)
	fresh.Windows = claudeWindows(0, 1)
	const recommends = "exhausted; recommended"
	half := codexRow("half@example.com", false, 50, 50) // which stands above bob in the table: its week ends later
	half.Windows[1].ResetAfterSeconds++
	page := func(rows ...proxy.AccountUsageStatus) []proxy.AccountUsageStatus { return rows }
	for name, test := range map[string]struct {
		line, typed string
		page        []proxy.AccountUsageStatus
		own, then   string
		says, never string // in what is printed, or in the error
	}{
		"pick takes the one that the daemon recommends": {"pick", "", page(codexRow(alice, true, 0, 80), codexRow(bob, false, 0, 1)), alice, bob, bob, alice},
		"pick stays on it":                               {"pick", "", page(codexRow(bob, true, 20, 20)), bob, bob, "Already", ""},
		"pick finds none with anything left":             {"pick", "", page(codexRow(bob, true, 100, 100)), bob, bob, "no recommended account has quota", ""},
		"bare sr asks nothing, whatever is typed":        {"", "2\n", page(codexRow(alice, true, 0, 20), codexRow(bob, false, 0, 5)), alice, alice, bob, "Switch"},
		"to look at a spent login":                       {"switch", "", page(codexRow(alice, true, 100, 100), half, codexRow(bob, false, 1, 1)), alice, alice, recommends + ": " + bob, "Switched to"},
		"a name is the answer to the question":           {"switch", bob + "\n", page(codexRow(alice, true, 100, 100), codexRow(bob, false, 1, 1)), alice, bob, "Switched to " + bob, ""},
		"the active login of another vendor is spent":    {"switch", "", page(spent(true), codexRow(bob, false, 0, 1)), alice, alice, "Switch to", recommends},
		"a key and another vendor are left":              {"switch", "", page(fresh, codexRow(alice, true, 0, 100), proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: key, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey}}), alice, alice, "Switch to", recommends},
		"one login here, with its week out":              {"switch", "", page(codexRow(alice, true, 0, 100)), alice, alice, "week out", "Switch to (#)"},
		"one login here, with its 5h out":                {"switch", "", page(codexRow(alice, true, 100, 55)), alice, alice, "5h out, back ", "Switch to (#)"},
		"by name to one with its week out":               {"switch " + bob, "", page(codexRow(alice, true, 0, 0), codexRow(bob, false, 0, 100)), alice, alice, "account is cooked", ""},
		"by number to one with its week out":             {"switch", "2\n", page(codexRow(alice, true, 0, 0), codexRow(bob, false, 0, 100)), alice, alice, "account is cooked", ""},
		"by number to one with its 5h out":               {"switch", "2\n", page(codexRow(alice, true, 0, 0), codexRow(bob, false, 100, 20)), alice, alice, "temporarily cooked", ""},
		"a number that is not in the list, but in names": {"switch", "12\n", page(codexRow(alice, true, 0, 20), codexRow(bob, false, 0, 20)), alice, alice, "out of range", ""},
		"nought":                {"switch", "0\n", page(codexRow(alice, true, 0, 20), codexRow(bob, false, 0, 5)), alice, alice, "out of range", recommends},
		"a key":                 {"switch paid", "", nil, alice, key, "Switched to", ""},
		"by a part of its name": {"switch user1", "", page(codexRow(bob, false, 0, 1)), alice, bob, "Switched to", ""},
		"from a key":            {"switch " + bob, "", page(codexRow(bob, false, 0, 1)), key, bob, "Switched to", ""},
		"one more":              {"switch", "3\n", page(codexRow(alice, true, 0, 20), codexRow(bob, false, 0, 20)), alice, alice, "out of range", ""},
	} {
		t.Run(name, func(t *testing.T) {
			home := sandboxHostConfig(t)
			t.Setenv("XDG_DATA_HOME", "")
			t.Setenv("PI_CODING_AGENT_DIR", "")
			openCode, pi := filepath.Join(home, ".local/share/opencode/auth.json"), filepath.Join(home, ".pi/agent/auth.json")
			putFile(t, openCode, `{"anthropic":{"key":"theirs"}}`)
			putFile(t, pi, `{"openai":{"type":"oauth","refresh":"theirs"}}`)
			others := []string{readFile(t, openCode), readFile(t, pi)}
			store := accounts.DefaultCodexStore()
			for _, email := range []string{alice, bob} {
				saveCodexRecord(t, store, email, accounts.CodexOAuthOriginIsolatedServerLogin, testCodexAuth(email, "pool-"+email))
			}
			saveCodexRecord(t, store, key, "", accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-test", Tokens: &accounts.CodexTokens{}})
			if writeActiveCodex(t, testCodexAuth(test.own, "own-"+test.own)); test.own == key {
				writeActiveCodex(t, accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-own"})
			}
			own, pool := codexFile(t), snapshotTree(t, store.Dir)
			serveLocalDaemonUsage(t, test.page, true, nil)
			var out bytes.Buffer
			err := srRunner{program: "sr", store: store, in: strings.NewReader(test.typed), out: &out, errOut: &out}.run(t.Context(), strings.Fields(test.line))
			said := fmt.Sprint(out.String(), err)
			// The owner, 2026-12-27, with six more Codex accounts on a box: "All of your OAuth accounts are unavailable" was said of the one login here.
			if !strings.Contains(said, test.says) || test.never != "" && strings.Contains(said, test.never) || strings.Contains(said, "All of your") {
				t.Errorf("it says, and should say %q and not %q:\n%s", test.says, test.never, said)
			}
			active, _, _ := accounts.ReadActiveCodexAuth()
			switch now := codexFile(t); {
			case test.then == test.own:
				if !bytes.Equal(own, now) || !maps.Equal(pool, snapshotTree(t, store.Dir)) {
					t.Errorf("your own login or the pool changed:\n%s", said)
				}
			case test.then == key:
				if active.AuthMode != "apikey" || active.OpenAIAPIKey != "sk-test" || bytes.Contains(now, []byte("tokens")) {
					t.Errorf("Codex takes no key from\n%s", now)
				}
			case active.Tokens == nil || active.Tokens.RefreshToken != "refresh-pool-"+test.then:
				t.Errorf("~/.codex has\n%s", now)
			default: // for good: once ~/.codex has another, the pool does not take back a login that Codex may have renewed
				if record, _, err := store.FindStored(test.then); err != nil || record.OAuthCredentialOrigin != accounts.CodexOAuthOriginInteractiveImport {
					t.Errorf("the pool still calls it a login of its own: %q (%v)", record.OAuthCredentialOrigin, err)
				}
			}
			var has struct{ OpenAI, Anthropic struct{ Type, Key string } }
			if body := readFile(t, openCode); test.then != key && body != others[0] || test.then == key &&
				(json.Unmarshal([]byte(body), &has) != nil || has.OpenAI.Type != "api" || has.OpenAI.Key != "sk-test" || has.Anthropic.Key != "theirs") {
				t.Errorf("OpenCode has %s", body)
			}
			if body := readFile(t, pi); body != others[1] {
				t.Errorf("pi, which has a login of its own, has %s", body)
			}
		})
	}
}

// A switch to a login whose access token has run out renews it first. Its old refresh token is then spent, so the pool and ~/.codex
// have the new one, or, if something fails after that, the pool alone.
func TestASwitchWritesNoSpentLogin(t *testing.T) {
	for _, fails := range []error{nil, errors.New("the end of the change failed")} {
		sandboxHostConfig(t)
		store := accounts.DefaultCodexStore()
		saveCodexRecord(t, store, "target@example.test", "", testCodexAuthExpiring("target@example.test", "acct_target", -time.Hour))
		writeActiveCodex(t, testCodexAuth("active@example.test", "acct_active"))
		own, renewed := codexFile(t), testCodexAuth("target@example.test", "acct_target").Tokens
		renewed.RefreshToken = "renewed"
		client := &http.Client{Transport: srRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/oauth/token" {
				return usageResponse(1), nil
			}
			body, _ := json.Marshal(renewed)
			return srJSONResponse(request, http.StatusOK, string(body)), nil
		})}
		serveLocalDaemonUsage(t, []proxy.AccountUsageStatus{codexRow("target@example.test", false, 0, 1)}, true, nil)
		runner := srRunner{store: store, client: client, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard,
			withCodexRefreshPublication: func(ctx context.Context, dir string, mutate func(func() error) error) error {
				return errors.Join(proxy.WithAccountDiskMutationPublication(ctx, dir, mutate), fails)
			}}
		if err := runner.switchAccount(t.Context(), "target@example.test", srSwitchOptions{}); !errors.Is(err, fails) {
			t.Fatalf("the switch ends with %v, want %v", err, fails)
		}
		if stored, _, err := store.FindStored("target@example.test"); err != nil || stored.Auth.Tokens.RefreshToken != "renewed" {
			t.Errorf("the pool lost the new login (%v)", err)
		}
		if now := codexFile(t); fails == nil && !bytes.Contains(now, []byte(`"renewed"`)) || fails != nil && !bytes.Equal(own, now) {
			t.Errorf("after %v ~/.codex has\n%s", fails, now)
		}
	}
}

// To look at an empty pool never takes your own Codex login into it. sr import does that, for whoever says so.
func TestNoViewImportsYourOwnCodexLogin(t *testing.T) {
	for _, line := range []string{"status", "alice@example.com", "", "pick", "switch"} {
		sandboxHostConfig(t)
		writeActiveCodex(t, testCodexAuth("alice@example.com", "acct_personal"))
		serveLocalDaemonUsage(t, nil, true, nil)
		store := accounts.DefaultCodexStore()
		var out bytes.Buffer
		runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out, grok: &fakeGrokStore{},
			client: &http.Client{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) { return usageResponse(1), nil })}}
		_ = runner.run(t.Context(), strings.Fields(line)) // some refuse an empty pool
		if stored, err := store.ListStored(); err != nil || len(stored) != 0 {
			t.Errorf("sr %s took it into the pool (%v)", line, err)
		}
		if strings.Contains(out.String(), "Switch to") {
			t.Errorf("sr %s asks which account of none:\n%s", line, out.String())
		}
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

// Each heading lists the account whose week ends last at the top, and those that do not work at the bottom. Which one is recommended has
// nothing to do with that: here it is the last of its heading.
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

// usageResponse is OpenAI's page of an account whose five hours are used so far, and whose week is not begun.
func usageResponse(usedPercent float64) *http.Response {
	body := fmt.Sprintf(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":%v,"limit_window_seconds":18000,"reset_after_seconds":10800},
		"secondary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":518400}}}`, usedPercent)
	return srJSONResponse(nil, http.StatusOK, body)
}

// Each login that does not work is named with the command that repairs it, on the machine that has it. The words of the failure come
// from the daemon. A year-long token and a login are two things: on 2026-09-27 a hint of "sr claude add" made people mint setup tokens
// for accounts that sign in.
func TestADeadLoginNamesTheCommandThatRepairsIt(t *testing.T) {
	const ended, tokenEnded = "Claude OAuth refresh failed: 400 Bad Request: invalid_grant", `Claude profile "year" has no usable credential: setup token expired 2026-09-01`
	of := func(provider accounts.Provider, id, email, fault string) proxy.AccountUsageStatus {
		return proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: id, Email: email, Provider: provider, AuthMode: accounts.AuthModeOAuth, Error: fault}}
	}
	here := func(status proxy.AccountUsageStatus) []srUsageRow {
		return localRowsFromDaemonUsage([]proxy.AccountUsageStatus{status})
	}
	onBox := func(status proxy.AccountUsageStatus) []srUsageRow {
		return usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{status}, "box")
	}
	revoked := of(accounts.ProviderClaude, "chip-6", "chip-6@corp.example", "")
	revoked.RevokedSince, revoked.RevokedKind = time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC), "revoked"
	refused := of(accounts.ProviderCodex, "codex-owner-1a", "", "")
	refused.Label, refused.LoginUnusable = "tin@example.com", "the provider answered 401 Unauthorized to a turn"
	for name, test := range map[string]struct {
		rows  []srUsageRow
		wants string
	}{
		"Codex":          {here(of(accounts.ProviderCodex, "me@example.com", "", "usage fetch failed: 401 Unauthorized")), "me@example.com [codex]: usage fetch failed: 401 Unauthorized (re-add with: sr codex add me@example.com)"},
		"Codex on a box": {onBox(refused), "(re-add with: SUBROUTER_CODEX_SERVER=box sr codex add tin@example.com)"},
		"a Claude login": {here(of(accounts.ProviderClaude, "alpha", "", ended)), "(re-auth with: sr claude addr alpha)"},
		"by its name and not its address, which would sign in a new one beside it": {onBox(of(accounts.ProviderClaude, "chip-5", "user@corp.example", ended)), "user@corp.example [claude]: " + ended + " (re-auth with: sr claude addr chip-5)"},
		"a Claude login that Anthropic revoked":                                    {here(revoked), "chip-6 [claude]: revoked since 10-09 01:00Z (re-auth with: sr claude addr chip-6)"},
		"a setup token":                                                            {here(of(accounts.ProviderClaude, "year", "", tokenEnded)), "(re-add with: sr claude add year)"},
		"a setup token on a box":                                                   {onBox(of(accounts.ProviderClaude, "year", "old@corp.example", tokenEnded)), "(re-add with: sr claude add year && sr claude push year box)"},
		"Claude in hosted storage":                                                 {usageRowsFromHostedStatuses([]proxy.AccountUsageStatus{of(accounts.ProviderClaude, "team", "", ended)}), "(re-add with: sr add claude)"},
		"Kimi":                                                                     {here(of(accounts.ProviderKimi, "kimi-subscription:work", "", "401 Unauthorized")), "(re-add with: sr add kimi work)"},
		"Grok":                                                                     {here(of(accounts.ProviderGrok, "grok-subscription", "", "401 Unauthorized")), "(re-add with: sr add grok)"},
		"a line that broke":                                                        {here(of(accounts.ProviderCodex, "me@example.com", "", "usage fetch failed: connection refused")), "me@example.com [codex]: usage fetch failed: connection refused\n"},
	} {
		t.Setenv("COLUMNS", "200")
		var out bytes.Buffer
		displayUsageRows(&out, "sr", test.rows, false)
		if !strings.Contains(out.String(), test.wants) {
			t.Errorf("%s: no %q in\n%s", name, test.wants, out.String())
		}
	}
}

// What the tables of the other vendors show, each under one heading: a meter only when the vendor told of it, one that is spent since its
// roll as old, and each account by a name that no other has. Of a vendor that serve was told of, sr knows the name alone.
func TestTheTablesOfTheOtherVendors(t *testing.T) {
	five := accounts.UsageWindow{Name: "5h", UsedPercent: 25, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600}
	week := accounts.UsageWindow{Name: "weekly", UsedPercent: 40, LimitWindowSeconds: 7 * 86400, ResetAfterSeconds: 2 * 86400}
	key := func(provider accounts.Provider, id string, more ...accounts.UsageWindow) srUsageRow {
		return srUsageRow{email: id, provider: provider, authMode: accounts.AuthModeAPIKey, windows: more, quotaUsageKnown: len(more) > 0, headroom: leastLeft(more), sessionsKnown: true}
	}
	with := func(row srUsageRow, change func(*srUsageRow)) srUsageRow { change(&row); return row }
	plan := func(id, name, login string, sessions int, more ...accounts.UsageWindow) srUsageRow {
		return with(key(accounts.ProviderQwenToken, id, more...), func(r *srUsageRow) {
			r.planType, r.accountIdentity, r.assignedSessions, r.providerHealth, r.quotaStatus = name, login, sessions, "auth ok", "live"
		})
	}
	perToken := func(id string, sessions int) srUsageRow {
		return with(key(accounts.ProviderDeepSeek, id), func(r *srUsageRow) {
			r.planType, r.assignedSessions, r.providerHealth = "credits, per token", sessions, "auth ok"
		})
	}
	kimi := with(key(accounts.ProviderKimi, "kimi:plan", five, week), func(r *srUsageRow) { r.authMode = accounts.AuthModeOAuth })
	old := accounts.UsageWindow{Name: "7d", UsedPercent: 100, ResetAt: time.Now().Add(-time.Minute)}
	for name, test := range map[string]struct {
		rows         []srUsageRow
		shows, never []string
	}{
		"a plan of Kimi":                 {[]srUsageRow{kimi}, []string{"75%/1h", "60%/2d"}, nil},
		"a key of Kimi":                  {[]srUsageRow{key(accounts.ProviderKimi, "kimi:one", five, week)}, []string{"75%/1h", "60%/2d"}, nil},
		"a plan between two keys":        {[]srUsageRow{key(accounts.ProviderKimi, "kimi:one", five, week), kimi, key(accounts.ProviderKimi, "kimi:two", five, week)}, []string{"Kimi API-key accounts", "Kimi subscription accounts"}, nil},
		"a key of Kimi without a quota":  {[]srUsageRow{key(accounts.ProviderKimi, "kimi:one")}, nil, []string{"5h", "Weekly"}},
		"keys that are paid by use":      {[]srUsageRow{perToken("deepseek:primary", 2), key("acme-relay", "acme-relay:one"), perToken("deepseek:reserve", 0)}, []string{"Acme-relay accounts", "Deepseek accounts", "credits", "active", "rec", "quota not exposed"}, []string{"Quota", "5h", "7d", "Sessions"}},
		"two plans of Qwen":              {[]srUsageRow{plan("qwen-token:a", "Lite", "first@example.com", 2, week), plan("qwen-token:b", "Pro", "second@example.com", 0, five, week)}, []string{"Lite", "Pro", "active", "rec", "60% left", "60%/2d", "75%/1h", "first@example.com", "second@example.com"}, []string{"qwen-token:", "unknown", "(a)"}},
		"two plans of one login at Qwen": {[]srUsageRow{plan("qwen-token:large", "", "same@example.com", 0), plan("qwen-token:small", "", "same@example.com", 0)}, []string{"same@example.com (large)", "same@example.com (small)"}, nil},
		"a week that has rolled":         {[]srUsageRow{plan("qwen-token:a", "Lite", "first@example.com", 0, old)}, []string{"0%/stale"}, []string{"5h"}},
	} {
		t.Setenv("COLUMNS", "160")
		var out bytes.Buffer
		rankUsageRows(test.rows)
		displayUsageRows(&out, "sr", test.rows, false)
		for _, shows := range test.shows {
			if n := strings.Count(out.String(), shows); n == 0 || strings.HasSuffix(shows, " accounts") && n != 1 {
				t.Errorf("%s: %q is there %d times in\n%s", name, shows, n, out.String())
			}
		}
		if slices.ContainsFunc(test.never, func(s string) bool { return strings.Contains(out.String(), s) }) {
			t.Errorf("%s: one of %q is in\n%s", name, test.never, out.String())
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
		"a key with chats on it":               {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true}, AssignedSessions: 2, SessionsKnown: true}, "active, rec", "quota not exposed", true},
		"a key with none":                      {proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, AuthChecked: true, AuthValid: true}, SessionsKnown: true}, "rec", "quota not exposed", true},
	} {
		test.status.ID = "one"
		row := usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{test.status})[0]
		if state, use := usageGridState(row), compactPickReason(row); state != test.state || use != test.use || row.gtoRecommended != test.recommended {
			t.Errorf("%s: %q, %q, recommended %t, want %q, %q, %t", name, state, use, row.gtoRecommended, test.state, test.use, test.recommended)
		}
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

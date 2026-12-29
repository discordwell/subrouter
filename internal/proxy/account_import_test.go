package proxy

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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
)

// A login of Codex that is sent to a box is renewed there, so that nobody else can spend it, lies there for its owner alone, and serves at
// once. No answer has a token in it. Two workspaces of one address are two accounts, and the second sending of one renews it.
func TestAccountImportRenewsALoginOfCodex(t *testing.T) {
	const ann = "ann@example.com"
	store := accounts.CodexStore{Dir: t.TempDir()}
	ref := NewAccountRef(store, nil, &http.Client{Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		var asked map[string]string
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
			t.Error(err)
		}
		body, _ := json.Marshal(proxyStoredOAuthAccount(ann, "after-"+asked["refresh_token"], time.Now().Add(time.Hour)).Auth.Tokens)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
	})})
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	handler := Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	for _, workspace := range []string{"personal", "team", "team"} {
		account := proxyStoredOAuthAccount(ann, workspace, time.Now().Add(time.Hour))
		account.Auth.Tokens.AccountID = workspace
		body, _ := json.Marshal(accountImportRequest{Provider: accounts.ProviderCodex, Codex: &account})
		if got := serveProtectedAccountImport(handler, body); got.Code != http.StatusOK || strings.Contains(got.Body.String(), "-refresh") || strings.Contains(got.Body.String(), account.Auth.Tokens.AccessToken) {
			t.Fatalf("%s = %d %s", workspace, got.Code, got.Body)
		}
	}
	if all := ref.All(); len(all) != 2 || all[0].ID == all[1].ID || all[0].AccountID == all[1].AccountID || all[0].Email != ann || all[1].Email != ann {
		t.Errorf("served are %+v, want the two workspaces of ann", all)
	}
	stored, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range stored {
		file, err := os.Stat(account.SourcePath(store))
		if err != nil || file.Mode().Perm() != 0o600 || account.OAuthCredentialOrigin != accounts.CodexOAuthOriginServerAttested || !strings.HasPrefix(account.Auth.Tokens.RefreshToken, "after-") {
			t.Errorf("stored is %+v, %v", account, err)
		}
	}
}

// Every provider that takes a key takes one that is sent.
func TestAccountImportSupportsEveryAPIKeyProvider(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir()}
	ref := NewAccountRef(store, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	handler, names := Server{AccountRef: ref, AdminToken: "secret"}.Handler(), append([]string{"codex", "claude"}, keyedProviderNames()...)
	for _, name := range names {
		email := name + ":" + name // two doors of one provider are one account under one name
		if name == "codex" {
			email = "apikey:work"
		}
		got := serveProtectedAccountImport(handler, fmt.Appendf(nil, `{"provider":%q,"codex":{"email":%q,"auth":{"auth_mode":"apikey","OPENAI_API_KEY":"sk-%s"}}}`, name, email, name))
		if got.Code != http.StatusOK || strings.Contains(got.Body.String(), "sk-"+name) || !slices.ContainsFunc(ref.All(), func(a accounts.Account) bool { return a.AuthMode == accounts.AuthModeAPIKey && a.Token == "sk-"+name }) {
			t.Errorf("a key of %s = %d %s", name, got.Code, got.Body)
		}
	}
}

// An account that is sent under another name of its provider is stored under the provider's own, a declared one's and that of the
// two protocols that share one Qwen plan.
func TestAccountImportCanonicalizesDeclaredProviderAlias(t *testing.T) {
	declaresNothing(t)
	if err := providers.Declare([]providers.Declared{{
		Name: "acme-relay", Also: []string{"acme"}, Address: "https://relay.example/v1",
	}}); err != nil {
		t.Fatal(err)
	}
	for alias, own := range map[string]accounts.Provider{"acme": "acme-relay", string(accounts.ProviderQwenAnthropic): accounts.ProviderQwenToken} {
		handler, codexStore, _ := importServer(t)
		payload := `{"provider":"` + alias + `","codex":{"email":"` + alias + `:work","auth":{"auth_mode":"apikey","OPENAI_API_KEY":"test-provider-key"}}}`
		if resp := serveProtectedAccountImport(handler, []byte(payload)); resp.Code != http.StatusOK {
			t.Fatalf("%s: status = %d body = %s", alias, resp.Code, resp.Body.String())
		}
		if stored, err := codexStore.ListStored(); err != nil || len(stored) != 1 || stored[0].Provider != own || stored[0].Email != string(own)+":work" {
			t.Errorf("%s: stored %+v (err %v), want one account of %s", alias, stored, err, own)
		}
	}
}

// importServer is a daemon with two empty stores, which reaches no provider.
func importServer(t *testing.T) (http.Handler, accounts.CodexStore, agentclaude.Store) {
	codexStore, claudeStore := accounts.CodexStore{Dir: t.TempDir()}, agentclaude.Store{Dir: t.TempDir()}
	ref := NewAccountRef(codexStore, nil, &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected request to " + req.URL.Host)
	})})
	ref.claudeStore = claudeStore
	return Server{AccountRef: ref, AdminToken: "secret"}.Handler(), codexStore, claudeStore
}

func keyImport(name, key string) []byte {
	return []byte(`{"provider":"codex","codex":{"email":"` + name + `","provider":"codex","auth":{"auth_mode":"apikey","OPENAI_API_KEY":"` + key + `"}}}`)
}

// A login under a name that its own tokens do not carry is refused, and so is
// a name with escape codes, which would write into every terminal that lists
// it. Nothing of them is stored.
func TestAccountImportRefusesAWrongNameWithoutWriting(t *testing.T) {
	account := proxyStoredOAuthAccount("token-owner@example.com", "fresh", time.Now().Add(time.Hour))
	account.Email = "attacker@example.com"
	mismatch, _ := json.Marshal(map[string]any{"provider": "codex", "codex": account})
	ended, _ := json.Marshal(map[string]any{"provider": "codex", "codex": proxyStoredOAuthAccount("ann@example.com", "ended", time.Now().Add(-time.Hour))})
	for reason, payload := range map[string][]byte{
		"identity does not match":        mismatch,
		"token is not fresh":             ended,
		"key format is invalid":          keyImport("apikey:work", "no-key-of-openai"),
		"account identifier is invalid":  keyImport(`apikey:founders\u001b[2J`, "sk-test-secret"),
		"unsupported":                    []byte(`{"provider":"unsupported"}`),
		"payload is incomplete":          []byte(`{"provider":"claude","claude":{"name":"work","credential":{"accessToken":"access-secret"}}}`),
		"Claude profile name is invalid": []byte(`{"provider":"claude","claude":{"name":"founders\u001b[2J@example.com","credential":{"accessToken":"access-secret","refreshToken":"refresh-secret"}}}`),
	} {
		handler, codexStore, claudeStore := importServer(t)
		before, _ := readAccountDiskGeneration(codexStore.StoreDir())
		if resp := serveProtectedAccountImport(handler, payload); resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), reason) {
			t.Errorf("status = %d, body = %s, want 400 because %s", resp.Code, resp.Body.String(), reason)
		}
		stored, err := codexStore.ListStored()
		if profiles := claudeStore.ListProfiles(); err != nil || len(stored)+len(profiles) != 0 {
			t.Errorf("%s: %d Codex records (err %v) and the profiles %+v were stored", reason, len(stored), err, profiles)
		}
		if after, err := readAccountDiskGeneration(codexStore.StoreDir()); err != nil || after != before {
			t.Errorf("%s: every worker is told to read the accounts again (err %v)", reason, err)
		}
	}
}

// Signing in again under the same name in other capitals renews the account
// that is there, and no answer carries a token.
func TestAccountImportClaudeCaseVariantRotatesCanonicalProfile(t *testing.T) {
	handler, _, claudeStore := importServer(t)
	const canonical = "founders@manaflow.ai"
	for _, name := range []string{canonical, "FOUNDERS@manaflow.ai"} {
		response := serveProtectedAccountImport(handler, fmt.Appendf(nil,
			`{"provider":"claude","claude":{"name":%q,"credential":{"accessToken":"secret-access","refreshToken":"secret-of-%s","expiresAt":4102444800000}}}`, name, name))
		if body := response.Body.String(); response.Code != http.StatusOK || !strings.Contains(body, `"account": "`+canonical+`"`) || strings.Contains(body, "secret") {
			t.Fatalf("import as %s: status = %d, body = %s, want 200 for %s without a token", name, response.Code, body, canonical)
		}
	}
	if profiles := claudeStore.ListProfiles(); len(profiles) != 1 || profiles[0].Name != canonical {
		t.Fatalf("profiles = %+v, want %s alone", profiles, canonical)
	}
	credential, err := claudeStore.ReadCredential(t.Context(), claudeStore.ClaudeConfigDir(canonical))
	if err != nil || credential == nil || credential.RefreshToken != "secret-of-FOUNDERS@manaflow.ai" {
		t.Fatalf("the second sign-in is not what is stored (err %v)", err)
	}
}

// While the accounts of one kind can't be counted, nobody can say whether one more is new, so none is taken, by either door. The answer
// names the kind and no path, and the file stays for whoever repairs it. One torn login of several is counted, and stops nobody.
func TestUnreadableMultiAccountOAuthInventoryFailsClosed(t *testing.T) {
	for _, row := range []struct {
		broken, names string
		want          int
	}{{"the logins of Kimi", "kimi", http.StatusServiceUnavailable}, {"the list of Claude's", "claude", http.StatusServiceUnavailable}, {"one login of Kimi", "", http.StatusOK}} {
		root := t.TempDir()
		store, claude := accounts.CodexStore{Dir: filepath.Join(root, "codex", "accounts")}, agentclaude.Store{Dir: filepath.Join(root, "claude")}
		kimi := agentkimi.Store{Path: filepath.Join(root, "kimi", "cli.json"), ManagedDir: filepath.Join(root, "kimi", "managed")}
		unreadable := map[string]string{"kimi": kimi.ManagedDir, "claude": claude.ProfilesPath()}[row.names]
		if row.names == "" {
			unreadable = onlyKimi(t, kimi)
		}
		const torn = "{neither a list nor a folder"
		if err := errors.Join(os.MkdirAll(filepath.Dir(unreadable), 0o700), os.WriteFile(unreadable, []byte(torn), 0o600)); err != nil {
			t.Fatal(err)
		}
		ref := NewAccountRef(store, nil, nil)
		ref.claudeStore, ref.oauthSources = claude, []OAuthAccountSource{kimi}
		server := Server{AccountRef: ref, AdminToken: "secret"}
		before, err := readAccountDiskGeneration(store.StoreDir())
		if err != nil {
			t.Fatal(err)
		}
		tenants := httptest.NewRecorder()
		handleTenantAccountUpload(&server, tenants, httptest.NewRequest(http.MethodPost, "/_subrouter/accounts", strings.NewReader(`{"provider":"openai-apikey","label":"work","apiKey":"sk-new"}`)))
		for door, answer := range map[string]*httptest.ResponseRecorder{"an administrator's": serveProtectedAccountImport(server.Handler(), keyImport("apikey:new", "sk-new")), "a tenant's": tenants} {
			if text := answer.Body.String(); answer.Code != row.want || row.names != "" && !strings.Contains(text, "unavailable for "+row.names) || strings.Contains(text, root) {
				t.Errorf("%s torn, by %s door: %d %s", row.broken, door, answer.Code, text)
			}
		}
		if after, err := readAccountDiskGeneration(store.StoreDir()); err != nil || (after == before) != (row.names != "") {
			t.Errorf("%s torn: every worker is told to read the accounts again: %v (%v)", row.broken, after != before, err)
		}
		if now, err := os.ReadFile(unreadable); err != nil || string(now) != torn {
			t.Errorf("%s torn: it is now %q (%v)", row.broken, now, err)
		}
	}
}

// onlyKimi saves a login of Kimi called work and says where it lies.
func onlyKimi(t *testing.T, store agentkimi.Store) string {
	t.Helper()
	if _, err := store.SaveManagedCredential("work", agentkimi.CredentialInfo{AccessToken: "old", RefreshToken: "old", OAuthDeviceID: "device", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(store.ManagedDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("the store has %d files (%v)", len(files), err)
	}
	return filepath.Join(store.ManagedDir, files[0].Name())
}

func kimiImport(label, token string) []byte {
	body, _ := json.Marshal(accountImportRequest{Provider: accounts.ProviderKimi, Kimi: &kimiAccountImport{Label: label, Remove: token == "",
		Credential: agentkimi.CredentialInfo{AccessToken: token, RefreshToken: token, OAuthDeviceID: "device", ExpiresAt: time.Now().Add(time.Hour)}}})
	return body
}

// A pool that is full takes no account more, of whatever kind, and says so before it asks a provider to renew a login, whose token is good
// once. It still renews what it has, also under a name in other capitals and where the file of a login is torn or a link to nothing. The
// kinds are counted together, and by the disk: two workers of an update that take the last place at once are two, and one gets it.
func TestAFullPool(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	for i := range maxAccountImportAccounts - 1 {
		if err := store.SaveStored(accounts.StoredCodexAccount{Email: fmt.Sprintf("apikey:seed-%03d", i), Provider: accounts.ProviderCodex, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-old"}}); err != nil {
			t.Fatal(err)
		}
	}
	kimi := agentkimi.Store{Path: filepath.Join(root, "kimi", "cli.json"), ManagedDir: filepath.Join(root, "kimi", "managed")}
	last := onlyKimi(t, kimi)
	var asked atomic.Int32
	worker := func() (*AccountRef, http.Handler) {
		ref := NewAccountRef(store, nil, &http.Client{Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			asked.Add(1)
			return nil, errors.New("no provider here")
		})})
		ref.claudeStore, ref.oauthSources = agentclaude.Store{Dir: filepath.Join(root, "claude")}, []OAuthAccountSource{kimi}
		return ref, Server{AccountRef: ref, AdminToken: "secret"}.Handler()
	}
	ref, handler := worker()
	login, _ := json.Marshal(accountImportRequest{Provider: accounts.ProviderCodex, Codex: new(proxyStoredOAuthAccount("ann@example.com", "sent", time.Now().Add(time.Hour)))})
	want := func(what string, code int, payload []byte) {
		t.Helper()
		if got := serveProtectedAccountImport(handler, payload); got.Code != code {
			t.Errorf("%s = %d %s, want %d", what, got.Code, got.Body, code)
		}
	}
	want("one more key", http.StatusInsufficientStorage, keyImport("apikey:one-more", "sk-new"))
	want("one more login of Codex", http.StatusInsufficientStorage, login)
	want("one more login of Claude", http.StatusInsufficientStorage, []byte(`{"provider":"claude","claude":{"name":"work","credential":{"accessToken":"a","refreshToken":"r","expiresAt":4102444800000}}}`))
	want("one more login of Kimi", http.StatusInsufficientStorage, kimiImport("another", "new"))
	for _, kind := range []string{`"provider":"openai-apikey","apiKey":"sk-new"`, `"provider":"codex","tokens":{"accessToken":"a","refreshToken":"r","accountID":"w","idToken":"` + proxyTestCodexJWT("ann@example.com", "id", time.Now().Add(time.Hour)) + `"}`} {
		w := httptest.NewRecorder()
		handleTenantAccountUpload(&Server{AccountRef: ref}, w, httptest.NewRequest(http.MethodPost, "/_subrouter/accounts", strings.NewReader(`{"label":"one more",`+kind+`}`)))
		if w.Code != http.StatusInsufficientStorage {
			t.Errorf("one more by a team's door = %d %s", w.Code, w.Body)
		}
	}
	if asked.Load() != 0 {
		t.Error("a provider was asked to renew a login that is not taken")
	}
	want("a key that is there", http.StatusOK, keyImport("apikey:SEED-000", "sk-renewed"))
	if known, ok, err := store.FindStoredKey("apikey:seed-000"); err != nil || !ok || known.Auth.OpenAIAPIKey != "sk-renewed" {
		t.Errorf("the key that was there is not renewed: %v, %v", ok, err)
	}
	serves := func() (token string) {
		for _, account := range ref.All() {
			if account.ID == "kimi-subscription:work" {
				token = account.Token
			}
		}
		return token
	}
	for how, spoil := range map[string]func() error{
		"torn":              func() error { return os.WriteFile(last, []byte("{not-json"), 0o600) },
		"a link to nothing": func() error { return os.Symlink(filepath.Join(root, "missing.json"), last) },
	} {
		if err := errors.Join(os.Remove(last), spoil()); err != nil {
			t.Fatal(err)
		}
		want("a login of Kimi whose file is "+how, http.StatusOK, kimiImport("work", "after "+how))
		if file, err := os.Lstat(last); err != nil || !file.Mode().IsRegular() || serves() != "after "+how {
			t.Errorf("%s: after the repair the file is %v (%v), and served is %q", how, file, err, serves())
		}
	}
	if err := errors.Join(os.Remove(last), os.Symlink(filepath.Join(root, "missing.json"), last)); err != nil {
		t.Fatal(err)
	}
	want("the removal of a login whose file is a link to nothing", http.StatusOK, kimiImport("work", ""))
	if _, err := os.Lstat(last); !os.IsNotExist(err) || serves() != "" {
		t.Errorf("after the removal the link is there (%v), and served is %q", err, serves())
	}

	_, one := worker()
	_, two := worker()
	held, err := lockAccountImportTransaction(t.Context(), store.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	answers := make(chan int, 2)
	for i, handler := range []http.Handler{one, two} {
		go func() {
			answers <- serveProtectedAccountImport(handler, kimiImport(fmt.Sprint("last-", i), "new")).Code
		}()
	}
	select {
	case code := <-answers:
		t.Fatalf("beside another import one is answered with %d", code)
	case <-time.After(50 * time.Millisecond):
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if first, second := <-answers, <-answers; first+second != http.StatusOK+http.StatusInsufficientStorage {
		t.Errorf("two workers that take the last place are answered with %d and %d", first, second)
	}
	if there, err := kimi.ListAccounts(t.Context()); err != nil || len(there) != 1 {
		t.Errorf("%d logins of Kimi are there (%v), want one", len(there), err)
	}
}

// A file that stands for the same Kimi account under another name, readable or not, is in the way of an import: the import is
// refused, the file stays as it is, and nobody is told to read the accounts again.
func TestKimiLogicalAliasesConflictBeforeMutation(t *testing.T) {
	t.Parallel()
	for kind, readable := range map[string]bool{"a file": true, "a link": true, "a file that is torn": false, "a link to nothing": false} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			codexStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
			kimiStore := agentkimi.Store{Path: filepath.Join(root, "kimi", "cli.json"), ManagedDir: filepath.Join(root, "kimi", "managed")}
			own := onlyKimi(t, kimiStore)
			alias := filepath.Join(kimiStore.ManagedDir, base64.RawURLEncoding.EncodeToString([]byte("WORK"))+".json")
			behind := alias // the file itself
			if strings.HasPrefix(kind, "a link") {
				behind = filepath.Join(root, "credential.json")
				if err := os.Symlink(behind, alias); err != nil {
					t.Fatal(err)
				}
			}
			err := os.Rename(own, behind)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "a file that is torn":
				err = os.WriteFile(alias, []byte("{not-json"), 0o600)
			case "a link to nothing":
				err = os.Remove(behind)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(alias)
			ref := NewAccountRef(codexStore, nil, nil)
			ref.claudeStore = agentclaude.Store{Dir: filepath.Join(root, "claude")}
			ref.oauthSources = []OAuthAccountSource{kimiStore}
			if _, _, err := ref.ReloadSnapshot(); err != nil {
				t.Fatal(err)
			}
			generation, err := readAccountDiskGeneration(codexStore.StoreDir())
			if err != nil {
				t.Fatal(err)
			}
			if response := serveProtectedAccountImport(Server{AccountRef: ref, AdminToken: "secret"}.Handler(), kimiImport("work", "new")); response.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409, body = %s", response.Code, response.Body.String())
			}
			if after, err := readAccountDiskGeneration(codexStore.StoreDir()); err != nil || after != generation {
				t.Errorf("every worker is told to read the accounts again (err %v)", err)
			}
			after, readErr := os.ReadFile(alias)
			entries, err := os.ReadDir(kimiStore.ManagedDir)
			if link, _ := os.Readlink(alias); err != nil || len(entries) != 1 || !bytes.Equal(after, before) || (link == "") != (behind == alias) || (readErr == nil) != (kind != "a link to nothing") {
				t.Errorf("the store has %d files (err %v), and the one that was there changed: %v", len(entries), err, readErr)
			}
			if exists, err := kimiStore.ManagedAccountExists("work"); err != nil || exists {
				t.Errorf("the refused import wrote its file: %v (err %v)", exists, err)
			}
			if ids, err := kimiStore.AccountInventoryIDs(t.Context()); !readable && (err != nil || len(ids) != 1 || ids[0] != "kimi-subscription:work") {
				t.Errorf("the account that can't be read is counted as %v (err %v)", ids, err)
			}
			for _, account := range ref.All() {
				if account.Provider == accounts.ProviderKimi {
					t.Errorf("%s serves chats", account.ID)
				}
			}
		})
	}
}

// heldSource holds the first reading of the accounts, when the logins have been
// read and nothing is published yet, until letGo is closed.
type heldSource struct {
	*stubOAuthSource
	reads        atomic.Int32
	asked, letGo chan struct{}
}

func (s *heldSource) ListAccounts(context.Context) ([]accounts.Account, error) {
	if s.reads.Add(1) == 1 {
		close(s.asked)
		<-s.letGo
	}
	return nil, nil
}

// A login that is imported while the daemon reads its accounts again is still
// there afterwards.
func TestAccountImportCannotBeOverwrittenByConcurrentReload(t *testing.T) {
	t.Parallel()
	source := &heldSource{stubOAuthSource: &stubOAuthSource{}, asked: make(chan struct{}), letGo: make(chan struct{})}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	ref.oauthSources = []OAuthAccountSource{source}
	server := Server{AccountRef: ref, AdminToken: "secret"}
	reloaded := make(chan error, 1)
	go func() {
		_, _, err := server.reloadAccounts(context.Background())
		reloaded <- err
	}()
	<-source.asked

	imported := make(chan int, 1)
	go func() {
		imported <- serveProtectedAccountImport(server.Handler(), keyImport("apikey:imported", "sk-imported")).Code
	}()
	status := 0
	select {
	case status = <-imported: // it did not wait for the reload
	case <-time.After(300 * time.Millisecond):
	}
	close(source.letGo)
	if err := <-reloaded; err != nil {
		t.Fatal(err)
	}
	if status == 0 {
		status = <-imported
	}
	if all := ref.All(); status != http.StatusOK || !slices.ContainsFunc(all, func(a accounts.Account) bool { return a.Email == "apikey:imported" }) {
		t.Fatalf("the import answered %d, and the daemon has %+v", status, all)
	}
}

// Whoever adds an account waits until it serves, and not for the usage page of some provider that does not come.
func TestAddingAnAccountWaitsForNoUsagePage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := accounts.CodexStore{Dir: t.TempDir()}
		if err := store.SaveStored(proxyStoredOAuthAccount("ann@example.com", "ann", time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
		var asked atomic.Bool
		ref := NewAccountRef(store, nil, &http.Client{Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			asked.Store(true)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})})
		ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
		began := time.Now()
		got := serveProtectedAccountImport(Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), AdminToken: "secret"}.Handler(), keyImport("apikey:new", "sk-new"))
		if waited := time.Since(began); got.Code != http.StatusOK || !asked.Load() || waited > ScoreSweepTimeout {
			t.Errorf("%d %s after %s, and the page was asked for: %v", got.Code, got.Body, waited, asked.Load())
		}
		time.Sleep(3 * time.Minute) // longer than the front of a test lives
	})
}

// During an update two workers serve from one folder. What one takes the other serves, and shows, without being told. One that starts while
// a login is being taken waits for it, or it would hold the list of before and the mark of after, and never read again.
func TestTwoWorkersServeTheSameAccounts(t *testing.T) {
	t.Parallel()
	store, claude := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, agentclaude.Store{Dir: t.TempDir()}
	start := func() *AccountRef {
		all, err := store.List()
		if err != nil {
			t.Error(err)
		}
		ref := NewAccountRef(store, all, nil)
		ref.claudeStore = claude
		return ref
	}
	leaving, coming := start(), start()
	pages := []http.Handler{Server{AccountRef: leaving, Sessions: newSessionStore(t), AdminToken: "secret"}.Handler(), Server{AccountRef: coming, Sessions: newSessionStore(t), AdminToken: "secret"}.Handler()}
	shown := func() (by int) {
		for _, page := range pages {
			r, w := requestFromHere(http.MethodGet, "/_subrouter/usage-status", nil), httptest.NewRecorder()
			r.Header.Set("Authorization", "Bearer secret")
			if page.ServeHTTP(w, r); strings.Contains(w.Body.String(), "apikey:imported") {
				by++
			}
		}
		return by
	}
	if by := shown(); by != 0 {
		t.Fatalf("%d workers show it already", by)
	}
	if got := serveProtectedAccountImport(pages[0], keyImport("apikey:imported", "sk-imported")); got.Code != http.StatusOK {
		t.Fatalf("the import = %d %s", got.Code, got.Body)
	}
	has := func(all []accounts.Account, id string) bool {
		return slices.ContainsFunc(all, func(account accounts.Account) bool { return account.ID == id })
	}
	if all := (Server{AccountRef: coming}).accountList(); !has(all, "apikey:imported") || shown() != 2 {
		t.Errorf("the other worker serves %+v, and %d of two show it", all, shown())
	}

	held, err := lockAccountImportTransaction(t.Context(), store.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := advanceAccountDiskGeneration(store.StoreDir()); err != nil {
		t.Fatal(err)
	}
	started := make(chan *AccountRef, 1)
	go func() { started <- start() }()
	var third *AccountRef
	select {
	case third = <-started: // it did not wait
	case <-time.After(100 * time.Millisecond):
	}
	if err := errors.Join(store.SaveStored(accounts.StoredCodexAccount{Email: "apikey:late", Provider: accounts.ProviderCodex, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk"}}), held.Close()); err != nil {
		t.Fatal(err)
	}
	if third == nil {
		third = <-started
	}
	if all := third.All(); !has(all, "apikey:late") {
		t.Errorf("a worker that started during an import serves %+v", all)
	}
}

// A team whose folder is locked by an import, or by a machine that hangs in one, holds up no other team.
func TestALockedTeamHoldsUpNoOther(t *testing.T) {
	h := newHosted(t)
	locked, itsKey := h.team("locked")
	_, key := h.team("free")
	held, err := lockAccountImportTransaction(t.Context(), h.codex(locked).StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	caller, leaves := context.WithCancel(t.Context())
	waits := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		h.handler.ServeHTTP(w, httptest.NewRequestWithContext(caller, http.MethodGet, "/t/"+itsKey+"/_subrouter/accounts", nil))
		waits <- w.Code
	}()
	time.Sleep(50 * time.Millisecond) // it has come as far as the lock
	free := make(chan int, 1)
	go func() {
		code, _ := h.ask(http.MethodGet, "/t/"+key+"/_subrouter/accounts", "")
		free <- code
	}()
	select {
	case code := <-free:
		if code != http.StatusOK || len(waits) != 0 {
			t.Errorf("the other team is answered with %d, and the locked one waits no more: %d", code, len(waits))
		}
	case <-time.After(5 * time.Second):
		t.Error("the other team waits too")
	}
	leaves()
	if code := <-waits; code == http.StatusOK {
		t.Error("the locked team is served")
	}
}

func serveProtectedAccountImport(handler http.Handler, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/_subrouter/account-import", bytes.NewReader(body))
	req.RemoteAddr = "100.64.0.20:4321"
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	return resp
}

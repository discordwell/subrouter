package accounts

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// personalLogin is what the person's own ~/.codex/auth.json holds beside a record of the pool.
type personalLogin string

const (
	noLogin    personalLogin = "no ~/.codex"
	sameLogin  personalLogin = "the record's own login in ~/.codex"
	otherLogin personalLogin = "another login in ~/.codex"
	tornLogin  personalLogin = "a torn ~/.codex"
)

// besideACodex is a record in a store of its own, on a machine whose Codex has that login.
func besideACodex(t *testing.T, store CodexStore, origin CodexOAuthCredentialOrigin, personal personalLogin, left time.Duration) (CodexStore, StoredCodexAccount) {
	t.Helper()
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), ".codex"))
	store.Dir = t.TempDir()
	record := storedOAuthAccount("alice@example.com", "old", time.Now().Add(left))
	record.OAuthCredentialOrigin = origin
	err := store.SaveStored(record)
	switch personal {
	case sameLogin:
		err = errors.Join(err, WriteActiveCodexAuth(record.Auth))
	case otherLogin:
		err = errors.Join(err, WriteActiveCodexAuth(storedOAuthAccount("bob@example.com", "personal", time.Now().Add(time.Hour)).Auth))
	case tornLogin:
		err = errors.Join(err, os.MkdirAll(filepath.Dir(DefaultCodexAuthPath()), 0o700), os.WriteFile(DefaultCodexAuthPath(), []byte("{"), 0o600))
	}
	if err != nil {
		t.Fatal(err)
	}
	return store, record
}

var daemonStore = CodexStore{DisableActiveAuthSync: true, RequireIsolatedOAuth: true}

// The daemon serves a login that it knows to be the pool's alone, and never one that the person's own Codex holds too: whoever
// renews one of two copies ends the other. `sr status` gives the reason, and the gate before each renewal goes by the same: when
// a login is over, when OpenAI has refused it before that, and when somebody asks for a new one.
func TestWhichCodexLoginsTheDaemonServes(t *testing.T) {
	reached := errors.New("reached the renewal")
	openAI := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return nil, reached })}
	gate := func(store CodexStore, record StoredCodexAccount) (refused bool) {
		_, _, over := store.RefreshStoredIfExpired(context.Background(), openAI, record)
		_, _, rejected := store.RefreshStoredIfRejected(context.Background(), openAI, record, record.Auth.Tokens.AccessToken)
		_, _, asked := store.RefreshStored(context.Background(), openAI, record)
		var unisolated *CodexUnisolatedCredentialError
		refused = errors.As(over, &unisolated)
		if errors.As(rejected, &unisolated) != refused || errors.As(asked, &unisolated) != refused || !refused && !errors.Is(asked, reached) {
			t.Errorf("origin %q: over %v, rejected %v, asked for %v", record.OAuthCredentialOrigin, over, rejected, asked)
		}
		return refused
	}
	for _, c := range []struct {
		origin   CodexOAuthCredentialOrigin
		personal personalLogin
		want     CodexServingRefusal
	}{
		{CodexOAuthOriginIsolatedServerLogin, otherLogin, ""},
		{CodexOAuthOriginServerAttested, noLogin, ""},
		{CodexOAuthOriginIsolatedServerLogin, tornLogin, ""},
		{CodexOAuthOriginInteractiveImport, otherLogin, CodexRefusalPersonalLogin},
		{CodexOAuthOriginInteractiveImport, sameLogin, CodexRefusalPersonalLogin},
		{"", noLogin, CodexRefusalLegacy},
		{"some-later-origin", otherLogin, CodexRefusalLegacy},
		{CodexOAuthOriginIsolatedServerLogin, sameLogin, CodexRefusalSharesPersonalLogin},
		{CodexOAuthOriginServerAttested, sameLogin, CodexRefusalSharesPersonalLogin},
	} {
		for _, left := range []time.Duration{time.Hour, -time.Hour} {
			store, record := besideACodex(t, daemonStore, c.origin, c.personal, left)
			if got := ReadCodexServingCheck().Refusal(record); got != c.want || gate(store, record) != (c.want != "") {
				t.Errorf("origin %q, %s, %s left: refused as %q, and by the gate %v; want %q", c.origin, c.personal, left, got, gate(store, record), c.want)
			}
		}
	}
	// `sr` by itself leaves the login of ~/.codex to Codex as well, whether it came from there or went there (PATCHES §162.2).
	for origin, personal := range map[CodexOAuthCredentialOrigin]personalLogin{CodexOAuthOriginInteractiveImport: noLogin, CodexOAuthOriginServerAttested: sameLogin} {
		if store, record := besideACodex(t, CodexStore{}, origin, personal, -time.Hour); !gate(store, record) {
			t.Errorf("sr renews a login of origin %q with %s", origin, personal)
		}
	}
	// The daemon read the record before `sr switch` gave its login to Codex.
	store, before := besideACodex(t, daemonStore, CodexOAuthOriginIsolatedServerLogin, noLogin, -time.Hour)
	exported := before
	exported.OAuthCredentialOrigin = CodexOAuthOriginInteractiveImport
	if err := store.SaveStored(exported); err != nil {
		t.Fatal(err)
	}
	if !gate(store, before) {
		t.Error("the daemon renews a login that Codex has by now")
	}
	kimi := storedOAuthAccount("carol@example.com", "kimi", time.Now().Add(time.Hour))
	kimi.Provider = ProviderKimi
	for _, record := range []StoredCodexAccount{kimi, {Email: "apikey:work", Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-test"}}, {Email: "nobody@example.com"}} {
		if got := ReadCodexServingCheck().Refusal(record); got != "" {
			t.Errorf("%s, which nobody renews as a Codex login, is refused: %q", record.Email, got)
		}
	}
}

// `sr attest-legacy` has OpenAI renew a login of unknown origin once, which proves that it is the pool's alone. What it can't
// prove it leaves as it is, and it never renews the login that the person's own Codex holds, which would sign that out. Whoever
// presses Ctrl-C once OpenAI has taken the old token still finds the new one in the record.
func TestAttestingAnOldCodexLogin(t *testing.T) {
	var refused *CodexAuthRefreshError
	is := func(want error) func(error) bool { return func(err error) bool { return errors.Is(err, want) } }
	failed := func(err error) bool { return err != nil }
	for _, c := range []struct {
		origin   CodexOAuthCredentialOrigin
		personal personalLogin
		renewed  string // the login that OpenAI gives out, "no" for a refusal, "" where it must not be asked
		want     func(error) bool
	}{
		{"", noLogin, "new", nil},
		{"", noLogin, "no", func(err error) bool { return errors.As(err, &refused) }},
		{"", noLogin, "old", failed}, // the same token again proves nothing
		{"", sameLogin, "", is(ErrCodexCredentialSharesActiveAuth)},
		{"", tornLogin, "", failed},
		{CodexOAuthOriginIsolatedServerLogin, noLogin, "", is(ErrCodexCredentialAlreadyIsolated)},
		{CodexOAuthOriginServerAttested, tornLogin, "", is(ErrCodexCredentialAlreadyIsolated)},
		// The daemon refuses this one, so it is not "already isolated" (PATCHES §136).
		{CodexOAuthOriginServerAttested, sameLogin, "", is(ErrCodexCredentialSharesActiveAuth)},
	} {
		store, record := besideACodex(t, daemonStore, c.origin, c.personal, time.Hour)
		before, _ := os.ReadFile(record.SourcePath(store))
		ctx, leave := context.WithCancel(context.Background())
		_, err := store.AttestStoredLegacyOAuth(ctx, &http.Client{Transport: codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			leave()
			switch {
			case c.renewed == "":
				t.Errorf("origin %q, %s: OpenAI was asked", c.origin, c.personal)
			case c.renewed == "no":
				return jsonResponse(http.StatusBadRequest, `{"error":"invalid_grant"}`), nil
			}
			return refreshResponse(c.renewed, record.Email, time.Now().Add(time.Hour)), r.Context().Err()
		})}, record.Email)
		leave()
		if c.want != nil {
			if after, _ := os.ReadFile(record.SourcePath(store)); !c.want(err) || string(after) != string(before) {
				t.Errorf("origin %q, %s, OpenAI gives %q: %v, and the record is now %s", c.origin, c.personal, c.renewed, err, after)
			}
			continue
		}
		stored, _, _ := store.FindStoredKey(record.Email)
		if got := ReadCodexServingCheck().Refusal(stored); err != nil || got != "" || stored.Auth.Tokens.RefreshToken != c.renewed+"-refresh" {
			t.Errorf("attested (%v), and the daemon refuses it as %q with the login %+v", err, got, stored.Auth.Tokens)
		}
	}
}

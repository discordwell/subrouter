package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

type attestRoundTripFunc func(*http.Request) (*http.Response, error)

func (f attestRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// `sr codex attest-legacy` makes logins of before isolated ones good for the pool: it renews each once, which proves that nobody else
// has it, and asks nobody to sign in. The daemon hears of each, or it would renew the old token again, which ends the login. A dry run changes nothing, --only changes that account alone, and a login that is good already is
// left as it is. One that ~/.codex has too is not renewed, which would sign its person out, and is named: "already isolated" was said of
// it, though the daemon did not serve it.
func TestCodexAttestLegacyRenewsEachOldLoginOnce(t *testing.T) {
	stateRoot := filepath.Join(sandboxHostConfig(t), "box-state")
	store := rawCodexStoreForStateRoot(stateRoot)
	const alpha, beta, gamma, own = "alpha@example.com", "beta@example.com", "gamma@example.com", "own@example.com"
	login := func(email, refresh string) accounts.CodexAuthFile {
		auth := testCodexAuth(email, "acct-"+email)
		auth.Tokens.RefreshToken = refresh
		return auth
	}
	for _, email := range []string{alpha, beta} {
		saveCodexRecord(t, store, email, "", login(email, "old-"+email))
	}
	saveCodexRecord(t, store, gamma, accounts.CodexOAuthOriginIsolatedServerLogin, login(gamma, "good"))
	saveCodexRecord(t, store, own, accounts.CodexOAuthOriginServerAttested, login(own, "in-codex"))
	client := &http.Client{Transport: attestRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		var sent struct {
			RefreshToken string `json:"refresh_token"`
		}
		_ = json.NewDecoder(req.Body).Decode(&sent)
		email, old := strings.CutPrefix(sent.RefreshToken, "old-")
		if !old {
			t.Errorf("a login was renewed that is good, or is your own: %s", sent.RefreshToken)
		}
		body, _ := json.Marshal(login(email, "new-"+email).Tokens)
		return srJSONResponse(req, http.StatusOK, string(body)), nil
	})}
	signIn := &recordingSRCommandRunner{}
	for _, step := range []struct{ options, says, alpha, beta string }{
		{"--dry-run", "2 stored", "old-", "old-"},
		{"--only " + beta, "Attested 1", "old-", "new-"},
		{"", "Attested 1", "new-", "new-"},
		{"", "same login as your own Codex login (~/.codex)", "new-", "new-"},
	} {
		if strings.Contains(step.says, "~/.codex") { // until then this machine has no login of its own
			writeActiveCodex(t, login(own, "in-codex"))
		}
		var out bytes.Buffer
		before := generationOf(store)
		runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out, client: client, cmd: signIn}
		if err := runner.run(t.Context(), append([]string{"codex", "attest-legacy", "--state-dir", stateRoot}, strings.Fields(step.options)...)); err != nil {
			t.Fatalf("%q: %v\n%s", step.options, err, out.String())
		}
		if !strings.Contains(out.String(), step.says) || strings.Contains(out.String(), "already isolated") && strings.Contains(out.String(), own+": already") {
			t.Errorf("%q does not say %q:\n%s", step.options, step.says, out.String())
		}
		if strings.HasPrefix(step.says, "Attested") && generationOf(store) == before {
			t.Errorf("after %q the running daemon does not hear of the renewed login", step.options)
		}
		for email, has := range map[string]string{alpha: step.alpha + alpha, beta: step.beta + beta, gamma: "good", own: "in-codex"} {
			record, _, err := store.FindStored(email)
			if good := record.OAuthCredentialOrigin != ""; err != nil || record.Auth.Tokens.RefreshToken != has || good == strings.HasPrefix(has, "old-") {
				t.Errorf("after %q the pool has %s of %s, good for it: %t (%v)", step.options, record.Auth.Tokens.RefreshToken, email, good, err)
			}
		}
	}
	if left, err := codexIsolationTargets(store); err != nil || len(left) != 1 || left[0].Email != own || len(signIn.commands) > 0 {
		t.Errorf("still refused: %d (%v), and it ran %v", len(left), err, signIn.commands)
	}
}

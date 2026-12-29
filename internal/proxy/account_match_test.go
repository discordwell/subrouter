package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The label of a Codex record that is kept by its owner is the address of its login, which is also the id of an older record of that
// login. Whoever names the older one gets it, wherever it stands in the list, and its new token replaces its own. Two accounts may have
// one address, so an address that is no id and no label names none.
func TestAnAccountIsFoundByItsIDBeforeAnothersLabel(t *testing.T) {
	account := func(id, label, email, token string) accounts.Account {
		return accounts.Account{ID: id, Provider: accounts.ProviderCodex, Label: label, Email: email, AuthMode: accounts.AuthModeOAuth, Token: token}
	}
	const address = "lawrence@example.com"
	owner, older := account("codex-owner-9213a25e", address, address, "owner"), account(address, address, address, "older")
	labelled := account("stable-routing-id", "Production Codex", "owner@example.com", "labelled")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Served-By", strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}))
	defer upstream.Close()
	for _, c := range []struct {
		pool        []accounts.Account
		name, token string
	}{
		{[]accounts.Account{owner, older}, address, "older"},
		{[]accounts.Account{owner, older}, owner.ID, "owner"},
		{[]accounts.Account{owner, labelled}, address, "owner"},
		{[]accounts.Account{owner, labelled}, labelled.Label, "labelled"},
		{[]accounts.Account{owner, labelled}, labelled.Email, ""},
	} {
		handler := Server{Upstream: mustParseURL(t, upstream.URL), Accounts: c.pool, Sessions: newSessionStore(t), MaxBodyBytes: 1024}.Handler()
		r, w := requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5"}`)), httptest.NewRecorder()
		r.Header.Set("X-Subrouter-Account", c.name)
		if handler.ServeHTTP(w, r); w.Header().Get("Served-By") != c.token || (w.Code == http.StatusOK) != (c.token != "") {
			t.Errorf("%q names the account of the token %q (%d %s), want %q", c.name, w.Header().Get("Served-By"), w.Code, w.Body, c.token)
		}
	}
	ref := &AccountRef{accounts: []accounts.Account{owner, older}}
	renewed := older
	renewed.Token = "renewed"
	if ref.replace(renewed); len(ref.accounts) != 2 || ref.accounts[0].Token != "owner" || ref.accounts[1].Token != "renewed" {
		t.Errorf("after a renewal of the older record the list is %+v", ref.accounts)
	}
}

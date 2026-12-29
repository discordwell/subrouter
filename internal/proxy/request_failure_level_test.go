package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// A client that left is no warning, wherever its request was: 2,923 of the 5,042 warnings of a laptop on 2026-12-23 were such. That
// a provider broke off under one who still waits is one.
func TestNoLineSaysThatAClientHungUp(t *testing.T) {
	const probe, turn = "/backend-api/wham/usage", "/v1/responses"
	for name, c := range map[string]struct {
		method, path string
		leaves       bool
	}{
		"who asked for his usage leaves":        {http.MethodGet, probe, true},
		"who sent a turn leaves":                {http.MethodPost, turn, true},
		"the provider breaks off under a probe": {http.MethodGet, probe, false},
	} {
		ctx, leaves := context.WithCancel(t.Context())
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !c.leaves {
				panic(http.ErrAbortHandler)
			}
			_, _ = io.Copy(io.Discard, r.Body) // or this server never hears that its client has left
			leaves()
			<-r.Context().Done()
		}))
		logs := &syncBuffer{}
		handler := Server{
			CodexUpstream: mustParseURL(t, upstream.URL+"/backend-api/codex"),
			Accounts:      []accounts.Account{{ID: "codex-account", AuthMode: accounts.AuthModeOAuth, Token: "oauth-token"}},
			Sessions:      newSessionStore(t),
			Scheduler:     selectacct.NewScheduler(nil),
			MaxBodyBytes:  1 << 20,
			Logger:        slogJSON(logs),
		}.Handler()
		r := requestFromHere(c.method, c.path, strings.NewReader(`{"model":"gpt-5"}`)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(httptest.NewRecorder(), r)
		leaves()
		upstream.Close()
		var says []string
		for line := range strings.Lines(logs.String()) {
			var said struct{ Level, Msg string }
			if json.Unmarshal([]byte(line), &said) == nil && (said.Level == "WARN" || said.Level == "ERROR") {
				says = append(says, said.Level+" "+said.Msg)
			}
		}
		if c.leaves && len(says) > 0 || !c.leaves && !slices.Contains(says, "WARN proxy request failed") {
			t.Errorf("%s: the log warns of %q", name, says)
		}
	}
}

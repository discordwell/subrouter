package main

// PATCHES 162.2: sr status renewed the pool's old copy of a person's own Codex
// login. Codex had renewed that login in ~/.codex, so the copy's refresh token
// was spent, and presenting it ended the login.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

func TestNoCommandRenewsYourOwnCodexLogin(t *testing.T) {
	for _, command := range []string{"status", "", "bob@example.com", "pick", "list", "claude pick", "switch bob@example.com", "switch back to bob@example.com"} {
		t.Run("sr "+command, func(t *testing.T) {
			m := newCodexServingMachine(t)
			if _, _, err := m.store.RemoveStored("carol@example.com"); err != nil {
				t.Fatal(err)
			}
			// Both copies here have run out. ~/.codex has a newer one of bob's.
			for _, email := range []string{"alice@example.com", "bob@example.com"} {
				record, _, err := m.store.FindStored(email)
				if err != nil {
					t.Fatal(err)
				}
				record.Auth = testCodexAuthExpiring(email, record.Auth.Tokens.RefreshToken[len("refresh-"):], -time.Hour)
				if err := m.store.SaveStored(record); err != nil {
					t.Fatal(err)
				}
			}
			inCodex := testCodexAuth("bob@example.com", "acct_bob")
			inCodex.Tokens.RefreshToken = "renewed-by-codex"
			wantInCodex := "renewed-by-codex"
			if strings.HasPrefix(command, "switch back") {
				// ~/.codex has had another account since.
				inCodex, wantInCodex, command = testCodexAuth("dave@example.com", "acct_dave"), "refresh-acct_bob", "switch bob@example.com"
			}
			if err := accounts.WriteActiveCodexAuth(inCodex); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var presented []string
			var out bytes.Buffer
			runner := srRunner{program: "sr", store: m.store, in: strings.NewReader(""), out: &out, errOut: &out, kimi: fakeKimiUsageStore{}, grok: &fakeGrokStore{},
				client: &http.Client{Transport: srRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(req.URL.Path, "/oauth/token") {
						return usageResponse(10), nil
					}
					var asked struct {
						RefreshToken string `json:"refresh_token"`
					}
					body, _ := io.ReadAll(req.Body)
					_ = json.Unmarshal(body, &asked)
					mu.Lock()
					defer mu.Unlock()
					presented = append(presented, asked.RefreshToken)
					return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Header: http.Header{}, Request: req,
						Body: io.NopCloser(strings.NewReader(`{"error":{"code":"refresh_token_reused"}}`))}, nil
				})}}
			err := runner.run(context.Background(), strings.Fields(command))
			if slices.Contains(presented, "refresh-acct_bob") {
				t.Fatalf("it presented the old copy of the login in ~/.codex: %v (%v)\n%s", presented, err, out.String())
			}
			if strings.HasPrefix(command, "switch") {
				active, _, readErr := accounts.ReadActiveCodexAuth()
				if err != nil || readErr != nil || active.Tokens.RefreshToken != wantInCodex || strings.Contains(out.String(), "Warning") {
					t.Fatalf("switch: %v %v\n%s", err, readErr, out.String())
				}
			}
			if command != "status" {
				return
			}
			if want := "bob@example.com does not serve the pool: it is your own Codex login (~/.codex). Its usage is not read, since the copy here has run out and only Codex renews that login. Give"; !strings.Contains(out.String(), want) {
				t.Fatalf("status lacks %q:\n%s", want, out.String())
			}
			if line := tableLine(t, out.String(), "bob@example.com"); !strings.Contains(line, "not serving") || strings.Contains(out.String(), "bob@example.com [codex]:") {
				t.Fatalf("bob's row is %q, and an error is said of it:\n%s", line, out.String())
			}
			if !slices.Contains(presented, "refresh-acct_alice") {
				t.Fatalf("the pool's own login was not renewed: %v", presented)
			}
		})
	}
}

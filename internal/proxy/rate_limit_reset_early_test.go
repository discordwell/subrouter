package proxy

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// A saved Codex reset is used before the week is spent only for one account that somebody names, and only when he asks for that
// (anytime, PATCHES §46.8). Whoever has an administrator's token can, from the internet too, so the log says who did it.
func TestAnEarlyResetIsForOneNamedAccountAndIsLogged(t *testing.T) {
	f := newCodexClaimFake(t, map[string]*codexClaimAccount{heldCodex: {used: 30, credits: heldCodexCredits("credit-0", "credit-1")}})
	named, tokens := namedTokenServer(t)
	server := f.server
	server.AccessTokens, server.AdminToken, server.LocalProxyToken, server.PublicAdmin = named.AccessTokens, named.AdminToken, named.LocalProxyToken, true
	public := server.PublicHandler()
	for _, c := range []struct {
		query     string
		code      int
		says      string
		used      int  // resets, up to here
		announced bool // in the log, up to here
	}{
		{"email=" + heldCodex, http.StatusOK, "not cooked", 0, false},
		{"all=true", http.StatusOK, `"results"`, 0, false},
		{"anytime=true", http.StatusBadRequest, "", 0, false},
		{"all=true&anytime=true", http.StatusBadRequest, "", 0, false},
		{"best=true&anytime=true", http.StatusBadRequest, "", 0, false},
		{"email=" + heldCodex + "&best=true&anytime=true", http.StatusBadRequest, "", 0, false},
		{"email=" + heldCodex + "&anytime=true&dry_run=true", http.StatusOK, `"early_use"`, 0, false},
		{"email=" + heldCodex + "&anytime=true", http.StatusOK, `"early_use"`, 1, true},
	} {
		w := roleRequest(public, http.MethodPost, "/_subrouter/rate-limit-reset?"+c.query, publicRemote, bearer(tokens.admin))
		if used, _ := f.counts(); w.Code != c.code || !strings.Contains(w.Body.String(), c.says) || used != c.used {
			t.Fatalf("%s: %d %s, and %d resets are used", c.query, w.Code, w.Body, used)
		}
		log := f.logs.String()
		announced := slices.ContainsFunc(strings.Split(log, "\n"), func(line string) bool {
			return strings.Contains(line, `"WARN"`) && strings.Contains(line, `"caller":"laptop"`) && strings.Contains(line, `"listener":"public"`) && strings.Contains(line, heldCodex)
		})
		if announced != c.announced || strings.Contains(log, tokens.admin) {
			t.Fatalf("%s: the log says\n%s", c.query, log)
		}
	}
}

package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// What becomes of a chat that lives on account "a" of a box, or on none yet, when the box is
// told to take a turn of it there. Only a box that can't have the chat on that account ends its
// hold; a chat that goes on elsewhere for less writes its whole cache anew.
func TestWhatABoxSaysWhenItIsToldToTakeAChat(t *testing.T) {
	refuses := func(status int, header ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			for i := 0; i < len(header); i += 2 {
				w.Header().Set(header[i], header[i+1])
			}
			http.Error(w, "no", status)
		}
	}
	takes := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(subrouterAccountHeader, "a")
		w.WriteHeader(http.StatusNoContent)
	}
	for name, c := range map[string]struct {
		says   http.HandlerFunc
		silent bool
		kind   accountSwitchKind
		why    string
	}{
		"it takes it": {says: takes},
		"the account has no room": {says: func(w http.ResponseWriter, _ *http.Request) {
			writeTargetRefusal(w, "a", selectacct.VerdictAtCap, false, nil)
		}, kind: switchForced, why: selectacct.VerdictAtCap},
		"it has nothing left at all":              {says: refuses(http.StatusServiceUnavailable, relay.ReasonHeader, relay.ReasonExhausted), kind: switchForced, why: peerDeclined},
		"it is an older build":                    {says: refuses(http.StatusNotFound), kind: switchForced, why: peerDeclined},
		"the login could not be renewed just now": {says: refuses(http.StatusBadGateway, remotePoolTransientHeader, "1"), kind: switchTransient, why: "refresh_no_verdict"},
		"it is not there":                         {silent: true, kind: switchTransient, why: "peer_unreachable"},
	} {
		for _, lives := range []bool{true, false} {
			box := httptest.NewServer(asDaemon(c.says)) // or the front's look may find it silent first
			t.Cleanup(box.Close)
			pool, other := boxOf(config.Box{Address: box.URL}), boxOf(config.Box{Address: "http://127.0.0.1:1"})
			if c.silent {
				box.Close()
			}
			s := Server{PeerSet: boxes(pool, other), Logger: slog.New(slog.DiscardHandler)}
			waitsFor(time.Second).on(&s)
			r := forwardRequest(t, http.MethodPost, "/v1/messages", []byte(`{}`))
			brought := &relayTurn{here: true, front: true, reaches: map[string]bool{pool.forFront().Pin: true}, came: time.Now().Add(-relay.AskFor())}
			r = r.WithContext(context.WithValue(r.Context(), relayTurnKey{}, brought))
			key := session.ScopedSessionKey("claude", "s")
			other.delegations.set(key, time.Now(), warmSessionIdleTTL(), "b", "other") // from before
			if lives {
				pool.delegations.set(key, time.Now(), warmSessionIdleTTL(), "a", pool.name())
			}

			out := s.handTo(pool, r, "claude", "s", "/v1/messages", "", "a")
			if out.why != (accountSwitch{c.kind, c.why}) || out.silent != c.silent || (out.answer != nil) != (c.kind == switchNone) {
				t.Errorf("%s, the chat lives there %v: %+v; want %v %q, silent %v", name, lives, out, c.kind, c.why, c.silent)
			}
			reason := livesOnAnotherBox
			if !lives {
				reason = relay.ReasonPlaced
			}
			if head := out.answer; head != nil && (head.StatusCode != http.StatusMisdirectedRequest || head.Header.Get(relay.GoToHeader) != pool.forFront().Pin ||
				head.Header.Get(relay.ReasonHeader) != reason || head.Header.Get(subrouterAccountHeader) != "a") {
				t.Errorf("%s, the chat lives there %v: the front is told %d %v", name, lives, head.StatusCode, head.Header)
			}
			hold, held := pool.delegations.lookup(key, time.Now())
			if want := c.kind == switchNone || lives && c.kind == switchTransient; held != want || held && (hold.Account != "a" || hold.claim != 0) {
				t.Errorf("%s, the chat lived there %v: held %v %+v, want %v", name, lives, held, hold, want)
			}
			if other.delegations.active(key, time.Now()) {
				t.Errorf("%s: the chat is held on two boxes", name)
			}
		}
	}
}

// A rented machine asks with a client's token, and that one learns no account's name.
func TestAClientsTokenIsNotToldTheAccountOfAChatThatLivesElsewhere(t *testing.T) {
	for role, want := range map[accesstoken.Role]string{accesstoken.RoleMembership: "", accesstoken.RoleAdmin: "a"} {
		r := forwardRequest(t, http.MethodPost, "/v1/messages", []byte(`{}`))
		r = r.WithContext(context.WithValue(r.Context(), requestCallerKey{}, requestCaller{role: role}))
		if got := goTo(r, "pin", livesOnAnotherBox, "a").Header.Get(subrouterAccountHeader); got != want {
			t.Errorf("a token of the role %q is told the account %q, want %q", role, got, want)
		}
	}
}

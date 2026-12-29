package proxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// The supervisor and the deploy scripts go by ready, drain-status and drain, each through a door of its own. Whichever it is: a daemon
// is ready once it has started and while it does not drain, and one that has begun to end stays on its way out. A resume that came
// just then answered 200 once, and a leaving process called itself ready.
func TestEveryDoorTellsAndCommandsTheSameLifecycle(t *testing.T) {
	const caller = "uid=0 pid=4242"
	private, control := func(s Server) http.Handler { return s.Handler() }, func(s Server) http.Handler { return s.ControlHandler() }
	for name, door := range map[string]struct {
		open  func(Server) http.Handler
		from  string
		token string // the others ask for none
	}{
		"here":         {private, "127.0.0.1:52000", ""},
		"the tailnet":  {private, "100.64.10.3:51234", "Bearer admin-token"},
		"control.sock": {control, "control.sock " + caller, ""},
		"drain.sock":   {func(s Server) http.Handler { return s.DrainSocketHandler(func(*http.Request) string { return caller }) }, "@", ""},
	} {
		t.Run(name, func(t *testing.T) {
			starting, logs := errors.New("no scores yet"), &syncBuffer{}
			server := Server{Lifecycle: NewLifecycle(), AdminToken: "admin-token", Logger: slogJSON(logs), ReadyCheck: func() error { return starting }}
			command, public := door.open(server), server.PublicHandler()
			does := func(method, what string, code int, says ...string) {
				t.Helper()
				w := roleRequest(command, method, "http://127.0.0.1:31415/_subrouter/"+what, door.from, map[string]string{"Authorization": door.token})
				for _, want := range says {
					if !strings.Contains(strings.ReplaceAll(w.Body.String(), " ", ""), want) {
						t.Errorf("%s says %s, want %s", what, w.Body, want)
					}
				}
				if w.Code != code {
					t.Errorf("%s %s is answered %d %s, want %d", method, what, w.Code, w.Body, code)
				}
			}
			ready := func(when string, want int) string {
				t.Helper()
				w := roleRequest(public, http.MethodGet, "/_subrouter/ready", publicRemote, nil)
				if w.Code != want {
					t.Errorf("%s ready is %d %s, want %d", when, w.Code, w.Body, want)
				}
				return w.Body.String()
			}
			if said := ready("while it starts,", http.StatusServiceUnavailable); !strings.Contains(said, `"startup_ready": false`) {
				t.Errorf("ops/deploy waits for a daemon that starts by its startup_ready, and it says %s", said)
			}
			starting = nil
			ready("once it has started,", http.StatusOK)
			does(http.MethodGet, "drain", http.StatusMethodNotAllowed)
			ready("after a question,", http.StatusOK)
			does(http.MethodPost, "drain", http.StatusOK, `"draining":true`)
			ready("while it drains,", http.StatusServiceUnavailable)
			does(http.MethodGet, "drain-status", http.StatusOK, `"draining":true`, `"shutting_down":false`, `"active_websocket_turns":0`, `"active_proxy_requests":0`)
			does(http.MethodPost, "resume", http.StatusOK, `"draining":false`)
			ready("after a resume,", http.StatusOK)
			server.Lifecycle.BeginShutdown()
			does(http.MethodPost, "resume", http.StatusConflict)
			does(http.MethodGet, "drain-status", http.StatusOK, `"draining":true`, `"shutting_down":true`)
			ready("while it ends,", http.StatusServiceUnavailable)
			if said := logs.String(); !strings.Contains(said, `"action":"drain"`) || strings.HasSuffix(name, ".sock") && strings.Count(said, caller) < 2 {
				t.Errorf("the log does not say who drained it, and who took that back:\n%s", said)
			}
		})
	}
}

// However a resume falls into the first moment of a shutdown, a process that says that it ends also says that it drains. The two were
// two steps once, and a resume got between them.
func TestShutdownDrainSurvivesAConcurrentResume(t *testing.T) {
	for i := range 200 {
		lifecycle, stop, spinning, done := NewLifecycle(), make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			close(spinning)
			for {
				select {
				case <-stop:
					return
				default:
					_ = lifecycle.Resume()
				}
			}
		}()
		<-spinning
		lifecycle.BeginShutdown()
		close(stop)
		if <-done; !lifecycle.Draining() {
			t.Fatalf("at the %dth time a resume undid the drain of a shutdown", i)
		}
	}
}

// A daemon that drains takes no new chat, and serves those that it has, also one whose turn is under way (README).
func TestDrainRejectsNewProxySessionsButAllowsExistingSessions(t *testing.T) {
	server := Server{
		Upstream:       okUpstream(t),
		Accounts:       []accounts.Account{{ID: "account@example.com", AuthMode: accounts.AuthModeOAuth, Token: "token"}},
		Sessions:       newSessionStore(t),
		Scheduler:      selectacct.NewScheduler(nil),
		ActiveSessions: NewActiveSessions(),
		Lifecycle:      NewLifecycle(),
		MaxBodyBytes:   1024,
	}
	server.Lifecycle.Drain()
	if _, err := server.Sessions.Put("codex", "placed", "account@example.com", ""); err != nil {
		t.Fatal(err)
	}
	defer server.ActiveSessions.Begin("codex", "active")()
	handler := server.Handler()
	for chat, want := range map[string]int{"new": http.StatusServiceUnavailable, "placed": http.StatusOK, "active": http.StatusOK} {
		r, w := requestFromHere(http.MethodPost, "/v1/responses", strings.NewReader(`{}`)), httptest.NewRecorder()
		r.Header.Set("X-Subrouter-Session", chat)
		if handler.ServeHTTP(w, r); w.Code != want {
			t.Errorf("a turn of the chat %q is answered %d %s, want %d", chat, w.Code, w.Body, want)
		}
	}
}

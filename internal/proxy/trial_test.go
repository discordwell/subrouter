package proxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/relay"
)

// madeUpTurn is what a daemon does with one turn, and what others do.
type madeUpTurn func(w http.ResponseWriter, r *http.Request)

// aProvider answers after wait with status and content, or never.
func aProvider(wait time.Duration, status int, content io.Reader) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(wait):
		}
		if status == 0 {
			return nil, errors.New("connection reset by peer")
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(content), Request: r}, nil
	})
}

// asks has a provider answer the turn, and passes that on as the daemon does.
func asks(wait time.Duration, status int, content string) madeUpTurn {
	return func(w http.ResponseWriter, r *http.Request) {
		passesOn(w, r, aProvider(wait, status, strings.NewReader(content)))
	}
}

func passesOn(w http.ResponseWriter, r *http.Request, provider http.RoundTripper) {
	response, err := watched(r.Context(), provider).RoundTrip(r)
	if err != nil {
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	first := make([]byte, 1) // some answers are held until their first content
	_, _ = io.ReadFull(response.Body, first)
	markUpstreamResponse(r.Context(), true)
	w.WriteHeader(response.StatusCode)
	if _, err := io.Copy(w, response.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func refuses(status int, reason string) madeUpTurn {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(subrouterReasonHeader, reason)
		w.WriteHeader(status)
	}
}

// boxAnswers has another box answer after wait, or say nothing until the front gives up on it.
func boxAnswers(wait time.Duration, takes bool) madeUpTurn {
	return func(w http.ResponseWriter, r *http.Request) {
		front := (Server{}).NewFront(r.Context())
		front.Asks(r, "box")
		time.Sleep(wait)
		if !takes {
			front.Held(r)
			http.Error(w, "the box that has this session cannot be reached", http.StatusServiceUnavailable)
			return
		}
		front.Stamp(r, "box", w.Header())
		w.WriteHeader(http.StatusOK)
	}
}

// sendsOn tells the front of another machine which box answers the turn. Counted as a wrong request, a burst of these would have taken
// a good build back (2026-12-29: 68 of the first 198 turns after an update).
func sendsOn(w http.ResponseWriter, r *http.Request) {
	writeResponse(w, goTo(r, "pin", relay.ReasonPlaced, ""))
}

// noBoxHasRoom is what a machine says that has no account of its own, once its boxes have said no.
func noBoxHasRoom(w http.ResponseWriter, r *http.Request) {
	(Server{}).NewFront(r.Context()).Held(r)
	refuses(http.StatusServiceUnavailable, relay.ReasonNoAccount)(w, r)
}

// onASocket is a turn on a Codex socket: whether it is answered, and why the socket ends then, by which side of it.
func onASocket(answers, client bool, ends error) madeUpTurn {
	return func(w http.ResponseWriter, r *http.Request) {
		markWebSocketUpgraded(r.Context())
		gate := newWebSocketTurnGate(Server{Lifecycle: NewLifecycle()}, r)
		defer gate.releaseAll()
		if answers {
			time.Sleep(12 * time.Second) // it is open for a while
		}
		gate.admit()
		gate.passesOn()
		if answers {
			time.Sleep(12 * time.Second) // the model thinks
			gate.answered()
			gate.finish(turnServed)()
		}
		gate.endedBy(client, ends)
	}
}

// onASocketHears is a turn on a Codex socket whose answer is only this, after a word that it has begun.
func onASocketHears(event string) madeUpTurn {
	return func(w http.ResponseWriter, r *http.Request) {
		markWebSocketUpgraded(r.Context())
		gate := newWebSocketTurnGate(Server{Lifecycle: NewLifecycle()}, r)
		defer gate.releaseAll()
		gate.admit()
		gate.passesOn()
		gate.answered()
		time.Sleep(time.Second)
		gate.finish(readCodexEvent(&webSocketMessage{body: []byte(event)}).became())()
		gate.endedBy(true, io.EOF)
	}
}

// The table of docs/upgrades.md (Worker upgrade): each cause that a new build's turns can go wrong by, whose doing it is, and what a supervisor decides
// and a person reads. Rules that asked only whether turns ended well took good builds back for a slow box, a silent provider and a
// chat whose account was gone, and kept one under which each turn of Codex broke (2026-12-29).
func TestWhatABuildIsJudgedBy(t *testing.T) {
	const claude, codex = "/v1/messages", "/backend-api/codex/responses"
	const hang = 24 * time.Hour
	serves := asks(200*time.Millisecond, http.StatusOK, "hi")
	served, burst := []string{"a", "b", "c", "d"}, []string{"u", "v", "w", "x", "y"}
	type worker struct {
		path    string
		callers []string // each with a turn every few seconds
		turn    madeUpTurn
		login   string
		alone   map[string]madeUpTurn // how the turns of some callers go
		later   madeUpTurn            // and all of them after a minute
	}
	before := []worker{{callers: served}}
	fails := func(callers, of string) string {
		return `^it fails ` + callers + ` of ` + of + ` callers who had been served \(it answered \d+ turns, `
	}
	const nobody = "nothing shows yet: "
	for name, row := range map[string]struct {
		before, now []worker // nil before is whoever is in served
		unsaid      bool     // the build before says nothing of its callers
		gone        bool     // a person takes an account away
		lasted      time.Duration
		want        string // "" for a build that serves and stays, else what a person reads
	}{
		// What the build does itself.
		"it refuses everybody":                    {now: []worker{{callers: served, turn: refuses(503, "")}}, want: fails("4", "4") + `refused \d+ itself\)$`},
		"it takes nobody's login any more":        {now: []worker{{callers: served, turn: refuses(401, "")}}, want: fails("4", "4") + `turned \d+ away at the door\)$`},
		"it finds no account for anybody":         {now: []worker{{callers: served, turn: refuses(503, relay.ReasonNoAccount)}}, want: fails("4", "4") + `knew no account for \d+\)$`},
		"it is slow":                              {now: []worker{{callers: served, turn: after(15*time.Second, serves)}}, want: fails("4", "4") + `kept \d+ waiting itself for 10 seconds\)$`},
		"it never answers":                        {now: []worker{{callers: served, turn: after(hang, serves)}}, want: fails("4", "4") + `kept \d+ waiting`},
		"it keeps the answer back":                {now: []worker{{callers: served, turn: keepsBack}}, want: fails("4", "4") + `kept \d+ waiting`},
		"it asks again and again for what it had": {now: []worker{{callers: served, turn: asksAgainAndAgain}}, want: fails("4", "4") + `kept \d+ waiting`},
		"it breaks its answers off":               {now: []worker{{callers: served, turn: endsMidAnswer}}, want: fails("4", "4") + `broke \d+ off\)$`},
		"it spoils what it passes on":             {now: []worker{{callers: served, turn: asks(time.Second, 400, "wrong")}}, want: `^nobody gets an answer, and 4 callers fare alike \(it answered 0 turns and failed none itself; besides, \d+ (was|were) refused as a wrong request\)$`},
		"it refuses everybody after a while":      {now: []worker{{callers: served, turn: serves, later: refuses(503, "")}}, want: fails("4", "4") + `refused \d+ itself\)$`},
		"it refuses new chats, and no other came": {now: []worker{{callers: []string{"x", "y", "z"}, turn: refuses(503, "")}}, want: `^nobody gets an answer, and 3 callers fare alike`},
		"it refuses new chats, and serves the warm": {now: []worker{{callers: served}, {callers: []string{"u", "v", "w", "x", "y"}, turn: refuses(503, "")}},
			want: `^it fails 5 of 5 new chats \(it answered \d+ turns, refused \d+ itself\)$`},
		"it refuses Codex alone": {before: []worker{{callers: served}, {path: codex, callers: []string{"e", "f"}}},
			now: []worker{{callers: served}, {path: codex, callers: []string{"e", "f"}, turn: refuses(503, "")}}, want: `^it fails 2 of 2 callers who had been served at /backend-api/codex/responses`},
		"it closes the socket under each turn of Codex": {before: []worker{{callers: served}, {path: codex, callers: []string{"e"}, turn: onASocket(true, true, io.EOF)}},
			now: []worker{{callers: served}, {path: codex, callers: []string{"e"}, turn: onASocket(false, true, nil)}}, want: `^it fails 1 of 1 callers who had been served at /backend-api/codex/responses .* broke \d+ off\)$`},
		"it lets go of each socket": {before: []worker{{path: codex, callers: []string{"e"}, turn: onASocket(true, true, io.EOF)}},
			now: []worker{{path: codex, callers: []string{"e"}, turn: func(_ http.ResponseWriter, r *http.Request) { markWebSocketUpgraded(r.Context()) }}}, want: fails("1", "1") + `broke \d+ off\)$`},
		"it spoils each turn of Codex on its socket": {before: []worker{{path: codex, callers: served, turn: onASocket(true, true, io.EOF)}},
			now:  []worker{{path: codex, callers: served, turn: onASocketHears(`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"Invalid JSON."}}`)}},
			want: `^nobody gets an answer, and 4 callers fare alike .* besides, \d+ (was|were) refused as a wrong request\)$`},
		"two callers a night, and it refuses the one who comes": {before: []worker{{callers: []string{"a", "b"}}},
			now: []worker{{callers: []string{"a"}, turn: refuses(503, "")}}, want: fails("1", "1")},
		"the first of its kind, and it refuses everybody": {unsaid: true, now: []worker{{callers: served, turn: refuses(503, "")}}, want: `^nobody gets an answer, and 4 callers fare alike`},
		"the first of its kind, and it is slow":           {unsaid: true, now: []worker{{callers: served, turn: after(15*time.Second, serves)}}, want: `^nobody gets an answer, and 4 callers fare alike`},

		// What somebody else does.
		"a provider is slow":                                            {now: []worker{{callers: served, turn: asks(12*time.Second, 200, "hi")}}},
		"a provider thinks before its content":                          {now: []worker{{callers: served, turn: thinks}}},
		"a provider renews a login slowly":                              {now: []worker{{callers: served, turn: renewsFirst}}},
		"a provider uses a saved reset slowly":                          {now: []worker{{callers: served, turn: waitsForAClaim}}},
		"a provider is silent":                                          {now: []worker{{callers: served, turn: asks(hang, 200, "")}}, want: nobody + `answered 0 turns and failed none itself; besides, \d+ got no answer`},
		"a provider says 429":                                           {now: []worker{{callers: served, turn: asks(time.Second, 429, "")}}, want: nobody},
		"a provider says 500":                                           {now: []worker{{callers: served, turn: asks(time.Second, 500, "")}}, want: nobody},
		"a provider takes no login":                                     {now: []worker{{callers: served, turn: asks(time.Second, 401, "")}}, want: nobody},
		"a provider hangs up":                                           {now: []worker{{callers: served, turn: asks(time.Second, 0, "")}}, want: nobody},
		"a provider breaks its answers off":                             {now: []worker{{callers: served, turn: providerBreaksOff}}, want: nobody},
		"a provider says no, and it waits":                              {now: []worker{{callers: served, turn: waitsAfterANo}}},
		"a box is slow":                                                 {now: []worker{{callers: served, turn: boxAnswers(12*time.Second, true)}}},
		"a box is stopped":                                              {now: []worker{{callers: served, turn: boxAnswers(25*time.Second, false)}}, want: nobody},
		"nobody has room":                                               {now: []worker{{callers: served, turn: refuses(503, relay.ReasonExhausted)}}, want: nobody},
		"an account is put off for a while":                             {now: []worker{{callers: served, turn: waitsIn(phaseAdmission)}}},
		"more turns come than an account takes":                         {now: []worker{{callers: served, turn: refuses(503, admissionReasonQueueFull)}}, want: nobody},
		"an account rests after a refusal":                              {now: []worker{{callers: served, turn: refuses(503, admissionReasonPaused)}}, want: nobody},
		"nobody here has room, and a box is slow to say whether it has": {now: []worker{{callers: served, turn: waitsIn(phaseAsking)}}},
		"a box is known to be away, and its chat waits":                 {now: []worker{{callers: served, turn: waitsForABox}}},
		"Codex leaves its socket under a turn":                          {before: []worker{{path: codex, callers: served, turn: onASocket(true, true, io.EOF)}}, now: []worker{{path: codex, callers: served, turn: onASocket(false, true, io.EOF)}}, want: nobody},
		"Codex works on sockets":                                        {before: []worker{{path: codex, callers: served, turn: onASocket(true, true, io.EOF)}}, now: []worker{{path: codex, callers: served, turn: onASocket(true, true, io.EOF)}}},
		"OpenAI closes the socket under each turn": {before: []worker{{path: codex, callers: served, turn: onASocket(true, true, io.EOF)}},
			now: []worker{{path: codex, callers: served, turn: onASocket(false, false, io.EOF)}}, want: nobody + `answered 0 turns and failed none itself; besides, \d+ got no answer`},
		"OpenAI refuses each turn on its socket": {before: []worker{{path: codex, callers: served, turn: onASocket(true, true, io.EOF)}},
			now: []worker{{path: codex, callers: served, turn: onASocketHears(`{"type":"error","error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)}}, want: nobody + `answered 0 turns and failed none itself; besides, \d+ got no answer`},
		"strangers ask":                         {now: []worker{{callers: served}, {login: "guessed", callers: []string{"s", "t", "u", "v", "w"}, turn: refuses(401, "")}}},
		"strangers ask, and nobody else":        {now: []worker{{login: "guessed", callers: []string{"s", "t", "u", "v", "w"}, turn: refuses(401, "")}}, want: nobody + `was asked for nothing; besides, \d+ came from strangers`},
		"one client loops on a wrong request":   {now: []worker{{callers: []string{"a"}, turn: asks(time.Second, 400, "")}}, want: nobody},
		"a pinned chat whose account is gone":   {before: []worker{{callers: served, alone: map[string]madeUpTurn{"a": refuses(503, relay.ReasonNotHeld)}}}, now: []worker{{callers: []string{"a"}, turn: refuses(503, relay.ReasonNotHeld)}}, want: nobody},
		"a person takes the account of a chat":  {gone: true, now: []worker{{callers: []string{"a"}, turn: refuses(503, relay.ReasonNotHeld)}}, want: nobody},
		"one of two is failed as before":        {before: []worker{{callers: []string{"a", "b"}, alone: map[string]madeUpTurn{"a": refuses(503, "")}}}, now: []worker{{callers: []string{"a"}, turn: refuses(503, "")}}, want: nobody},
		"a path that was always answered 404":   {before: []worker{{callers: served}, {path: "/hello", callers: served, turn: refuses(404, "")}}, now: []worker{{callers: served}, {path: "/hello", callers: served, turn: refuses(404, "")}}},
		"another box answers each chat":         {now: []worker{{callers: served, turn: sendsOn}}, want: nobody + `answered 0 turns and failed none itself; besides, \d+ went on to another box$`},
		"nobody comes":                          {now: nil, want: nobody + `was asked for nothing$`},
		"the first of its kind, and strangers":  {unsaid: true, now: []worker{{login: "guessed", callers: []string{"s", "t", "u", "v", "w"}, turn: refuses(401, "")}}, want: nobody},
		"the first of its kind, on a slow box":  {unsaid: true, now: []worker{{callers: served, turn: boxAnswers(12*time.Second, true)}}},
		"the first of its kind, with two chats": {unsaid: true, now: []worker{{callers: []string{"a", "b"}, turn: refuses(503, "")}}, want: nobody + `answered 0 turns, refused \d+ itself$`},
		"it fails fewer than half":              {now: []worker{{callers: served, alone: map[string]madeUpTurn{"a": refuses(503, "")}}}, want: "too few: 1"},

		"a key has no money left":          {now: []worker{{callers: served, turn: asks(time.Second, 402, "")}}, want: nobody},
		"a key's plan has ended":           {now: []worker{{callers: served, turn: asks(time.Second, 412, "")}}, want: nobody},
		"a person ends the callers' token": {now: []worker{{callers: served, turn: tokenHasEnded(t)}}, want: nobody},

		// Bursts of new chats that undid good builds (2026-12-29).
		"new chats ask wrongly, and no other came":                 {now: []worker{{callers: burst, turn: asks(time.Second, 400, "")}}, want: nobody},
		"new chats send more at once than the memory takes":        {now: []worker{{callers: served}, {callers: burst, turn: refuses(503, bodyMemoryReason)}}},
		"nobody here has an account, and no box has room":          {now: []worker{{callers: served, turn: noBoxHasRoom}}, want: nobody},
		"the first of its kind, and at once new chats ask wrongly": {unsaid: true, lasted: 5 * time.Second, now: []worker{{callers: burst, turn: asks(time.Second, 400, "")}}, want: nobody},
		"the first of its kind, and it spoils what it passes on":   {unsaid: true, now: []worker{{callers: served, turn: asks(time.Second, 400, "")}}, want: `^nobody gets an answer, and 4 callers fare alike`},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// pageAfter is what a build says of itself after a hundred seconds in which these work.
				pageAfter := func(workers []worker) (page SettingsReport) {
					stats := NewTrafficStats(time.Now())
					handler := func(turn madeUpTurn) http.Handler {
						return NewLifecycle().TrackRequests(stats.trafficCounted(http.HandlerFunc(turn)))
					}
					ctx, over := context.WithCancel(t.Context())
					defer over()
					for _, w := range workers {
						if w.path == "" {
							w.path = claude
						}
						for _, chat := range w.callers {
							turn := w.turn
							if alone := w.alone[chat]; alone != nil {
								turn = alone
							} else if turn == nil {
								turn = serves
							}
							go func() {
								for began := time.Now(); ctx.Err() == nil; {
									if w.later != nil && time.Since(began) > time.Minute {
										turn = w.later
									}
									request := httptest.NewRequestWithContext(ctx, http.MethodPost, w.path, strings.NewReader("{}"))
									request.Header.Set("X-Claude-Code-Session-Id", chat)
									request.Header.Set("Authorization", w.login)
									func() {
										defer func() { _ = recover() }()
										handler(turn).ServeHTTP(httptest.NewRecorder(), request)
									}()
									select {
									case <-ctx.Done():
									case <-time.After(3 * time.Second):
									}
								}
							}()
						}
					}
					time.Sleep(100*time.Second + 500*time.Millisecond)
					raw, err := json.Marshal(SettingsReport{Callers: stats.Callers(), Logins: []string{"one", "two"}}) // another build may read it
					if err != nil || json.Unmarshal(raw, &page) != nil {
						t.Fatal(err)
					}
					over()
					time.Sleep(time.Hour)
					return page
				}
				if row.before == nil {
					row.before = before
				}
				was, is := pageAfter(row.before), pageAfter(row.now)
				if row.unsaid {
					was.Callers = nil
				}
				if row.gone {
					is.Logins = is.Logins[1:]
				}
				verdict := Judge(was, ServedBy(was.Callers, nil), is, cmp.Or(row.lasted, 100*time.Second))
				says := ""
				switch {
				case verdict.Fault != nil:
					says = verdict.Fault.Error()
				case !verdict.Serves:
					says = nobody + verdict.Says
				case verdict.Fails > 0:
					says = "too few: " + string(rune('0'+verdict.Fails))
				}
				if row.want == "" && says != "" || row.want != "" && (says == "" || !regexp.MustCompile(row.want).MatchString(says)) {
					t.Errorf("a person reads %q, want %q (it %s)", says, row.want, verdict.Says)
				}
			})
		})
	}
}

// tokenHasEnded has the gate of the daemon refuse a turn whose token a person has revoked.
func tokenHasEnded(t *testing.T) madeUpTurn {
	tokens := accesstoken.Store{Path: filepath.Join(t.TempDir(), "access-tokens.json")}
	secret, _, err := tokens.Mint("web", accesstoken.RoleMembership, time.Now().Add(30*24*time.Hour))
	if err == nil {
		_, err = tokens.Revoke("web")
	}
	if err != nil {
		t.Fatal(err)
	}
	s := Server{AccessTokens: accesstoken.NewChecker(tokens.Path, nil)}
	return func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+secret)
		r.Header.Set("X-Forwarded-For", "203.0.113.7")
		if _, in := s.proxyCaller(r); !in {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	}
}

func after(wait time.Duration, turn madeUpTurn) madeUpTurn {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(wait):
		case <-r.Context().Done():
		}
		turn(w, r)
	}
}

// keepsBack has the answer, and passes it on only later.
func keepsBack(w http.ResponseWriter, r *http.Request) {
	response, _ := watched(r.Context(), aProvider(time.Second, http.StatusOK, strings.NewReader("hi"))).RoundTrip(r)
	_, _ = io.Copy(io.Discard, response.Body)
	time.Sleep(12 * time.Second)
	w.WriteHeader(http.StatusOK)
}

func asksAgainAndAgain(w http.ResponseWriter, r *http.Request) {
	for range 3 { // two are thrown away
		_, _ = watched(r.Context(), aProvider(5*time.Second, http.StatusOK, strings.NewReader("hi"))).RoundTrip(r)
	}
	w.WriteHeader(http.StatusOK)
}

func endsMidAnswer(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, "an ans")
	panic(http.ErrAbortHandler)
}

func providerBreaksOff(w http.ResponseWriter, r *http.Request) {
	passesOn(w, r, aProvider(time.Second, http.StatusOK, io.MultiReader(bytes.NewReader([]byte("an ans")), iotest.ErrReader(errors.New("connection reset by peer")))))
}

type thinker struct{ thought bool }

func (m *thinker) Read(p []byte) (int, error) {
	if m.thought {
		return 0, io.EOF
	}
	time.Sleep(40 * time.Second)
	m.thought = true
	return copy(p, "hi"), nil
}

// thinks has the head at once and the first content after a while, until which the answer is held.
func thinks(w http.ResponseWriter, r *http.Request) {
	passesOn(w, r, aProvider(time.Second, http.StatusOK, &thinker{}))
}

func waitsAfterANo(w http.ResponseWriter, r *http.Request) {
	_, _ = watched(r.Context(), aProvider(time.Second, http.StatusTooManyRequests, strings.NewReader(""))).RoundTrip(r)
	sleepUnlessDone(r.Context(), 50*time.Second)
	passesOn(w, r, aProvider(time.Second, http.StatusOK, strings.NewReader("hi")))
}

// waitsForAClaim has the account of the turn get its week back by a claim that is under way.
func waitsForAClaim(w http.ResponseWriter, r *http.Request) {
	server, account := Server{AccountRef: &AccountRef{}}, login("one", accounts.ProviderCodex)
	claim := &autoResetClaim{deadline: time.Now().Add(time.Hour), done: make(chan struct{})}
	time.AfterFunc(20*time.Second, func() { close(claim.done) })
	server.AccountRef.sharedAutoResets().running = map[string]*autoResetClaim{autoResetKey(account): claim}
	server.autoResetWaitBeforeSend(r.Context(), account.Provider, account.ID)
	passesOn(w, r, aProvider(time.Second, http.StatusOK, strings.NewReader("hi")))
}

// renewsFirst has a provider renew the login of an account, whose answer begins at once and ends late.
func renewsFirst(w http.ResponseWriter, r *http.Request) {
	renewed := progressOf(r.Context()).errand()
	progressOf(r.Context()).errand()() // another one is there at once
	time.Sleep(time.Second)
	progressOf(r.Context()).asks(true)
	progressOf(r.Context()).asks(false)
	time.Sleep(20 * time.Second)
	renewed()
	passesOn(w, r, aProvider(time.Second, http.StatusOK, strings.NewReader("hi")))
}

func waitsIn(phase requestPhase) madeUpTurn {
	return func(w http.ResponseWriter, r *http.Request) {
		progressOf(r.Context()).at(phase, "one")
		time.Sleep(20 * time.Second)
		passesOn(w, r, aProvider(time.Second, http.StatusOK, strings.NewReader("hi")))
	}
}

func waitsForABox(w http.ResponseWriter, r *http.Request) {
	(Server{}).NewFront(r.Context()).Held(r)
	time.Sleep(20 * time.Second)
	passesOn(w, r, aProvider(time.Second, http.StatusOK, strings.NewReader("hi")))
}

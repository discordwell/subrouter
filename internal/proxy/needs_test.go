package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/relay"
)

var needsNow = time.Date(2026, 12, 27, 12, 0, 0, 0, time.Local)

func needsAt(d time.Duration) string { return needsNow.Add(d).UTC().Format(time.RFC3339) }

// needsRow is an account with that share of its week left, which rolls in roll.
func needsRow(id, provider string, left float64, roll time.Duration, extra string) string {
	window := map[string]string{"claude": "7d", "codex": "weekly"}[provider]
	return fmt.Sprintf(`{"id":%q,"provider":%q,"auth_mode":"oauth","auth_checked":true,"auth_valid":true,"auto_reset":{"mode":"real"},"windows":[{"Name":%q,"UsedPercent":%g,"LimitWindowSeconds":604800,"reset_at":%q}]%s}`,
		id, provider, window, 100-100*left, needsAt(roll), extra)
}

// needsReset is a saved reset, and what Anthropic says of the one that ends first.
func needsReset(kind string, in time.Duration, clock string) string {
	return fmt.Sprintf(`,"resets":[{"kind":%q,"count":1,"expires_at":%q,"expiry":"read","restarts_clock":%q}],"complimentary_reset":{"known":true,"available":true,"usable_now":true}`, kind, needsAt(in), clock)
}

// asked is what the needs ask of the person. Of a pool it is the command, since the rest
// is a time.
func asked(needs []Need) string {
	var out []string
	for _, need := range needs {
		if need.Kind == "pool" {
			_, need.Do, _ = strings.Cut(need.Do, " with ")
		}
		out = append(out, need.Kind+": "+need.Do)
	}
	return strings.Join(out, "\n")
}

func TestNeeds(t *testing.T) {
	const day = 24 * time.Hour
	const soon, minutes, low = ResetByHand - time.Minute, autoResetLastMinutes - time.Minute, poolLow / 2
	off := func(row string) string { return strings.Replace(row, `"mode":"real"`, `"mode":"off"`, 1) }
	with := func(row, field string) string { return strings.TrimSuffix(row, "}") + "," + field + "}" }
	refuses := func(reason string) string {
		return fmt.Sprintf(`"normalized":{"new_session":{"eligible":false,"reason":%q}}`, reason)
	}
	hindered := func(row, why string) string {
		return strings.Replace(row, `"usable_now":true`, `"usable_now":true,"not_usable_why":"`+why+`"`, 1)
	}
	week := func(in time.Duration) string { return needsReset("week", in, "measured_no") }
	codex := func(in time.Duration) string { return needsReset("codex_rate_limits", in, "assumed_yes") }
	ends := func(in time.Duration) string { return fmt.Sprintf(`,"login_ends_at":%q`, needsAt(in)) }
	claude := func(id string, left float64) string { return needsRow(id, "claude", left, 3*day, "") }
	refused := func(id, provider, why string) string {
		return fmt.Sprintf(`{"id":%q,"provider":%q,"auth_mode":"oauth","auth_checked":true,%s}`, id, provider, why)
	}
	worked := func(in time.Duration) string { return fmt.Sprintf(`,"login_worked_at":%q`, needsAt(in)) }
	const invalid = `"error":"Claude OAuth refresh failed: 400 Bad Request: invalid_grant"`
	for _, c := range []struct{ name, own, box, want string }{
		{"nothing is the matter", claude("a", .5), needsRow("b", "codex", .5, day, ""), ""},

		{"a reset the daemon did not claim", needsRow("a", "claude", .5, day, week(minutes)), "", "reset: sr claude reset a --expiring"},
		{"one it still has time for", needsRow("a", "claude", .5, day, week(autoResetExpiryLead)), "", ""},
		{"claims are off", off(needsRow("a", "claude", .5, 2*day, week(soon))), "", "reset: sr claude reset a --expiring"},
		{"a pin-only account", with(needsRow("a", "claude", .5, 2*day, week(soon)), refuses("pin_only")), "", "reset: sr claude reset a --expiring"},
		{"a kind that nobody knows", needsRow("a", "claude", .5, 2*day, needsReset("unknown", soon, "unknown")), "", "reset: sr claude reset a --expiring"},
		{"nothing is used", needsRow("a", "claude", 1, day, week(minutes)), "", ""},
		{"the roll comes first and is free", needsRow("a", "claude", .6, minutes/2, week(minutes)), "", ""},
		{"a claim would throw away more than it adds", needsRow("a", "codex", .5, 16*time.Hour, codex(minutes)), "", ""},
		{"a claim adds, though it restarts the week", needsRow("a", "codex", .1, 4*day, codex(minutes)), "", "reset: sr codex reset a --expiring"},
		{"a Codex account by its address", needsRow("codex-owner-1f", "codex", .1, 4*day, codex(minutes)+`,"label":"a@example.com"`), "", "reset: sr codex reset a@example.com --expiring"},
		{"one address and two accounts", needsRow("codex-owner-1f", "codex", .1, 4*day, codex(minutes)+`,"label":"a@example.com (workspace 1a)"`) + "," + needsRow("codex-owner-2e", "codex", .5, day, `,"label":"a@example.com (workspace 2b)"`), "", "reset: sr codex reset codex-owner-1f --expiring"},
		{"on a box", "", needsRow("b", "claude", .5, day, week(minutes)), "reset: sr claude reset b --expiring"},
		{"on two machines", needsRow("b", "claude", .5, day, ""), needsRow("b", "claude", .5, day, week(minutes)), "reset: sr claude reset b --server main --expiring"},
		{"here and there", needsRow("b", "claude", .5, day, week(minutes)), needsRow("b", "claude", .5, day, ""), "reset: sr claude reset b --server local --expiring"},
		{"another reset of the account goes first", hindered(needsRow("a", "claude", .5, day, week(minutes)), "next_grant_id: fable_0"), "", "reset: "},
		{"nobody can use it", hindered(needsRow("a", "claude", .5, day, week(minutes)), "paused; next_grant_id: none"), "", "reset: "},
		{"nobody can use it, and it ends in hours", hindered(off(needsRow("a", "claude", .5, 2*day, week(soon))), "paused"), "", ""},
		{"one that can be used comes before", hindered(needsRow("a", "claude", .5, day, week(minutes/2)), "paused") + "," + needsRow("b", "claude", .5, day, week(minutes)), "", "reset: sr claude reset b --expiring"},
		{"it was used a moment ago", with(needsRow("a", "claude", .5, day, week(minutes)), `"resets_from_claim":true`), "", ""},
		{"the first of two to end", needsRow("a", "claude", .5, day, week(minutes)) + "," + needsRow("b", "claude", .5, day, week(minutes/2)), "", "reset: sr claude reset b --expiring"},

		{"all are nearly empty", claude("a", low), claude("b", low), "pool: sr claude addr"},
		{"all of Codex are", needsRow("a", "codex", low, day, ""), needsRow("b", "codex", low, day, "") + "," + claude("c", .5), "pool: sr codex add"},
		{"one of them has room", claude("a", low), claude("b", 2*poolLow), ""},
		{"the only one is nearly empty", claude("a", low), "", ""},
		{"one has a reset that is claimed", claude("a", low), needsRow("b", "claude", low, 3*day, week(9*day)), ""},
		{"claims are off", claude("a", low), off(needsRow("b", "claude", low, 3*day, week(9*day))), "pool: sr claude reset b"},
		{"claims are off, and the reset cannot be used", claude("a", low), hindered(off(needsRow("b", "claude", low, 3*day, week(9*day))), "paused"), "pool: sr claude addr"},
		{"the daemon has a reset that it cannot use", claude("a", low), hindered(needsRow("b", "claude", low, 3*day, week(9*day)), "paused"), "pool: sr claude addr"},
		{"one is kept back for its owner", claude("a", low) + "," + claude("b", low), with(claude("c", .4), refuses("holdout")), "pool: sr claude addr"},
		{"one pays by use", claude("a", low), strings.Replace(claude("b", low), `"oauth"`, `"api_key"`, 1), ""},
		{"one was never read", claude("a", low), `{"id":"b","provider":"claude","auth_mode":"oauth"}`, ""},
		{"a five-hour limit stands as a spent week", claude("a", low), with(needsRow("b", "claude", 0, 3*day, ""), `"measured_windows":[{"Name":"7d","UsedPercent":50,"LimitWindowSeconds":604800}]`), ""},
		{"a box was never read", claude("a", low) + "," + claude("b", low), "null", ""},
		{"a box has no accounts", claude("a", low) + "," + claude("b", low), "", "pool: sr claude addr"},

		{"a login ends", needsRow("a", "claude", .5, day, ends(loginCall-time.Minute)), "", "login: sr claude addr a"},
		{"not yet", needsRow("a", "claude", .5, day, ends(loginCall+time.Hour)), "", ""},
		{"the first of three on a box", "", needsRow("a", "claude", .5, day, ends(loginCall)) + "," + needsRow("b", "claude", .5, day, ends(loginCall-day)), "login: sr claude addr b"},
		{"one that ended comes before one that ends", needsRow("a", "claude", .5, day, ends(day)) + "," + refused("b", "claude", invalid+worked(-time.Hour)), "", "login: sr claude addr b"},
		{"one that was given up comes last", refused("b", "claude", invalid+worked(-30*day)) + "," + needsRow("a", "claude", .5, day, ends(day)), "", "login: sr claude addr a"},
		{"nobody knows when it ended", refused("b", "claude", invalid) + "," + needsRow("a", "claude", .5, day, ends(day)), "", "login: sr claude addr a"},
		{"one was given up, and another ends in a week", refused("b", "claude", invalid+worked(-30*day)) + "," + needsRow("a", "claude", .5, day, ends(loginCall+day)), "", "login: sr claude addr b"},
		{"a turn was refused", with(claude("a", .5), `"login_unusable":"the provider answered 401 Unauthorized to a turn"`), "", "login: sr claude addr a"},
		{"the usage page was refused", with(needsRow("a@example.com", "codex", .5, day, ""), `"error":"usage fetch failed: 401 Unauthorized"`), "", "login: sr codex add a@example.com"},
		{"a one-year token of a box has run out", "", refused("b", "claude", `"error":"Claude profile \"b\" has no usable credential: setup token expired 2026-09-01"`), "login: sr claude add b && sr claude push b main"},
		{"it was revoked", needsRow("a", "claude", .5, day, fmt.Sprintf(`,"revoked_since":%q,"revoked_kind":"revoked"`, needsAt(-day))), "", "login: sr claude addr a"},
		{"a renewal without a verdict", refused("a", "claude", `"error":"Claude OAuth refresh failed: 503 Service Unavailable: invalid_grant"`), "", ""},
		{"a renewal that is put off", refused("a", "claude", `"error":"Claude OAuth refresh failed: 429 Too Many Requests: {}"`), "", ""},
		{"a Codex account of a box, by its address", "", refused("codex-owner-1f", "codex", `"label":"b@example.com (workspace 1a2b)","email":"codex-owner-1f","error":"token refresh failed (401): refresh_token_reused"`), "login: SUBROUTER_CODEX_SERVER=main sr codex add b@example.com"},
		{"the organization forbids it", needsRow("a", "claude", .5, day, fmt.Sprintf(`,"revoked_since":%q,"revoked_kind":"org_oauth_disallowed"`, needsAt(-day))), "", ""},
		{"the provider holds the account", refused("a", "claude", `"error":"Claude OAuth refresh failed: 403 Forbidden: account_on_hold"`+ends(day)), "", ""},
		{"the person's own Codex login", refused("a@example.com", "codex", `"login_unusable":"401 Unauthorized","not_serving_reason":"personal-login"`), "", ""},
		{"a login's file that may not be read", refused("a@example.com", "codex", `"error":"the login of a@example.com cannot be read from /x (permission denied)"`), "", ""},
	} {
		var own []AccountUsageStatus
		if err := json.Unmarshal([]byte("["+c.own+"]"), &own); err != nil {
			t.Fatal(c.name, err)
		}
		box := PeerUsageView{Name: "main", AsOf: needsAt(0), Accounts: json.RawMessage("[" + c.box + "]")}
		if c.box == "null" {
			box.Accounts = nil
		}
		needs := needsOf(own, []PeerUsageView{box}, needsNow)
		if got := asked(needs); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	for need, begins := range map[Need]string{{Do: "sr claude addr a", Words: "its login ends"}: "sr claude addr a", {Words: "a reset is lost"}: "a reset"} {
		if line := need.Line(); !strings.HasPrefix(line, begins) {
			t.Errorf("%q does not begin with what to do", line)
		}
	}
}

// Whether a kind of line needs a person is one word in a table: a kind that needs none is not shown, and hides no other.
func TestALineThatNeedsNobodyIsNotShown(t *testing.T) {
	const day = 24 * time.Hour
	lost := strings.Replace(needsRow("a", "claude", .5, day, needsReset("week", autoResetLastMinutes-time.Minute, "measured_no")), `"usable_now":true`, `"usable_now":true,"not_usable_why":"paused"`, 1)
	empty := needsRow("a", "claude", poolLow/2, day, "") + "," + needsRow("b", "claude", poolLow/2, day, "")
	given := fmt.Sprintf(`{"id":"a","provider":"claude","auth_mode":"oauth","auth_checked":true,"error":"invalid_grant","login_worked_at":%q}`, needsAt(-30*day))
	for kind, page := range map[string]string{"lost reset": lost, "pool": empty, "given-up login": given} {
		var rows []AccountUsageStatus
		if err := json.Unmarshal([]byte("["+page+"]"), &rows); err != nil {
			t.Fatal(err)
		}
		if shown := needsOf(rows, nil, needsNow); len(shown) != 1 {
			t.Errorf("%s: %v is shown, want its line", kind, shown)
		}
		was := needsPerson[kind]
		needsPerson[kind] = false
		if shown := needsOf(rows, nil, needsNow); len(shown) != 0 {
			t.Errorf("%s: %v is shown though it needs nobody", kind, shown)
		}
		needsPerson[kind] = was
	}
}

// The box fell silent, and its last page stays as it was while the clock goes on.
func TestANeedReadOffAnOldPageDoesNotMove(t *testing.T) {
	box := []PeerUsageView{{Name: "main", AsOf: needsAt(0), Accounts: json.RawMessage("[" + needsRow("a", "codex", 0, 2*time.Hour, "") + "," + needsRow("b", "codex", 0, 3*time.Hour, "") + "]")}}
	said := map[string]int{}
	for m := range 240 {
		needs := needsOf(nil, box, needsNow.Add(time.Duration(m)*time.Minute))
		said[fmt.Sprint(needs)]++
	}
	if len(said) != 2 || said["[]"] != 120 {
		t.Fatal(said)
	}
}

func TestABoxThatIsGoneIsANeed(t *testing.T) {
	const day = 24 * time.Hour
	box := func(name string, state relay.State, rows string) PeerUsageView {
		return PeerUsageView{Name: name, AsOf: needsAt(0), Accounts: json.RawMessage("[" + rows + "]"), State: state, Words: "no answer since 14:05"}
	}
	for name, c := range map[string]struct {
		main, other relay.State
		about       string
	}{
		"both answer":                        {relay.Answers, relay.Answers, ""},
		"one is away for a moment":           {relay.Trying, relay.Answers, ""},
		"one is down, and may come back":     {relay.Down, relay.Answers, ""},
		"this machine reaches nothing":       {relay.Offline, relay.Offline, ""},
		"one is gone":                        {relay.Gone, relay.Answers, "main"},
		"both are, and a provider is not":    {relay.Gone, relay.Gone, "main and other"},
		"the second, while the first is new": {relay.Trying, relay.Gone, "other"},
	} {
		about := ""
		for _, need := range needsOf(nil, []PeerUsageView{box("main", c.main, ""), box("other", c.other, "")}, needsNow) {
			if about += need.About; !strings.Contains(need.Line(), "14:05") {
				t.Errorf("%s: %q does not say since when", name, need.Line())
			}
		}
		if about != c.about {
			t.Errorf("%s: the person is to look at %q, want %q", name, about, c.about)
		}
	}
	// No command gets to its accounts, for all that its last page says.
	holds := needsRow("b", "claude", .5, 2*day, needsReset("week", autoResetLastMinutes-time.Minute, "measured_no")) +
		"," + needsRow("c", "claude", .5, 2*day, `,"login_unusable":"401 Unauthorized"`)
	for _, need := range needsOf(nil, []PeerUsageView{box("main", relay.Gone, holds)}, needsNow) {
		if strings.HasPrefix(need.Do, "sr ") || need.Kind == "login" {
			t.Errorf("%q cannot be done", need.Line())
		}
	}
}

// The front decides how a box stands. A page that did not come says only that the
// figures are old.
func TestAPageThatDoesNotComeCallsNoBoxDown(t *testing.T) {
	var slow atomic.Bool
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == remotePoolUsagePath && slow.Load() {
			http.Error(w, "", http.StatusGatewayTimeout)
			return
		}
		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(peer.Close)
	p := boxOf(config.Box{Address: peer.URL, Token: "peer-token", Pin: CertificateFingerprint(peer.Certificate().Raw)})
	s := Server{PeerSet: boxes(p), Logger: slog.New(slog.DiscardHandler)}
	s.Front = relay.NewFront(t.Context(), func() []*relay.Box { return []*relay.Box{p.forFront()} }, s.Logger)
	page := func() PeerUsageView {
		p.admin.mu.Lock()
		for path, entry := range p.admin.entries {
			entry.at, entry.tried = entry.at.Add(-time.Hour), entry.tried.Add(-time.Hour)
			p.admin.entries[path] = entry
		}
		p.admin.mu.Unlock()
		view := peerUsageViewOf(p, p.usageForDecision(time.Now().Add(5*time.Second)))
		view.State, view.Words = s.stands(p, view)
		return view
	}
	go s.Front.Run()
	for !p.forFront().Heard() {
		time.Sleep(10 * time.Millisecond)
	}
	if view := page(); !view.Reachable || view.Words != "" {
		t.Errorf("it answers: %+v", view)
	}
	slow.Store(true)
	if view := page(); view.Reachable || view.State != relay.Answers || view.Words == "" {
		t.Errorf("its page does not come: %+v", view)
	}
	peer.Listener.Close()
	peer.CloseClientConnections()
	for deadline := time.Now().Add(20 * time.Second); p.forFront().Silence().Began.IsZero() && time.Now().Before(deadline); {
		page() // which has the front look, or wait for a look that began while the box was there
		time.Sleep(10 * time.Millisecond)
	}
	if view := page(); view.State != relay.Trying {
		t.Errorf("it is away: %+v", view)
	}
}

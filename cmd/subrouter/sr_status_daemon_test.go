package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// No test of this package reads the machine's real daemon at 127.0.0.1:31415:
// it would put the owner's accounts in a test's output. By default the daemon
// here has no account and no box. A test that wants some brings its own.
func init() {
	fetchLocalDaemonUsage = noLocalDaemonUsage
	fetchLocalPeerView = noLocalPeerView
	fetchLocalNeeds = func(srRunner, context.Context) []proxy.Need { return nil }
	fetchChat = func(srRunner, context.Context, string) (proxy.ChatViews, bool, error) {
		return proxy.ChatViews{}, true, nil
	}
	fetchBudget = func(srRunner, context.Context) (proxy.BudgetReport, bool, error) {
		return proxy.BudgetReport{Routing: true, Judged: true}, true, nil
	}
	fetchSettings = func(srRunner, context.Context, bool) (proxy.SettingsReport, bool, error) {
		return proxy.SettingsReport{}, false, nil
	}
}

// realFetchBudget and realFetchChat are what init replaced.
var realFetchBudget, realFetchChat = fetchBudget, fetchChat

func noLocalDaemonUsage(srRunner, context.Context) ([]remoteServerUsageStatus, bool, error) {
	return []remoteServerUsageStatus{}, true, nil
}

func noLocalPeerView(srRunner, context.Context) ([]proxy.PeerUsageView, bool, error) {
	return nil, false, nil
}

// serveLocalDaemonUsage stands in for the daemon's page of its own accounts and
// counts the reads.
func serveLocalDaemonUsage(t *testing.T, statuses []remoteServerUsageStatus, available bool, err error) *int {
	t.Helper()
	calls := new(int)
	previous := fetchLocalDaemonUsage
	fetchLocalDaemonUsage = func(srRunner, context.Context) ([]remoteServerUsageStatus, bool, error) {
		*calls++
		return statuses, available, err
	}
	t.Cleanup(func() { fetchLocalDaemonUsage = previous })
	return calls
}

// serveLocalPeerView stands up this machine's daemon for its page of the boxes
// and points the CLI at it.
func serveLocalPeerView(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	daemon := httptest.NewServer(handler)
	t.Cleanup(daemon.Close)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon.URL+"/v1")
	useLocalPeerView(t)
}

func useLocalPeerView(t *testing.T) {
	t.Helper()
	previous, needs := fetchLocalPeerView, fetchLocalNeeds
	fetchLocalPeerView, fetchLocalNeeds = srRunner.fetchLocalPeerUsage, srRunner.daemonNeeds
	t.Cleanup(func() { fetchLocalPeerView, fetchLocalNeeds = previous, needs })
}

// peerViewHandler answers the page of the boxes with the given ones.
func peerViewHandler(t *testing.T, peers ...proxy.PeerUsageView) http.HandlerFunc {
	t.Helper()
	body, err := json.Marshal(proxy.PeersUsageStatus{Peers: peers})
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != proxy.PeersUsageStatusPath {
			t.Errorf("daemon path = %s, want %s", req.URL.Path, proxy.PeersUsageStatusPath)
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

// livePeer is a box that the daemon read just now.
func livePeer(t *testing.T, name string, statuses []remoteServerUsageStatus) proxy.PeerUsageView {
	t.Helper()
	return measuredPeer(t, name, statuses, true, time.Now())
}

func measuredPeer(t *testing.T, name string, statuses []remoteServerUsageStatus, reachable bool, at time.Time) proxy.PeerUsageView {
	t.Helper()
	body, err := json.Marshal(statuses)
	if err != nil {
		t.Fatal(err)
	}
	return proxy.PeerUsageView{Name: name, URL: "https://203.0.113.7:31416", Reachable: reachable,
		AsOf: at.UTC().Format(time.RFC3339), Accounts: body}
}

const hour, week = int64(3600), int64(7 * 24 * 3600)

func claudeWindows(fiveHourUsed, weekUsed float64) []accounts.UsageWindow {
	return []accounts.UsageWindow{
		{Name: "5h", UsedPercent: fiveHourUsed, LimitWindowSeconds: 5 * hour, ResetAfterSeconds: 2 * hour},
		{Name: "7d", UsedPercent: weekUsed, LimitWindowSeconds: week, ResetAfterSeconds: 3 * 24 * hour},
	}
}

func codexWindows(weekUsed float64) []accounts.UsageWindow {
	return []accounts.UsageWindow{
		{Name: "primary", UsedPercent: 10, LimitWindowSeconds: 5 * hour, ResetAfterSeconds: hour},
		{Name: "secondary", UsedPercent: weekUsed, LimitWindowSeconds: week, ResetAfterSeconds: 2 * 24 * hour},
	}
}

// codexRow is a Codex account as the daemon says it.
func codexRow(email string, active bool, shortUsed, weekUsed float64) remoteServerUsageStatus {
	windows := codexWindows(weekUsed)
	windows[0].UsedPercent = shortUsed
	return remoteServerUsageStatus{ID: email, Email: email, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Active: active, Windows: windows}
}

func fresh() *proxy.NormalizedUsage {
	return &proxy.NormalizedUsage{Fresh: true, Usable: true, Headroom: 0.5}
}

// daemonPages is this machine's daemon as recorded pages: what it answers on
// each of its two routes.
type daemonPages struct {
	own, boxes, ledger http.HandlerFunc
	mu                 sync.Mutex
	asked              []string
}

func (d *daemonPages) serve(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		d.mu.Lock()
		d.asked = append(d.asked, req.Method+" "+req.URL.RequestURI())
		d.mu.Unlock()
		if got := req.Header.Get("Authorization"); got != "" {
			t.Errorf("a read of the daemon carried a credential; loopback is the authority")
		}
		switch {
		case req.URL.Path == usageStatusRoute && d.own != nil:
			d.own(w, req)
		case req.URL.Path == proxy.PeersUsageStatusPath && d.boxes != nil:
			d.boxes(w, req)
		case req.URL.Path == proxy.AccountLedgerPath && d.ledger != nil:
			d.ledger(w, req)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL+"/v1")
	useRealDaemonReads(t)
}

func useRealDaemonReads(t *testing.T) {
	t.Helper()
	previous := fetchLocalDaemonUsage
	fetchLocalDaemonUsage = srRunner.localDaemonUsageStatuses
	t.Cleanup(func() { fetchLocalDaemonUsage = previous })
	useLocalPeerView(t)
}

// statusMachine is a scratch machine without a login of its own, on which any
// dial but to the daemon fails the test.
func statusMachine(t *testing.T) (srRunner, *bytes.Buffer) {
	t.Helper()
	sandboxHostConfig(t)
	t.Setenv("PATH", t.TempDir()) // no `security`, no `claude`
	t.Setenv("COLUMNS", "200")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		daemon, err := url.Parse(os.Getenv("SUBROUTER_LOCAL_BASE_URL")) // before the look at the test's end, which puts it back
		if t.Context().Err() != nil {
			return nil, errors.New("the test is over") // a read of the boxes that the command did not wait for
		}
		if err != nil || daemon.Host != address {
			t.Errorf("sr dialed %s, which is not this machine's daemon", address)
			return nil, errors.New("no network in this test")
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	var out bytes.Buffer
	return srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: readerThatFails{t}, out: &out, errOut: &out,
		client: &http.Client{Transport: transport}}, &out
}

// readerThatFails is a stdin that nothing may read: a prompt would.
type readerThatFails struct{ t *testing.T }

func (r readerThatFails) Read([]byte) (int, error) {
	r.t.Errorf("stdin was read: something prompted")
	return 0, errors.New("no stdin in this test")
}

func someAccounts() []remoteServerUsageStatus {
	return []remoteServerUsageStatus{
		{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Email: "w@example.com", Active: true,
			PlanType: "max 20x", Windows: claudeWindows(30, 40), Normalized: fresh()},
		// Stored under an opaque key. Its daemon knows it by its login.
		{ID: "codex-owner-abc", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "codex-owner-abc",
			Label: "c@example.com", PlanType: "pro", Windows: codexWindows(20), Normalized: fresh()},
	}
}

func boxAccounts() []remoteServerUsageStatus {
	return []remoteServerUsageStatus{{ID: "boxed", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth,
		PlanType: "max 20x", Windows: claudeWindows(10, 25), Normalized: fresh()}}
}

// The table, the JSON and the page of one account are the daemon's two pages.
// They ask nobody else, change nothing on this machine, and are the same in a
// shell whose macOS login has ended.
func TestStatusShowsWhatTheDaemonKnows(t *testing.T) {
	for _, shell := range []string{"a login that works", "a login that has ended"} {
		t.Run(shell, func(t *testing.T) {
			runner, out := statusMachine(t)
			daemon := &daemonPages{own: plotRowsBody(t, someAccounts()...), boxes: plotPeersBody(t, livePeer(t, "box", boxAccounts()))}
			daemon.serve(t)
			if shell == "a login that has ended" {
				endedLoginSession(t, endedSupersetSession())
			}
			before := snapshotTree(t, os.Getenv("HOME"))

			if err := runner.run(t.Context(), []string{"status"}); err != nil {
				t.Fatalf("sr status: %v\n%s", err, out)
			}
			want := `Local (this machine)

Codex · Pro 200 · % left
Account        Week   5h  Rolls  Resets
─────────────  ────  ───  ─────  ───────
c@example.com   80%  90%  2d     unknown

Claude · Max 20x ($200) · % left
Account  Week   5h  Rolls  Resets  Status
───────  ────  ───  ─────  ──────  ──────
work      60%  70%  3d     ?       active

Server: box (https://203.0.113.7:31416)

Claude · Max 20x ($200) · % left
Account  Week   5h  Rolls  Resets
───────  ────  ───  ─────  ──────
boxed     75%  90%  3d     ?

Total: 1 Codex, 2 Claude profiles (3 accounts)
`
			assertPage(t, out.String(), want)
			if got := strings.Join(slices.Sorted(slices.Values(daemon.asked)), ", "); got != "GET /_subrouter/peers/usage-status, GET /_subrouter/peers/usage-status?snapshot=1, GET /_subrouter/usage-status" {
				t.Errorf("the daemon was asked %s", got)
			}

			out.Reset()
			if err := runner.run(t.Context(), []string{"status", "--json"}); err != nil {
				t.Fatalf("sr status --json: %v\n%s", err, out)
			}
			status, _ := decodeSRStatusJSON(t, out.String())
			if got := status.Providers["claude"].Accounts; len(got) != 1 || got[0].Label != "work" || got[0].State != srStatusStateActive || *got[0].WeeklyLeftPct != 60 {
				t.Errorf("claude accounts = %+v", got)
			}
			if got := status.Providers["codex"].Accounts; len(got) != 1 || got[0].ID != "codex-owner-abc" || got[0].Label != "c@example.com" {
				t.Errorf("codex accounts = %+v", got)
			}
			if after := snapshotTree(t, os.Getenv("HOME")); !maps.Equal(before, after) {
				t.Errorf("sr status changed the home folder:\nbefore %v\nafter %v", before, after)
			}
		})
	}
}

// assertPage compares a page with want, line by line, without the padding after
// a row's last cell.
func assertPage(t *testing.T, got, want string) {
	t.Helper()
	trim := func(text string) string {
		lines := strings.Split(text, "\n")
		for i, line := range lines {
			lines[i] = strings.TrimRight(line, " ")
		}
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}
	if trim(got) != trim(want) {
		t.Errorf("--- want\n%s\n--- got\n%s", trim(want), trim(got))
	}
}

// Without the daemon's page there is no table. The command says why in plain
// words and what to do, exits 1, starts nothing, and never shows old figures.
func TestStatusWithoutTheDaemonsPageSaysWhatToDo(t *testing.T) {
	page, last := usagePageBudget, lastFiguresBudget
	usagePageBudget, lastFiguresBudget = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { usagePageBudget, lastFiguresBudget = page, last })
	silent := func(_ http.ResponseWriter, req *http.Request) { <-req.Context().Done() }
	says := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, tc := range []struct {
		name  string
		own   http.HandlerFunc // nil: nothing listens
		wants []string
	}{
		{"no daemon", nil, []string{"no daemon is running on this machine (nothing answers at http://127.0.0.1:", "Start it with: sr daemon start"}},
		{"a daemon that does not answer", silent, []string{"did not answer in 100ms", "sr daemon logs"}},
		{"the stand-in while the daemon is down", says(503, `{"type":"error","error":{"type":"api_error","message":"subrouter standby: the local daemon is down, and the stand-in serves only /_subrouter/health."}}`),
			[]string{"503 Service Unavailable: subrouter standby: the local daemon is down"}},
		{"a relay, which has no accounts", says(404, "this is a relay; ask a box\n"), []string{"404 Not Found: this is a relay; ask a box"}},
		{"a daemon from before the page", says(404, "404 page not found\n"), []string{"older build"}},
		{"an answer that is no page", says(200, `{"a":1}`), []string{"its answer did not decode"}},
	} {
		for _, args := range [][]string{{"status"}, {"status", "--json"}, {"status", "work"}, {}} {
			t.Run(tc.name+": sr "+strings.Join(args, " "), func(t *testing.T) {
				runner, out := statusMachine(t)
				t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
				boxesHere(t, config.Box{Name: "home", Address: "https://203.0.113.7:31415", AdminToken: "box-token"})
				if tc.own == nil {
					t.Setenv("SUBROUTER_LOCAL_BASE_URL", deadServerURL+"/v1")
					useRealDaemonReads(t)
				} else {
					(&daemonPages{own: tc.own}).serve(t)
				}
				err := runner.run(t.Context(), args)
				if err == nil {
					t.Fatalf("succeeded with:\n%s", out)
				}
				for _, want := range tc.wants {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the message lacks %q: %v", want, err)
					}
				}
				if out.Len() != 0 {
					t.Errorf("printed a page all the same:\n%s", out)
				}
			})
		}
	}
}

// An account's row says to sign in again when the provider refused its login, and not because a file that cannot be read lies
// in a folder with the digits of such a refusal in its name.
func TestDigitsInAPathDoNotAskForANewLogin(t *testing.T) {
	page := func(failure string) string {
		runner, out := statusMachine(t)
		rows := someAccounts()
		rows[0].Windows, rows[0].Normalized, rows[0].Error = nil, nil, failure
		(&daemonPages{own: plotRowsBody(t, rows...)}).serve(t)
		if err := runner.run(t.Context(), []string{"status"}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	lies := func(digits string) string {
		return strings.ReplaceAll(page("the Claude profile list /tmp/e-"+digits+"/claude.json cannot be read (unexpected end of JSON input)"), digits, "")
	}
	for _, digits := range []string{"724013", "724293"} {
		if got, want := lies(digits), lies("725553"); got != want {
			t.Errorf("a folder named e-%s changes the page:\n%s\nwithout it:\n%s", digits, got, want)
		}
	}
	for _, refusal := range []string{"usage fetch failed: 401 Unauthorized", "usage returned HTTP 401", `the provider said {"code":401}`} {
		if got := page(refusal); !strings.Contains(got, "sr claude addr work") {
			t.Errorf("%q does not say how to sign in again:\n%s", refusal, got)
		}
	}
}

// A box holds two Codex logins that it does not serve. Whoever looks at it from here reads why, and the command that signs in
// for the box: `sr codex migrate-isolation` signs in the accounts of the machine that runs it.
func TestABoxsUnservedLoginsAreRepairedOnTheBox(t *testing.T) {
	unserved := func() (rows []remoteServerUsageStatus) {
		for _, email := range []string{"one@example.com", "two@example.com"} {
			row := codexRow(email, false, 0, 0)
			row.Windows, row.NotServingReason, row.Error = nil, accounts.CodexRefusalLegacy, (&accounts.CodexUnisolatedCredentialError{}).Error()
			rows = append(rows, row)
		}
		return rows
	}
	reads := func(what, page, box string) {
		t.Helper()
		for _, want := range []string{"one@example.com does not serve", "two@example.com does not serve", "SUBROUTER_CODEX_SERVER=" + box + " "} {
			if !strings.Contains(page, want) {
				t.Errorf("%s lacks %q:\n%s", what, want, page)
			}
		}
		if strings.Contains(page, "migrate-isolation") {
			t.Errorf("%s names a command that repairs this machine's own accounts:\n%s", what, page)
		}
	}
	runner, out := statusMachine(t)
	(&daemonPages{own: plotRowsBody(t, someAccounts()...), boxes: plotPeersBody(t, livePeer(t, "box", unserved()))}).serve(t)
	if err := runner.run(t.Context(), []string{"status"}); err != nil {
		t.Fatal(err)
	}
	reads("sr status", out.String(), "box")
}

// An update puts the command in place seconds before its daemon. Until then the build before it answers: it has no word on
// what an account takes, and no page of a chat. `sr daemon restart` ends the supervisor in the middle of the update, so
// nothing tells anybody to run it.
func TestAnOlderDaemonIsNoReasonToRestartIt(t *testing.T) {
	runner, out := statusMachine(t)
	(&daemonPages{}).serve(t)
	previousBudget, previousChat := fetchBudget, fetchChat
	t.Cleanup(func() { fetchBudget, fetchChat = previousBudget, previousChat })
	fetchBudget = func(srRunner, context.Context) (proxy.BudgetReport, bool, error) {
		return proxy.BudgetReport{}, true, nil
	}
	fetchChat = realFetchChat
	for _, args := range [][]string{{"status"}, {"status", "--why"}, {"status", "0b1c2d3e"}, {"codex", "first"}, {"claude", "first"}} {
		if err := runner.run(t.Context(), args); err == nil || strings.Contains(err.Error(), "restart") {
			t.Errorf("sr %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// A box's daemon listens on its tailnet address alone (bootstrap.sh). Whoever
// asks on the box itself is shown what it knows all the same, and reads that no
// daemon runs only when none does.
func TestStatusOnABoxShowsWhatItsDaemonKnows(t *testing.T) {
	const chat = "0b1c2d3e-0000-4000-8000-000000000001"
	runner, out := statusMachine(t)
	useRealDaemonReads(t)
	previousEtc, previousHome, previousBudget, previousChat := systemdEtcDir, systemdServiceHome, fetchBudget, fetchChat
	t.Cleanup(func() {
		systemdEtcDir, systemdServiceHome, fetchBudget, fetchChat = previousEtc, previousHome, previousBudget, previousChat
	})
	systemdEtcDir, systemdServiceHome, fetchBudget, fetchChat = t.TempDir(), claudeSocketTestDir(t), realFetchBudget, realFetchChat
	t.Setenv("SUBROUTER_STATE_DIR", "")
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "")
	runner.client = &http.Client{Transport: &http.Transport{DialContext: func(_ context.Context, network, _ string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
	}}}
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Put("claude", chat, "work", ""); err != nil {
		t.Fatal(err)
	}
	daemon := proxy.Server{Lifecycle: proxy.NewLifecycle(), Sessions: sessions,
		Accounts: []accounts.Account{{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}}}
	socket := keepControlSock(filepath.Join(systemdServiceHome, controlSockName), func() error { return nil }, daemon.ControlHandler(), nil, slog.New(slog.DiscardHandler))
	for deadline := time.Now().Add(20 * time.Second); !unixAnswers(socket.path); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the box's daemon serves no socket")
		}
	}
	for _, question := range []struct {
		args  []string
		names string
	}{{[]string{"status"}, "work"}, {[]string{"status", "--json"}, `"work"`}, {[]string{"status", "work"}, "work"}, {[]string{"status", chat}, "on work"}, {[]string{"status", "--why"}, ""}} {
		out.Reset()
		if err := runner.run(t.Context(), question.args); err != nil || !strings.Contains(out.String(), question.names) {
			t.Errorf("sr %s on a box: %v\n%s", strings.Join(question.args, " "), err, out)
		}
	}
	socket.close()
	if err := runner.run(t.Context(), []string{"status"}); err == nil || !strings.Contains(err.Error(), "no daemon is running") {
		t.Errorf("sr status on a box whose daemon is down: %v", err)
	}
}

// A daemon that is still reading its accounts gives its last figures, and the
// page says so and how old they are.
func TestStatusSaysThatFiguresAreTheLastOnes(t *testing.T) {
	runner, out := statusMachine(t)
	old := someAccounts()
	old[0].UsageFetchedAt, old[1].UsageFetchedAt = time.Now().Add(-12*time.Minute-time.Second), time.Now().Add(-3*time.Minute)
	last := plotRowsBody(t, old...)
	(&daemonPages{own: func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("snapshot") != "1" {
			http.Error(w, "usage sweep in progress", http.StatusServiceUnavailable)
			return
		}
		last(w, req)
	}}).serve(t)
	if err := runner.run(t.Context(), []string{"status"}); err != nil {
		t.Fatalf("sr status: %v\n%s", err, out)
	}
	if !strings.HasPrefix(out.String(), "The daemon is still reading these accounts. These are its last figures, up to 12m old.\n") ||
		!strings.Contains(out.String(), "work") {
		t.Fatalf("the last figures are not said to be old:\n%s", out)
	}
}

// A row that the daemon could not read just now shows its last good figures. It
// is named under the table, for this machine and for a box alike. A row with no
// figures has none to doubt.
func TestStatusNamesTheRowsThatAreNotAFreshReading(t *testing.T) {
	runner, out := statusMachine(t)
	rows := someAccounts()
	rows[0].Normalized = &proxy.NormalizedUsage{Fresh: false}
	rows = append(rows, remoteServerUsageStatus{ID: "dead", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth,
		Error: "Claude OAuth refresh failed: invalid_grant", Normalized: &proxy.NormalizedUsage{}})
	boxed := boxAccounts()
	boxed[0].SweepCut = true
	(&daemonPages{own: plotRowsBody(t, rows...), boxes: plotPeersBody(t, livePeer(t, "box", boxed))}).serve(t)
	if err := runner.run(t.Context(), []string{"status"}); err != nil {
		t.Fatalf("sr status: %v\n%s", err, out)
	}
	for _, name := range []string{"work", "boxed"} {
		if !strings.Contains(out.String(), "these show its last good one, up to 15 min old): "+name+"\n") {
			t.Errorf("%s is not named as an old reading:\n%s", name, out)
		}
	}
}

// The daemon keeps an account out with a mark that stands among its meters as a
// spent one. The table shows the meters as they were read, and a login that no
// longer works as that.
func TestStatusShowsMetersAndNotMarks(t *testing.T) {
	runner, out := statusMachine(t)
	mark := func(name string) accounts.UsageWindow {
		return accounts.UsageWindow{Name: name, UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 3600, ResetAfterSeconds: 3600}
	}
	measured := []accounts.UsageWindow{{Name: "5h", UsedPercent: 100, LimitWindowSeconds: 5 * 3600}, {Name: "7d", UsedPercent: 30, LimitWindowSeconds: 7 * 24 * 3600}}
	rows := []remoteServerUsageStatus{
		{ID: "work", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Normalized: fresh(), LoginUnusable: "the provider answered 401 Unauthorized to a turn",
			Windows: append(claudeWindows(10, 20), mark("oauth-apps-weekly")), MeasuredWindows: claudeWindows(10, 20)},
		{ID: "codex-1", Email: "bob@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Normalized: fresh(),
			Windows: append(measured, mark("request-limit")), MeasuredWindows: measured},
		{ID: "codex-2", Email: "carol@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Normalized: fresh(),
			Windows: []accounts.UsageWindow{mark("request-limit")}, MeasuredWindows: []accounts.UsageWindow{}},
	}
	(&daemonPages{own: plotRowsBody(t, rows...)}).serve(t)
	if err := runner.run(t.Context(), []string{"status"}); err != nil {
		t.Fatalf("sr status: %v\n%s", err, out)
	}
	for _, want := range []string{
		`(?m)^bob@example\.com +70% +0% .*5h out *$`,
		`(?m)^carol@example\.com +unknown *$`,
		`(?m)^work .* error *$`,
		`work \[claude\]: the provider answered 401 Unauthorized to a turn \(re-auth with: sr claude addr work\)`,
	} {
		if !regexp.MustCompile(want).MatchString(out.String()) {
			t.Errorf("no line %s in:\n%s", want, out)
		}
	}
	if strings.Contains(out.String(), "Fable") {
		t.Errorf("a mark is shown as a meter:\n%s", out)
	}
}

// The daemon reaches a box over its own link, with Tailscale off too. A box
// that it did not get is named, with the reason, and never costs the rest.
func TestStatusNamesEachBoxThatTheDaemonDidNotGet(t *testing.T) {
	const at = "https://203.0.113.7:31416"
	named := livePeer(t, "203.0.113.7:31416", boxAccounts())
	unread := proxy.PeerUsageView{Name: "box", URL: at, Error: "read tcp: reset on /t/srt_secret/usage"}
	lastGood := measuredPeer(t, "box", boxAccounts(), false, time.Now().Add(-10*time.Minute-time.Second))
	lastGood.Error = "peer returned 502 Bad Gateway"
	missedOne := lastGood
	missedOne.FailingSince = time.Now().Add(-20 * time.Second)
	silent := lastGood
	silent.FailingSince = time.Now().Add(-3 * time.Minute)
	neverRead := unread
	neverRead.FailingSince = time.Now().Add(-3 * time.Minute)
	undated := lastGood
	undated.AsOf = "not a time"
	for _, tc := range []struct {
		name  string
		boxes http.HandlerFunc
		want  string
		shown bool
	}{
		{"a box known by its address", plotPeersBody(t, named), "Server: " + at + "\n", true},
		{"a reading of some minutes", plotPeersBody(t, measuredPeer(t, "box", boxAccounts(), true, time.Now().Add(-5*time.Minute-time.Second))),
			"Server: box (" + at + ", as of 5m ago)\n", true},
		{"a box that missed a question", plotPeersBody(t, missedOne), "Server: box (" + at + ")\n  last answer 10m ago, trying again\n", true},
		{"a box that stays silent", plotPeersBody(t, silent),
			"Server: box (" + at + ", last good as of 10m ago)\n  no answer since " + silent.FailingSince.Format("15:04") + ", trying again: peer returned 502 Bad Gateway\n", true},
		{"the same under an older daemon", plotPeersBody(t, lastGood),
			"Server: box (" + at + ", last good as of 10m ago)\n  no answer since " + time.Now().Add(-10*time.Minute-time.Second).Format("15:04") + ", trying again: peer returned 502 Bad Gateway\n", true},
		{"one with no date", plotPeersBody(t, undated), "Server: box (" + at + ")\n  no answer yet, trying again\n", true},
		{"a box never read", plotPeersBody(t, unread),
			"Server: box (" + at + ")\n  no answer yet, trying again\n", false},
		{"a box never read for long", plotPeersBody(t, neverRead),
			"no answer since " + neverRead.FailingSince.Format("15:04") + ", trying again: read tcp: reset on /t/[redacted]/usage\n", false},
		{"a box with no accounts", plotPeersBody(t, livePeer(t, "box", []remoteServerUsageStatus{})),
			"Server: box (" + at + ")\n  No accounts configured on server.\n", false},
		{"a page of the boxes that failed", plotStatus(500), "The boxes are not shown: the daemon of this machine did not say how they stand (it answered 500 Internal Server Error)\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, out := statusMachine(t)
			(&daemonPages{own: plotRowsBody(t, someAccounts()...), boxes: tc.boxes}).serve(t)
			if err := runner.run(t.Context(), []string{"status"}); err != nil {
				t.Fatalf("sr status: %v\n%s", err, out)
			}
			if !strings.Contains(out.String(), tc.want) || !strings.Contains(out.String(), "Local (this machine)\n") || !strings.Contains(out.String(), "work") {
				t.Errorf("want %q beside this machine's accounts:\n%s", tc.want, out)
			}
			if got := strings.Contains(out.String(), "boxed"); got != tc.shown {
				t.Errorf("the box's account is shown: %v, want %v:\n%s", got, tc.shown, out)
			}
		})
	}
}

// The JSON says of each box when it answered last, and since when it does not.
func TestStatusJSONSaysWhichBoxDoesNotAnswer(t *testing.T) {
	good := livePeer(t, "box", boxAccounts())
	silent := measuredPeer(t, "box2", boxAccounts(), false, time.Now().Add(-10*time.Minute))
	silent.FailingSince, silent.Error = time.Now().Add(-3*time.Minute), "timeout"
	runner, out := statusMachine(t)
	(&daemonPages{own: plotRowsBody(t, someAccounts()...), boxes: plotPeersBody(t, good, silent)}).serve(t)
	if err := runner.run(t.Context(), []string{"status", "--json"}); err != nil {
		t.Fatalf("sr status --json: %v\n%s", err, out)
	}
	var page struct{ Boxes []srStatusBoxJSON }
	if err := json.Unmarshal(out.Bytes(), &page); err != nil || len(page.Boxes) != 2 {
		t.Fatalf("%v: %s", err, out)
	}
	if box := page.Boxes[0]; box.Name != "box" || box.LastAnswerAt.IsZero() || !box.NoAnswerSince.IsZero() || box.Error != "" {
		t.Errorf("a box that answers: %+v", box)
	}
	if box := page.Boxes[1]; box.LastAnswerAt.IsZero() || !box.NoAnswerSince.Equal(silent.FailingSince) || box.Error != "timeout" {
		t.Errorf("a silent box: %+v", box)
	}
}

// A daemon of the build before, and a box of any build, still give a table: a
// row without a verdict, without the normalized view or with fields that this
// build does not know shows its meters and says nothing of what the router
// would do.
func TestStatusReadsThePagesOfOtherBuilds(t *testing.T) {
	runner, out := statusMachine(t)
	(&daemonPages{own: plotJSON(`[
		{"id":"early","provider":"claude","auth_mode":"oauth","source":"","auth_checked":true,"auth_valid":true,"plan_type":"max",
		 "windows":[{"Name":"5h","UsedPercent":97,"LimitWindowSeconds":18000,"ResetAfterSeconds":3600},{"Name":"7d","UsedPercent":50,"LimitWindowSeconds":604800,"ResetAfterSeconds":86400}]},
		{"id":"late","provider":"claude","auth_mode":"oauth","source":"","auth_checked":true,"auth_valid":true,"plan_type":"max 20x","tomorrow":{"a":1},
		 "windows":[{"Name":"7d","UsedPercent":10,"LimitWindowSeconds":604800,"ResetAfterSeconds":172800,"Shade":"x"}],
		 "normalized":{"headroom":0.9,"fresh":true,"usable":true,"new_session":{"eligible":false,"reason":"moon_phase","evicted":false}}}]`)}).serve(t)
	if err := runner.run(t.Context(), []string{"status"}); err != nil {
		t.Fatalf("sr status: %v\n%s", err, out)
	}
	assertPage(t, out.String(), `Claude · % left
Account  Plan            Week  5h  Rolls  Resets  Status
───────  ──────────────  ────  ──  ─────  ──────  ──────────
late     Max 20x ($200)   90%      2d     ?       moon phase
early    Max              50%  3%  1d     ?

Total: 2 Claude profiles (2 accounts)`)
}

// Bare sr shows the daemon's rows, numbered, and asks. In a shell whose login
// has ended a switch would be made blind, so it shows them and does not ask.
func TestBareSRAsksOnlyWhereASwitchWorks(t *testing.T) {
	runner, out := statusMachine(t)
	(&daemonPages{own: plotRowsBody(t, someAccounts()...)}).serve(t)
	runner.in = strings.NewReader("\n")
	if err := runner.run(t.Context(), nil); err != nil {
		t.Fatalf("sr: %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "1    c@example.com") || !strings.HasSuffix(out.String(), "Switch to (#): ") {
		t.Errorf("no numbered table with its question:\n%s", out)
	}

	endedLoginSession(t, endedSupersetSession())
	runner.in = readerThatFails{t}
	out.Reset()
	if err := runner.run(t.Context(), nil); err != nil {
		t.Fatalf("sr in an ended login: %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "1    c@example.com") || !strings.Contains(out.String(), "switch: refused: this shell belongs to a macOS login session that has ended") {
		t.Errorf("want the table and why there is no question:\n%s", out)
	}
}

// sr pick takes the account that the daemon gives a new session, and of those
// the one with the most left.
func TestTheRecommendedAccountIsTheDaemons(t *testing.T) {
	row := func(id string, headroom float64, verdict selectacct.NewSessionVerdict) remoteServerUsageStatus {
		return remoteServerUsageStatus{ID: id, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Windows: codexWindows(20),
			Normalized: &proxy.NormalizedUsage{Fresh: true, Headroom: headroom, NewSession: &verdict}}
	}
	refused := row("refused", 0.95, selectacct.NewSessionVerdict{Reason: selectacct.VerdictHoldout})
	some := row("some", 0.4, selectacct.NewSessionVerdict{Eligible: true, Reason: "eligible"})
	more := row("more", 0.7, selectacct.NewSessionVerdict{Eligible: true, Reason: "eligible"})
	for want, statuses := range map[string][]remoteServerUsageStatus{
		"more": {refused, some, more},
		"":     {refused},
	} {
		got := ""
		if row := recommendedUsableUsageRow(usageRowsFromServerUsageStatuses(statuses)); row != nil {
			got = row.email
		}
		if got != want {
			t.Errorf("recommended %q, want %q", got, want)
		}
	}
}

var updateAccountPage = flag.Bool("update-account-page", false, "rewrite testdata/sr_status_account.golden from the current page")

// The page of one account, from a recorded page of a box and of this machine:
// the row, the resets with where each date came from, the last decision on a
// claim, the tokens by kind with their price, the rebuilds with their causes,
// and the rise of the meters.
func TestThePageOfOneAccount(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("testdata", "sr_status_account.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TZ", "UTC")
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })
	page := func(t *testing.T, args ...string) (string, error) {
		runner, out := statusMachine(t)
		daemon := &daemonPages{own: plotRowsBody(t, someAccounts()...),
			boxes: plotPeersBody(t, proxy.PeerUsageView{Name: "box", URL: "https://203.0.113.7:31416", Reachable: true,
				AsOf: time.Now().UTC().Format(time.RFC3339), Accounts: body})}
		daemon.serve(t)
		err := runner.run(t.Context(), append([]string{"status"}, args...))
		if got := strings.Join(slices.Sorted(slices.Values(daemon.asked)), ", "); got != "GET /_subrouter/peers/usage-status?detail=1, GET /_subrouter/usage-status?detail=1" {
			t.Errorf("the daemon was asked %s", got) // without the detail it gives no token figures
		}
		return out.String(), err
	}
	got, err := page(t, "Tango") // a whole name, in any case
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "sr_status_account.golden")
	if *updateAccountPage {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("--- want\n%s\n--- got\n%s", want, got)
	}

	// What the page shows, a program gets as JSON.
	if got, err = page(t, "Tango", "--json"); err != nil {
		t.Fatal(err)
	}
	var asJSON map[string]any
	if err := json.Unmarshal([]byte(got), &asJSON); err != nil || asJSON["tokenomics"] == nil || asJSON["resets"] == nil || asJSON["last_claim"] == nil {
		t.Errorf("sr status Tango --json lacks the tokens, the resets or the last decision: %v\n%s", err, got)
	}

	if got, err = page(t, "c@example.com"); err != nil || !strings.Contains(got, "c@example.com") || !strings.Contains(got, "Its daemon gives no token counts") {
		t.Errorf("an account of a daemon without token counts: %v\n%s", err, got)
	}
	// Tango and tango-two both have the part.
	if got, err = page(t, "ang"); err != nil || !strings.Contains(got, "2 accounts match ang. The page of one: sr status <its whole name>") || strings.Contains(got, "Tokens") {
		t.Errorf("a part of two names: %v\n%s", err, got)
	}
	if _, err = page(t, "nobody"); err == nil || err.Error() != "no account found for nobody" {
		t.Errorf("a name that no account has: %v", err)
	}
}

// An account that is not found may be on a box that could not be read.
func TestAnAccountOnAnUnreadBoxIsNotSaidToBeNowhere(t *testing.T) {
	runner, _ := statusMachine(t)
	(&daemonPages{own: plotRowsBody(t), boxes: plotPeersBody(t, proxy.PeerUsageView{Name: "box", URL: "https://203.0.113.7:31416", Error: "i/o timeout"})}).serve(t)
	err := runner.run(t.Context(), []string{"status", "tango"})
	if want := "no account found for tango, but not every box could be read (box: i/o timeout)"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

func TestFiguresOnTheAccountPage(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 950: "950", 999: "999", 1000: "1.00K", 19411: "19.4K", 144_000_000: "144M", 999_600_000: "1.00B", 3_483_000_000: "3.48B", 21_600_000_000: "21.6B"} {
		if got := tokenFigure(n); got != want {
			t.Errorf("tokenFigure(%d) = %s, want %s", n, got, want)
		}
	}
	for usd, want := range map[float64]string{0: "$0.00", 5.6: "$5.60", 696.6: "$697", 4296.2: "$4,296", 1234567: "$1,234,567"} {
		if got := listPrice(usd); got != want {
			t.Errorf("listPrice(%g) = %s, want %s", usd, got, want)
		}
	}
	never := heldResetWords(accounts.HeldReset{Kind: accounts.ResetKindCodexRateLimits, Count: 2, Expiry: accounts.ResetExpiryNotRead})
	if never != "2 of the Codex limits, its expiry was not read" {
		t.Errorf("a date that was not read: %s", never)
	}
}

// The CLI's usage-status type must take every field the daemon publishes. It
// lacked sweep_cut, so a strict decode of a full status failed and every
// reader took a cut row for a measured one. Every exported field is filled by
// reflection, so a field added to proxy.AccountUsageStatus later fails here
// until the CLI learns it.
func TestUsageStatusWireTypeHasEveryDaemonField(t *testing.T) {
	var full proxy.AccountUsageStatus
	fillEveryField(reflect.ValueOf(&full).Elem(), 0)
	body, err := json.Marshal([]proxy.AccountUsageStatus{full})
	if err != nil {
		t.Fatalf("marshal a full status: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var decoded []remoteServerUsageStatus
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatalf("a full proxy.AccountUsageStatus does not strict-decode into remoteServerUsageStatus: %v\n%s", err, body)
	}
	if len(decoded) != 1 || !decoded[0].SweepCut {
		t.Fatalf("sweep_cut did not come through: %+v", decoded)
	}
}

// fillEveryField sets every exported field reachable from v to a non-zero
// value, one level of self-nesting deep (NormalizedUsage.Pools).
func fillEveryField(v reflect.Value, depth int) {
	if depth > 3 {
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			v.Set(reflect.ValueOf(time.Date(2026, 9, 30, 19, 6, 27, 0, time.UTC)))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fillEveryField(v.Field(i), depth)
			}
		}
	case reflect.Pointer:
		elem := reflect.New(v.Type().Elem())
		fillEveryField(elem.Elem(), depth+1)
		v.Set(elem)
	case reflect.Slice:
		slice := reflect.MakeSlice(v.Type(), 1, 1)
		fillEveryField(slice.Index(0), depth+1)
		v.Set(slice)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		key := reflect.New(v.Type().Key()).Elem()
		fillEveryField(key, depth+1)
		value := reflect.New(v.Type().Elem()).Elem()
		fillEveryField(value, depth+1)
		m.SetMapIndex(key, value)
		v.Set(m)
	case reflect.String:
		v.SetString(fmt.Sprintf("x%d", depth))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(0.5)
	}
}

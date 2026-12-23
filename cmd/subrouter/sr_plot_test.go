package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/burnpace"
	"github.com/discordwell/subrouter/internal/proxy"
)

// plotThursday is the clock every runner test pins: the headline reads
// "Thu 07:01".
var plotThursday = time.Date(2026, 11, 19, 7, 1, 36, 0, time.FixedZone("page", -6*3600))

func pinPlotClock(t *testing.T, now time.Time) {
	t.Helper()
	previous := plotNow
	plotNow = func() time.Time { return now }
	t.Cleanup(func() { plotNow = previous })
}

// plotMachine is a scratch machine with a 104-column page, no colour and the
// clock pinned.
func plotMachine(t *testing.T) {
	t.Helper()
	sandboxHostConfig(t)
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	t.Setenv("COLUMNS", "104")
	t.Setenv("LINES", "40")
	t.Setenv("NO_COLOR", "1")
	resetRemoteGateCache()
	t.Cleanup(resetRemoteGateCache)
	pinPlotClock(t, plotThursday)
}

// plotDaemon is this machine's daemon for one test: both loopback routes on
// one httptest server, read through the real readers.
type plotDaemon struct {
	usageRequests, peerRequests atomic.Int32
}

// serveLocalPlotDaemon fails the test if a request carries an Authorization
// header or asks for anything but the two GETs.
func serveLocalPlotDaemon(t *testing.T, usage, peers http.HandlerFunc) *plotDaemon {
	t.Helper()
	daemon := &plotDaemon{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Errorf("a daemon read carried a credential; loopback is the authority")
		}
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/_subrouter/usage-status":
			daemon.usageRequests.Add(1)
			usage(w, req)
		case req.Method == http.MethodGet && req.URL.Path == proxy.PeersUsageStatusPath:
			daemon.peerRequests.Add(1)
			peers(w, req)
		default:
			t.Errorf("the daemon was asked for %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL+"/v1")
	previousUsage, previousPeers := fetchLocalDaemonUsage, fetchLocalPeerView
	fetchLocalDaemonUsage, fetchLocalPeerView = srRunner.localDaemonUsageStatuses, srRunner.fetchLocalPeerUsage
	t.Cleanup(func() { fetchLocalDaemonUsage, fetchLocalPeerView = previousUsage, previousPeers })
	return daemon
}

// runPlot runs `sr plot` through runner.run, as the user's shell does.
func runPlot(t *testing.T, args ...string) (out, errOut string, err error) {
	t.Helper()
	return runPlotThrough(t, http.DefaultTransport.(*http.Transport).Clone(), args...)
}

func runPlotThrough(t *testing.T, transport *http.Transport, args ...string) (out, errOut string, err error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   accounts.DefaultCodexStore(),
		in:      strings.NewReader(""),
		out:     &stdout,
		errOut:  &stderr,
		client:  &http.Client{Transport: transport},
	}
	err = runner.run(context.Background(), append([]string{"plot"}, args...))
	return stdout.String(), stderr.String(), err
}

// plotWords is a page with every run of white space as one space, so a
// sentence is found whatever its wrapping.
func plotWords(page string) string { return strings.Join(strings.Fields(page), " ") }

func requirePlotSays(t *testing.T, page string, sentences ...string) {
	t.Helper()
	for _, sentence := range sentences {
		if !strings.Contains(plotWords(page), plotWords(sentence)) {
			t.Errorf("the page does not say %q:\n%s", sentence, page)
		}
	}
}

// plotScopes is the headline's scope list.
func plotScopes(t *testing.T, page string) string {
	t.Helper()
	lines := strings.Split(page, "\n")
	if len(lines) < 2 {
		t.Fatalf("no headline:\n%s", page)
	}
	head, ok := strings.CutPrefix(plotWords(lines[1]), "subrouter · 7d burn pace · ")
	if !ok || !strings.HasSuffix(head, " Thu 07:01") {
		t.Fatalf("headline %q does not list its scopes beside the pinned clock:\n%s", lines[1], page)
	}
	return strings.TrimSuffix(head, " Thu 07:01")
}

func plotRow(provider accounts.Provider, id string, used, resetHours float64) remoteServerUsageStatus {
	window := accounts.UsageWindow{Name: "7d", UsedPercent: used, LimitWindowSeconds: 604800, ResetAfterSeconds: int64(math.Round(resetHours * 3600))}
	if provider == accounts.ProviderCodex {
		window.Name = "primary"
	}
	return remoteServerUsageStatus{
		ID:          id,
		Provider:    provider,
		AuthMode:    accounts.AuthModeOAuth,
		AuthChecked: true,
		AuthValid:   true,
		Windows:     []accounts.UsageWindow{window},
	}
}

func plotRowsBody(t *testing.T, statuses ...remoteServerUsageStatus) http.HandlerFunc {
	t.Helper()
	body, err := json.Marshal(statuses)
	if err != nil {
		t.Fatal(err)
	}
	return plotJSON(string(body))
}

func plotPeersBody(t *testing.T, peers ...proxy.PeerUsageView) http.HandlerFunc {
	t.Helper()
	body, err := json.Marshal(proxy.PeersUsageStatus{Peers: peers})
	if err != nil {
		t.Fatal(err)
	}
	return plotJSON(string(body))
}

func plotJSON(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func plotStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func plotLocalRows(t *testing.T) http.HandlerFunc {
	return plotRowsBody(t, plotRow(accounts.ProviderClaude, "l-one", 50, 40), plotRow(accounts.ProviderCodex, "l-two", 20, 100))
}

// plotHome is the daemon's page of the boxes with one box, home, read just now.
func plotHome(t *testing.T) http.HandlerFunc {
	return plotPeersBody(t, wirePeer("home", []remoteServerUsageStatus{plotRow(accounts.ProviderClaude, "h-one", 40, 30)},
		true, plotThursday.Add(-5*time.Second), ""))
}

func plotNoPeers(t *testing.T) http.HandlerFunc { return plotPeersBody(t) }

// wirePeer is one peer of the daemon's peer view. nil rows is a peer with no
// body, which the wire sends as null; a zero asOf sends no stamp.
func wirePeer(name string, rows []remoteServerUsageStatus, reachable bool, asOf time.Time, linkError string) proxy.PeerUsageView {
	body := json.RawMessage("null")
	if rows != nil {
		var err error
		if body, err = json.Marshal(rows); err != nil {
			panic(err)
		}
	}
	peer := proxy.PeerUsageView{Name: name, URL: "https://203.0.113.7:31416", Reachable: reachable, Error: linkError, Accounts: body}
	if !asOf.IsZero() {
		peer.AsOf = asOf.UTC().Format(time.RFC3339)
	}
	return peer
}

// closedLoopbackURL is a loopback address nothing listens on.
func closedLoopbackURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + address
}

// capturedPage is one of the reference script's fixture pages, as cut into
// internal/burnpace's goldens, without the lines this implementation does not
// print.
func capturedPage(t *testing.T, golden string, dropped ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "burnpace", "testdata", "ref", golden+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	var kept strings.Builder
	for _, line := range strings.SplitAfter(string(raw), "\n") {
		if !slices.Contains(dropped, strings.TrimSpace(line)) {
			kept.WriteString(line)
		}
	}
	return kept.String()
}

func requireGoldenPage(t *testing.T, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	line := 0
	for line < min(len(g), len(w)) && g[line] == w[line] {
		line++
	}
	t.Fatalf("first difference at line %d\n--- want\n%s--- got\n%s", line+1, want, got)
}

// --- wiring, through runner.run ----------------------------------------------

// The page is drawn from the daemon's two GETs and nothing else, whatever
// server is selected: no box is dialled, nothing on disk changes, and no
// request carries a credential.
func TestPlotAsksOnlyThisMachinesDaemon(t *testing.T) {
	if shouldRouteSRCommand("plot") {
		t.Fatal("sr plot is routed to a selected server; it draws this machine's view of the pool")
	}
	plotMachine(t)
	unlockRemoteGateForTest(t)
	if err := defaultSRServerStore(accounts.DefaultCodexStore()).save(srServerFile{Default: "home",
		Servers: []srServerConfig{{Name: "home", URL: "http://203.0.113.7:31415", AdminToken: secretSentinel(t, "admin token")}}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	daemon := serveLocalPlotDaemon(t, plotLocalRows(t), plotHome(t))
	address, err := url.Parse(os.Getenv("SUBROUTER_LOCAL_BASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, to string) (net.Conn, error) {
		if to != address.Host {
			t.Errorf("sr plot dialed %s, which is not the daemon", to)
		}
		return (&net.Dialer{}).DialContext(ctx, network, to)
	}
	home := os.Getenv("HOME")
	before := snapshotTree(t, home)

	out, errOut, err := runPlotThrough(t, transport)
	if err != nil || errOut != "" {
		t.Fatalf("err = %v, stderr = %q\n%s", err, errOut, out)
	}
	if got := plotScopes(t, out); got != "local + home" {
		t.Fatalf("scopes = %q, want local + home", got)
	}
	if u, p := daemon.usageRequests.Load(), daemon.peerRequests.Load(); u != 1 || p != 1 {
		t.Fatalf("requests: own accounts %d, boxes %d; want one GET each", u, p)
	}
	if after := snapshotTree(t, home); !maps.Equal(before, after) {
		t.Errorf("sr plot changed the home folder")
	}
	assertNoSecret(t, out, errOut)
}

func TestPlotIsAllowedInAnEndedLoginSession(t *testing.T) {
	plotMachine(t)
	daemon := serveLocalPlotDaemon(t, plotLocalRows(t), plotNoPeers(t))
	endedLoginSession(t, endedSupersetSession())

	out, err := captureStdout(t, func() error { return runForProgram("sr", []string{"plot"}) })
	var refusal *loginSessionRefusal
	if errors.As(err, &refusal) {
		t.Fatalf("sr plot was refused in an ended login session: %v", err)
	}
	if err != nil {
		t.Fatalf("sr plot: %v\n%s", err, out)
	}
	if got := plotScopes(t, out); got != "local" || daemon.usageRequests.Load() != 1 {
		t.Fatalf("scopes = %q after %d daemon reads; want the local page from one read:\n%s", got, daemon.usageRequests.Load(), out)
	}
}

func TestPlotRejectsArguments(t *testing.T) {
	plotMachine(t)
	daemon := serveLocalPlotDaemon(t, plotLocalRows(t), plotNoPeers(t))

	out, _, err := runPlot(t, "extra")
	if err == nil || err.Error() != "unexpected arguments: extra" {
		t.Fatalf("sr plot extra: err = %v, want \"unexpected arguments: extra\"", err)
	}
	if n := daemon.usageRequests.Load() + daemon.peerRequests.Load(); out != "" || n != 0 {
		t.Fatalf("sr plot extra made %d requests and drew:\n%s", n, out)
	}
}

func TestPlotHelpLineSurvivesTheKeylessStrip(t *testing.T) {
	plotMachine(t)
	if remoteUnlocked() {
		t.Fatal("the scratch machine has no remote key, but the gate read unlocked")
	}
	runner := srRunner{program: "sr"}
	surfaces := map[string]string{
		"sr help": runner.helpText(),
		"usage":   visibleUsageText("subrouter"),
	}
	wants := map[string]string{
		"sr help": "  sr plot               Chart 7-day burn pace per provider, with its ceiling\n" +
			"                        and the unspent accounts expiring soonest\n",
		"usage": "  subrouter plot               Chart 7-day burn pace per provider, with its ceiling\n" +
			"                           and the unspent accounts expiring soonest\n",
	}
	for name, text := range surfaces {
		if !strings.Contains(text, wants[name]) {
			t.Errorf("%s on a keyless machine lacks the plot lines:\n%s", name, text)
		}
	}
}

// With no box, nothing on the page names one.
func TestPlotNamesNoBoxWhereTheDaemonHasNone(t *testing.T) {
	plotMachine(t)
	serveLocalPlotDaemon(t, plotLocalRows(t), plotNoPeers(t))
	out, errOut, err := runPlot(t)
	if err != nil {
		t.Fatalf("sr plot: %v\n%s", err, out)
	}
	for _, word := range []string{"key", "server", "box", "peer"} {
		if strings.Contains(strings.ToLower(out+errOut), word) {
			t.Errorf("the page says %q on a machine without a box:\n%s", word, out+errOut)
		}
	}
	if got := plotScopes(t, out); got != "local" {
		t.Fatalf("scopes = %q, want local", got)
	}
}

// With no daemon there is nothing to draw, and the command says how to start it.
func TestPlotWithNoDaemonSaysHowToStartIt(t *testing.T) {
	plotMachine(t)
	serveLocalPlotDaemon(t, plotLocalRows(t), plotNoPeers(t))
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", closedLoopbackURL(t)+"/v1")
	out, _, err := runPlot(t)
	if err == nil || !strings.Contains(err.Error(), "no daemon is running on this machine") || !strings.Contains(err.Error(), "sr daemon start") {
		t.Fatalf("err = %v, want how to start the daemon", err)
	}
	if out != "" {
		t.Fatalf("drew a page of nothing:\n%s", out)
	}
}

func TestPlotWaitsAtLeastSixtySecondsForTheLocalDaemon(t *testing.T) {
	plotMachine(t)
	var deadline time.Time
	var bounded bool
	previous := fetchLocalDaemonUsage
	fetchLocalDaemonUsage = func(_ srRunner, ctx context.Context) ([]remoteServerUsageStatus, bool, error) {
		deadline, bounded = ctx.Deadline()
		return []remoteServerUsageStatus{plotRow(accounts.ProviderClaude, "l-one", 50, 40)}, true, nil
	}
	t.Cleanup(func() { fetchLocalDaemonUsage = previous })

	start := time.Now()
	if out, _, err := runPlot(t); err != nil {
		t.Fatalf("sr plot: %v\n%s", err, out)
	}
	if wait := deadline.Sub(start); !bounded || wait < 60*time.Second || wait > 66*time.Second {
		t.Fatalf("the local read may wait %v (bounded %v); want 60 s to 65 s, past the daemon's cold sweep", wait, bounded)
	}
}

func TestPlotBoundsEachReadOnItsOwn(t *testing.T) {
	plotMachine(t)
	previous := plotUsageBudget
	plotUsageBudget = 50 * time.Millisecond
	t.Cleanup(func() { plotUsageBudget = previous })
	serveLocalPlotDaemon(t, func(_ http.ResponseWriter, req *http.Request) { <-req.Context().Done() }, plotHome(t))

	out, errOut, err := runPlot(t)
	if err != nil || errOut != "" {
		t.Fatalf("a page timing out must not cost the other: err = %v, stderr = %q\n%s", err, errOut, out)
	}
	requirePlotSays(t, out, "LOCAL MISSING — this machine's accounts are not in the numbers below (timeout after 0.05s)")
	if got := plotScopes(t, out); got != "home" {
		t.Fatalf("scopes = %q, want home, still drawn", got)
	}
}

func TestPlotReadsEachAnswerForWhatItIs(t *testing.T) {
	status := func(code int) func(*testing.T) http.HandlerFunc {
		return func(*testing.T) http.HandlerFunc { return plotStatus(code) }
	}
	rows := []remoteServerUsageStatus{plotRow(accounts.ProviderClaude, "h-one", 40, 30)}
	box := func(reachable bool, age time.Duration, reason string) func(*testing.T) http.HandlerFunc {
		return func(t *testing.T) http.HandlerFunc {
			return plotPeersBody(t, wirePeer("home", rows, reachable, plotThursday.Add(-age), reason))
		}
	}
	body := func(accounts string) func(*testing.T) http.HandlerFunc {
		return func(*testing.T) http.HandlerFunc {
			return plotJSON(`{"peers":[{"name":"home","url":"https://home.example:31416","reachable":true,` +
				`"as_of":"2026-11-19T13:01:31Z","error":"","accounts":` + accounts + `}]}`)
		}
	}
	const noLocal = "LOCAL MISSING — this machine's accounts are not in the numbers below "
	const noHome = "HOME MISSING — this machine's peer link to it has no reading, so its accounts are not in the numbers below "
	const noBoxes = "BOXES MISSING — this machine's daemon did not say how they stand, so their accounts are not in the numbers below "
	cases := []struct {
		name         string
		local, boxes func(*testing.T) http.HandlerFunc
		says         []string
		scopes       string
	}{
		{"an empty box is an empty pool", plotLocalRows, body("[]"), nil, "local + home"},
		{"a box without a body", plotLocalRows, body("null"), []string{noHome + "(no reading yet)"}, "local"},
		{"a box whose body is no list", plotLocalRows, body(`{"a":1}`), []string{noHome + "(its accounts did not decode)"}, "local"},
		{"a box that the daemon cannot reach now", plotLocalRows, box(false, 10*time.Minute, "dial tcp: i/o timeout"),
			[]string{"home is a last-good reading — this machine's daemon cannot reach it now (dial tcp: i/o timeout)"},
			"local + home, last good as of 10m ago"},
		{"a box that was read long ago", plotLocalRows, box(false, 6*time.Hour, "dial tcp: i/o timeout"),
			[]string{"HOME MISSING — this machine's peer link last read it 6h ago, too old to count (dial tcp: i/o timeout)"}, "local"},
		{"a reading of some minutes", plotLocalRows, box(true, 5*time.Minute, ""), nil, "local + home, as of 5m ago"},
		{"a daemon from before the page of its accounts", status(404), plotHome, []string{noLocal + "(no usage-status route)"}, "home"},
		{"a daemon that is still reading", status(503), plotHome, []string{noLocal + "(HTTP 503)", "local unreachable — HTTP 503"}, "home"},
		{"a daemon from before the page of its boxes", plotLocalRows, status(404), nil, "local"},
		{"a page of the boxes that failed", plotLocalRows, status(500), []string{noBoxes + "(HTTP 500)"}, "local"},
		{"a page of the boxes that does not decode", plotLocalRows, func(*testing.T) http.HandlerFunc { return plotJSON(`{"peers":7}`) },
			[]string{noBoxes + "(its answer did not decode)"}, "local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plotMachine(t)
			serveLocalPlotDaemon(t, tc.local(t), tc.boxes(t))
			out, errOut, err := runPlot(t)
			if err != nil || errOut != "" {
				t.Fatalf("err = %v, stderr = %q\n%s", err, errOut, out)
			}
			requirePlotSays(t, out, tc.says...)
			if len(tc.says) == 0 && strings.Contains(out, "MISSING") {
				t.Errorf("the page says that something is missing:\n%s", out)
			}
			if got := plotScopes(t, out); got != tc.scopes {
				t.Errorf("scopes = %q, want %q", got, tc.scopes)
			}
		})
	}
}

// A Codex account enrolled with owner claims has the ID codex-owner-<hash>,
// and its usage-status row carries the hash in email too; the login email is
// its label. On 2026-11-22 the expiring list named such a peer account by the
// first 30 characters of its ID.
func TestPlotNamesAnAccountByItsLabel(t *testing.T) {
	plotMachine(t)
	owner := func(c string) string { return "codex-owner-" + strings.Repeat(c, 64) }
	labelled := func(c string, used, resetHours float64) remoteServerUsageStatus {
		row := plotRow(accounts.ProviderCodex, owner(c), used, resetHours)
		row.Label, row.Email = "owner-"+c+"@example.com", row.ID
		return row
	}
	unmeasured := func(c, label string) remoteServerUsageStatus {
		return remoteServerUsageStatus{ID: owner(c), Provider: accounts.ProviderCodex, Label: label,
			AuthMode: accounts.AuthModeOAuth, SweepCut: true}
	}
	// The two unmeasured rows' IDs sort the other way round from their labels.
	serveLocalPlotDaemon(t,
		plotRowsBody(t, plotRow(accounts.ProviderClaude, "alpha", 40, 60), labelled("a", 30, 20), labelled("c", 10, 40),
			unmeasured("d", "owner-d@example.com")),
		plotPeersBody(t, wirePeer("box", []remoteServerUsageStatus{labelled("b", 0, 18.6), labelled("c", 20, 40),
			unmeasured("0", "owner-e@example.com")}, true, plotThursday.Add(-5*time.Second), "")))

	out, errOut, err := runPlot(t)
	if err != nil || errOut != "" {
		t.Fatalf("err = %v, stderr = %q\n%s", err, errOut, out)
	}
	lines := strings.Split(out, "\n")
	start := slices.Index(lines, "  unspent · expiring soonest")
	if start < 0 || start+3 >= len(lines) {
		t.Fatalf("no expiring list:\n%s", out)
	}
	var names []string
	for _, line := range lines[start+1 : start+4] {
		names = append(names, strings.Fields(line)[0])
	}
	if want := []string{"owner-b@example.com", "owner-a@example.com", "owner-c@example.com"}; !slices.Equal(names, want) {
		t.Errorf("expiring names = %v, want %v: the peer's account, then this machine's, by label\n%s", names, want, out)
	}
	requirePlotSays(t, out,
		"2 unmeasured — not in the numbers: owner-d@example.com, owner-e@example.com",
		"same account disagrees across scopes: owner-c@example.com")
	if strings.Contains(out, "codex-owner-") {
		t.Errorf("the page prints an owner-keyed ID:\n%s", out)
	}
}

func TestPlotExitsQuietlyWhenThePageSaysWhy(t *testing.T) {
	unmeasured := remoteServerUsageStatus{ID: "l-cut", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, SweepCut: true}
	cases := []struct {
		name  string
		local func(*testing.T) http.HandlerFunc
		says  string
	}{
		{"nothing read", func(*testing.T) http.HandlerFunc { return plotStatus(500) },
			"no scope could be read, so there are no numbers to show"},
		{"nothing measured", func(t *testing.T) http.HandlerFunc { return plotRowsBody(t, unmeasured) },
			"no scope that answered has a measured account, so there are no numbers to show"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plotMachine(t)
			serveLocalPlotDaemon(t, tc.local(t), plotNoPeers(t))

			out, errOut, err := runPlot(t)
			if !errors.Is(err, errPlotNoNumbers) {
				t.Fatalf("err = %v, want exit 1 with no numbers\n%s", err, out)
			}
			var stderr bytes.Buffer
			if code := commandExit(&stderr, "subrouter", err); code != 1 || stderr.Len() != 0 || errOut != "" {
				t.Fatalf("exit %d, main printed %q, the command printed %q; want 1 and nothing after the page", code, stderr.String(), errOut)
			}
			requirePlotSays(t, out, tc.says)
			if strings.Contains(out, "0 accounts") {
				t.Fatalf("a pool with no numbers was drawn as empty:\n%s", out)
			}
		})
	}
}

type failingPlotOut struct{ err error }

func (w failingPlotOut) Write([]byte) (int, error) { return 0, w.err }

func TestPlotReturnsAWriteError(t *testing.T) {
	plotMachine(t)
	gone := errors.New("stdout is gone")
	runner := srRunner{
		program: "sr",
		store:   accounts.DefaultCodexStore(),
		in:      strings.NewReader(""),
		out:     failingPlotOut{err: gone},
		errOut:  &bytes.Buffer{},
	}
	err := runner.run(context.Background(), []string{"plot"})
	var quiet quietFailure
	if !errors.Is(err, gone) || errors.As(err, &quiet) {
		t.Fatalf("err = %v, want the write error, which main prints, not the quiet exit", err)
	}
}

// --- read-only and secret-safe -----------------------------------------------

type plotSentinel struct{ label, value string }

// plotSentinels holds each test's sentinels, so assertNoSecret can name a leak
// by its label and never print its value.
var plotSentinels = struct {
	sync.Mutex
	byTest map[*testing.T][]plotSentinel
}{byTest: map[*testing.T][]plotSentinel{}}

// secretSentinel is a fresh random secret, which assertNoSecret in the same
// test then looks for.
func secretSentinel(t *testing.T, label string) string {
	t.Helper()
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	value := hex.EncodeToString(raw)
	plotSentinels.Lock()
	defer plotSentinels.Unlock()
	if _, ok := plotSentinels.byTest[t]; !ok {
		t.Cleanup(func() {
			plotSentinels.Lock()
			defer plotSentinels.Unlock()
			delete(plotSentinels.byTest, t)
		})
	}
	plotSentinels.byTest[t] = append(plotSentinels.byTest[t], plotSentinel{label: label, value: value})
	return value
}

// assertNoSecret fails when a sentinel of this test, or any 12-rune piece of
// one, is in either stream.
func assertNoSecret(t *testing.T, out, errOut string) {
	t.Helper()
	plotSentinels.Lock()
	sentinels := slices.Clone(plotSentinels.byTest[t])
	plotSentinels.Unlock()
	if len(sentinels) == 0 {
		t.Fatal("assertNoSecret: this test made no sentinel")
	}
	for _, sentinel := range sentinels {
		runes := []rune(sentinel.value)
		for _, stream := range []struct{ name, text string }{{"stdout", out}, {"stderr", errOut}} {
			for i := 0; i+12 <= len(runes); i++ {
				if strings.Contains(stream.text, string(runes[i:i+12])) {
					t.Errorf("%s holds the %s, or a 12-rune piece of it", stream.name, sentinel.label)
					break
				}
			}
		}
	}
}

func TestPlotPutsNoSecretOnEitherStream(t *testing.T) {
	plotMachine(t)
	tenant, userinfo := secretSentinel(t, "tenant key"), secretSentinel(t, "URL userinfo")
	serveLocalPlotDaemon(t, plotLocalRows(t), plotJSON(`{"peers":[{"name":"home","url":"https://u:`+userinfo+`@home.example:31416","reachable":false,`+
		`"as_of":"","error":"Get \"https://home.example:31416/t/`+tenant+`/_subrouter/usage-status\": EOF","accounts":null}]}`))
	out, errOut, err := runPlot(t)
	if err != nil {
		t.Fatalf("sr plot: %v\n%s", err, out)
	}
	requirePlotSays(t, out, "HOME MISSING", "/t/[redacted]/")
	assertNoSecret(t, out, errOut)
}

// --- units -------------------------------------------------------------------

func TestPlotReasonWords(t *testing.T) {
	dial := func(errno syscall.Errno) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", errno)}
	}
	var notAList []remoteServerUsageStatus
	mistyped := json.Unmarshal([]byte(`{"a":1}`), &notAList)
	cut := func(err error) string {
		text := []rune(strings.TrimSpace(err.Error()))
		return string(text[:min(60, len(text))])
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", dial(syscall.ECONNREFUSED), "Connection refused"},
		{"reset", dial(syscall.ECONNRESET), "Connection reset by peer"},
		{"a deadline", fmt.Errorf("read: %w", context.DeadlineExceeded), "timeout after 8s"},
		{"a network timeout", &net.DNSError{Err: "i/o timeout", Name: "box.example", IsTimeout: true}, "timeout after 8s"},
		{"a redirect", &adminStatusError{lead: "it answered ", code: 302, status: "302 Found"}, "redirected to another address"},
		{"HTTP 503", &adminStatusError{lead: "it answered ", code: 503, status: "503 Service Unavailable"}, "HTTP 503"},
		{"a page that does not decode", fmt.Errorf("its answer did not decode: %w", mistyped), "its answer did not decode"},
		{"an errno with no fixed words", dial(syscall.EPERM), cut(dial(syscall.EPERM))},
		{"a long message", errors.New(strings.Repeat("x", 59) + "éé"), strings.Repeat("x", 59) + "é"},
		{"a blank message", errors.New(" \n"), "read failed"},
		{"userinfo", errors.New(`Get "http://u:p@127.0.0.1:1/x": refused`), `Get "http://[redacted]@127.0.0.1:1/x": refused`},
	} {
		if got := plotReason(tc.err, 8*time.Second); got != tc.want {
			t.Errorf("%s: reason = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// plotStderr is a terminal's stderr that the note's timer writes from its own
// goroutine.
type plotStderr struct {
	mu   sync.Mutex
	text strings.Builder
}

func (w *plotStderr) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.text.Write(p)
}

func (w *plotStderr) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.text.String()
}

func TestPlotWaitNote(t *testing.T) {
	t.Setenv("COLUMNS", "")
	parts := []string{"local, up to 65s: its daemon may be mid-sweep", "home, up to 8s", "work, up to 8s", "the boxes, up to 15s"}
	waitFor := func(t *testing.T, w *plotStderr) string {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if text := w.String(); text != "" {
				return text
			}
		}
		t.Fatal("the note never appeared")
		return ""
	}

	t.Run("not a terminal: nothing is ever written", func(t *testing.T) {
		var w plotStderr
		note := startPlotWaitNote(&w, false, 0, parts)
		time.Sleep(20 * time.Millisecond)
		note.done(0)
		note.stop()
		if w.String() != "" {
			t.Fatalf("wrote %q to a stderr that is not a terminal", w.String())
		}
	})
	t.Run("the reads still out, in plan order, then erased once", func(t *testing.T) {
		var w plotStderr
		note := startPlotWaitNote(&w, true, 30*time.Millisecond, parts)
		note.done(1)
		note.done(3)
		shown := waitFor(t, &w)
		if want := "  reading… local, up to 65s: its daemon may be mid-sweep; work, up to 8s"; shown != want {
			t.Fatalf("note = %q, want %q: home and the boxes had finished", shown, want)
		}
		note.done(0)
		note.done(2)
		note.stop()
		note.stop()
		if got := w.String(); got != shown+"\r\033[K" {
			t.Fatalf("after stop, stderr = %q; want the note erased exactly once", got)
		}
	})
	t.Run("a note wider than the terminal is cut to one row, so erasing that row erases it", func(t *testing.T) {
		t.Setenv("COLUMNS", "40")
		var w plotStderr
		note := startPlotWaitNote(&w, true, time.Millisecond, parts)
		shown := waitFor(t, &w)
		if want := "  reading… local, up to 65s: its daemon"; shown != want {
			t.Fatalf("note = %q, want its first 39 runes on a 40-column terminal", shown)
		}
		note.stop()
		if got := w.String(); got != shown+"\r\033[K" {
			t.Fatalf("after stop, stderr = %q; want the one row erased", got)
		}
	})
	t.Run("stopped before the timer: nothing is written", func(t *testing.T) {
		var w plotStderr
		note := startPlotWaitNote(&w, true, time.Hour, parts)
		note.stop()
		if w.String() != "" {
			t.Fatalf("wrote %q though the reads finished first", w.String())
		}
	})
	t.Run("every read done before the timer: nothing is written", func(t *testing.T) {
		var w plotStderr
		note := startPlotWaitNote(&w, true, 20*time.Millisecond, parts)
		for i := range parts {
			note.done(i)
		}
		time.Sleep(80 * time.Millisecond)
		note.stop()
		if w.String() != "" {
			t.Fatalf("wrote %q with no read still out", w.String())
		}
	})
	t.Run("a nil note", func(t *testing.T) {
		var note *plotWaitNote
		note.done(1)
		note.stop()
	})
}

func TestPlotPageReadsTheTerminal(t *testing.T) {
	for _, name := range []string{"COLUMNS", "LINES", "NO_COLOR", "FORCE_COLOR", "SR_NO_COLOR", "CX_NO_COLOR", "TERM"} {
		t.Setenv(name, "")
	}
	var out bytes.Buffer
	if got := plotPage(&out); got != (burnpace.Page{}) {
		t.Fatalf("a buffer: %+v, want every fact unknown and no colour", got)
	}
	t.Setenv("COLUMNS", "80")
	t.Setenv("LINES", "30")
	if got := plotPage(&out); got != (burnpace.Page{Cols: 80, Lines: 30}) {
		t.Fatalf("COLUMNS=80 LINES=30: %+v", got)
	}
	t.Setenv("FORCE_COLOR", "1")
	if got := plotPage(&out); !got.Colour {
		t.Fatalf("FORCE_COLOR=1: %+v, want colour, as every command of this binary has it", got)
	}
	t.Setenv("NO_COLOR", "1")
	if got := plotPage(&out); got.Colour {
		t.Fatalf("NO_COLOR=1 with FORCE_COLOR=1: %+v, want no colour", got)
	}
}

func TestTerminalSize(t *testing.T) {
	for value, want := range map[string]int{"30": 30, "x": 0, "0": 0, "-4": 0, "": 0} {
		t.Setenv("COLUMNS", value)
		t.Setenv("LINES", value)
		if cols, lines := terminalSize(&bytes.Buffer{}); cols != want || lines != want {
			t.Errorf("COLUMNS=LINES=%q on a buffer: %d x %d, want %d x %d", value, cols, lines, want, want)
		}
	}
	t.Setenv("COLUMNS", "80")
	t.Setenv("LINES", "")
	if cols, lines := terminalSize(&bytes.Buffer{}); cols != 80 || lines != 0 {
		t.Errorf("COLUMNS=80 alone on a buffer: %d x %d, want 80 x 0", cols, lines)
	}
}

// --- end to end --------------------------------------------------------------

var updatePlotGolden = flag.Bool("update-plot-golden", false, "rewrite the pages of sr plot that are this code's own output")

func plotFixture(t *testing.T, name string) http.HandlerFunc {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return plotJSON(string(body))
}

// TestSRPlotTextMatchesGolden pins the whole page runner.run prints from the
// daemon's wire bodies, at the widest page and at 80 columns. The goldens are
// this code's own output; they guard against change and claim no parity.
func TestSRPlotTextMatchesGolden(t *testing.T) {
	for _, cols := range []string{"104", "80"} {
		t.Run(cols, func(t *testing.T) {
			plotMachine(t)
			t.Setenv("COLUMNS", cols)
			serveLocalPlotDaemon(t, plotFixture(t, "sr_plot_usage_status.json"), plotFixture(t, "sr_plot_peers_usage_status.json"))

			out, errOut, err := runPlot(t)
			if err != nil || errOut != "" {
				t.Fatalf("err = %v, stderr = %q\n%s", err, errOut, out)
			}
			if *updatePlotGolden {
				if err := os.WriteFile(filepath.Join("testdata", "sr_plot_text_"+cols+".golden"), []byte(out), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(filepath.Join("testdata", "sr_plot_text_"+cols+".golden"))
			if err != nil {
				t.Fatalf("%v\n--- got\n%s", err, out)
			}
			requireGoldenPage(t, out, string(want))
		})
	}
}

type plotParityScenario struct {
	Now              time.Time      `json:"now"`
	UTCOffsetSeconds int            `json:"utc_offset_seconds"`
	Zone             string         `json:"zone"`
	Lines            int            `json:"lines"`
	Local            plotParityRead `json:"local"`
	Boxes            plotParityRead `json:"boxes"`
}

// plotParityRead is how one page was answered: a body file, or a status with
// an empty body.
type plotParityRead struct {
	Body   string `json:"body"`
	Status int    `json:"status"`
}

func (r plotParityRead) handler(t *testing.T, dir string) http.HandlerFunc {
	t.Helper()
	if (r.Body == "") == (r.Status == 0) {
		t.Fatalf("outcome %+v; a page is answered exactly one way", r)
	}
	if r.Status != 0 {
		return plotStatus(r.Status)
	}
	body, err := os.ReadFile(filepath.Join(dir, r.Body))
	if err != nil {
		t.Fatal(err)
	}
	return plotJSON(string(body))
}

func readPlotParityScenario(t *testing.T, dir string) plotParityScenario {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "scenario.json"))
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var scenario plotParityScenario
	if err := decoder.Decode(&scenario); err != nil {
		t.Fatalf("%s/scenario.json: %v", dir, err)
	}
	return scenario
}

// TestPlotMatchesTheReferenceOnACapturedRead replays each scenario of the
// parity harness through runner.run and requires the reference script's
// stdout, byte for byte, at every column count it was drawn at. The root is
// $SR_PLOT_PARITY_DIR when set, else the committed synthetic scenarios. A root
// with no scenario fails, so an empty mount cannot pass with nothing compared.
func TestPlotMatchesTheReferenceOnACapturedRead(t *testing.T) {
	root := cmp.Or(os.Getenv("SR_PLOT_PARITY_DIR"), filepath.Join("testdata", "sr_plot_parity"))
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	scenarios, pages := 0, 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		scenarios++
		dir := filepath.Join(root, entry.Name())
		scenario := readPlotParityScenario(t, dir)
		exit, err := os.ReadFile(filepath.Join(dir, "expected-exit"))
		if err != nil {
			t.Fatal(err)
		}
		expected, err := filepath.Glob(filepath.Join(dir, "expected-*.txt"))
		if err != nil || len(expected) == 0 {
			t.Fatalf("%s holds no expected page (%v)", dir, err)
		}
		for _, file := range expected {
			cols := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(file), "expected-"), ".txt")
			t.Run(entry.Name()+"/"+cols, func(t *testing.T) {
				plotMachine(t)
				pinPlotClock(t, scenario.Now.In(time.FixedZone(scenario.Zone, scenario.UTCOffsetSeconds)))
				t.Setenv("COLUMNS", cols)
				t.Setenv("LINES", strconv.Itoa(scenario.Lines))

				serveLocalPlotDaemon(t, scenario.Local.handler(t, dir), scenario.Boxes.handler(t, dir))

				out, errOut, err := runPlot(t)
				if errOut != "" {
					t.Errorf("stderr = %q, want nothing", errOut)
				}
				switch string(exit) {
				case "0":
					if err != nil {
						t.Errorf("err = %v, want exit 0", err)
					}
				case "1":
					if !errors.Is(err, errPlotNoNumbers) {
						t.Errorf("err = %v, want exit 1 with no numbers", err)
					}
				default:
					t.Fatalf("expected-exit is %q, want 0 or 1", exit)
				}
				want, readErr := os.ReadFile(file)
				if readErr != nil {
					t.Fatal(readErr)
				}
				requireGoldenPage(t, out, string(want))
				pages++
			})
		}
	}
	if scenarios == 0 {
		t.Fatalf("%s holds no scenario directory", root)
	}
	t.Logf("%d pages of %d scenarios under %s are the reference's bytes", pages, scenarios, root)
}

// plotRows carries a window's model pool off the wire. Without it a model
// pool's own week would read as the account's.
func TestPlotTakesNoModelPoolsWeekAsTheAccounts(t *testing.T) {
	rows := plotRows([]remoteServerUsageStatus{{
		ID: "pool-week-only", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true,
		Windows: []accounts.UsageWindow{
			{Name: "spark/primary", Feature: "spark", UsedPercent: 90, LimitWindowSeconds: 604800, ResetAfterSeconds: 3600},
		},
	}})
	m := burnpace.Derive(burnpace.Snapshot{Local: burnpace.Answered(rows...)}, time.Now())
	want := []burnpace.LeftOut{{Provider: "codex", ID: "pool-week-only", Why: burnpace.LeftNoWeeklyWindow}}
	if !slices.Equal(m.LeftOut, want) {
		t.Fatalf("left out = %v, want %v; providers = %v", m.LeftOut, want, m.Providers)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// plotThursday is the clock that every test of sr plot goes by: the headline reads "Thu 07:01".
var plotThursday = time.Date(2026, 11, 19, 7, 1, 36, 0, time.FixedZone("page", -6*3600))

// plotMachine is a machine with a page of 104 columns, no colour and that clock.
func plotMachine(t *testing.T) {
	t.Helper()
	sandboxHostConfig(t)
	for name, value := range map[string]string{"SUBROUTER_CODEX_SERVER": "", "COLUMNS": "104", "LINES": "40", "NO_COLOR": "1"} {
		t.Setenv(name, value)
	}
	plotAt(t, plotThursday)
}

func plotAt(t *testing.T, now time.Time) {
	previous := plotNow
	plotNow = func() time.Time { return now }
	t.Cleanup(func() { plotNow = previous })
}

// serveLocalPlotDaemon is this machine's daemon: its page of its own accounts and that of the boxes, read as sr reads them. It counts
// what it is asked for, and fails the test when that is anything else or carries a credential.
func serveLocalPlotDaemon(t *testing.T, usage, peers http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	asked := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		asked.Add(1)
		switch page := req.Method + " " + req.URL.Path + req.Header.Get("Authorization"); page {
		case "GET /_subrouter/usage-status":
			usage(w, req)
		case "GET " + proxy.PeersUsageStatusPath:
			peers(w, req)
		default:
			t.Errorf("the daemon was asked for %s", page)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL+"/v1")
	previousUsage, previousPeers := fetchLocalDaemonUsage, fetchLocalPeerView
	fetchLocalDaemonUsage, fetchLocalPeerView = srRunner.localDaemonUsageStatuses, srRunner.fetchLocalPeerUsage
	t.Cleanup(func() { fetchLocalDaemonUsage, fetchLocalPeerView = previousUsage, previousPeers })
	return asked
}

// runPlot is sr plot. dials says of each connection whether it may be made.
func runPlot(t *testing.T, dials func(address string) bool) (out, errOut string, err error) {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, to string) (net.Conn, error) {
		if dials != nil && !dials(to) {
			t.Errorf("sr plot dialed %s, which is not the daemon", to)
		}
		return (&net.Dialer{}).DialContext(ctx, network, to)
	}
	var stdout, stderr bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &stdout, errOut: &stderr, client: &http.Client{Transport: transport}}
	err = runner.run(t.Context(), []string{"plot"})
	return stdout.String(), stderr.String(), err
}

// plotWords is a page with every run of white space as one space, so a
// sentence is found whatever its wrapping.
func plotWords(page string) string { return strings.Join(strings.Fields(page), " ") }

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

func plotRow(provider accounts.Provider, id string, used, resetHours float64) proxy.AccountUsageStatus {
	window := accounts.UsageWindow{Name: "7d", UsedPercent: used, LimitWindowSeconds: 604800, ResetAfterSeconds: int64(math.Round(resetHours * 3600))}
	if provider == accounts.ProviderCodex {
		window.Name = "primary"
	}
	return proxy.AccountUsageStatus{
		AccountStatus: proxy.AccountStatus{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: true},
		Windows:       []accounts.UsageWindow{window},
	}
}

func plotRowsBody(t *testing.T, statuses ...proxy.AccountUsageStatus) http.HandlerFunc {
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
	return plotPeersBody(t, wirePeer("home", []proxy.AccountUsageStatus{plotRow(accounts.ProviderClaude, "h-one", 40, 30)},
		true, plotThursday.Add(-5*time.Second), ""))
}

// wirePeer is one peer of the daemon's peer view. nil rows is a peer with no
// body, which the wire sends as null; a zero asOf sends no stamp.
func wirePeer(name string, rows []proxy.AccountUsageStatus, reachable bool, asOf time.Time, linkError string) proxy.PeerUsageView {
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

// The page is drawn from the daemon's two pages and nothing else, whatever box is selected: no box is dialled, nothing on disk changes,
// and no request carries a credential.
func TestPlotAsksOnlyThisMachinesDaemon(t *testing.T) {
	plotMachine(t)
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	boxesHere(t, config.Box{Name: "home", Address: "https://203.0.113.7:31415", AdminToken: "srk_admin-secret"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	asked := serveLocalPlotDaemon(t, plotLocalRows(t), plotHome(t))
	before := snapshotTree(t, os.Getenv("HOME"))
	out, errOut, err := runPlot(t, func(to string) bool {
		return strings.HasPrefix(os.Getenv("SUBROUTER_LOCAL_BASE_URL"), "http://"+to+"/")
	})
	if err != nil || errOut != "" || plotScopes(t, out) != "local + home" || asked.Load() != 2 || strings.Contains(out, "srk_") {
		t.Errorf("%v, after %d requests, %s\n%s", err, asked.Load(), errOut, out)
	}
	if !maps.Equal(before, snapshotTree(t, os.Getenv("HOME"))) {
		t.Errorf("sr plot changed the home folder")
	}
}

// A daemon that has just started reads its accounts anew before it answers, and may take a minute for that.
func TestPlotWaitsForADaemonThatReadsItsAccounts(t *testing.T) {
	plotMachine(t)
	previous := fetchLocalDaemonUsage
	t.Cleanup(func() { fetchLocalDaemonUsage = previous })
	var waits time.Duration
	fetchLocalDaemonUsage = func(_ srRunner, ctx context.Context) ([]proxy.AccountUsageStatus, bool, error) {
		until, _ := ctx.Deadline()
		waits = time.Until(until)
		return nil, true, nil
	}
	_, _, _ = runPlot(t, nil)
	if waits < time.Minute || waits > 2*time.Minute {
		t.Errorf("it waits %v", waits)
	}
}

// What sr plot says of each page that it did not get, or got in part: what is missing is missing in words and never an empty pool, and
// one page costs the other nothing. With no numbers at all it ends with 1 and prints nothing more. No key in an address is shown.
func TestPlotReadsEachAnswerForWhatItIs(t *testing.T) {
	budget := plotUsageBudget
	t.Cleanup(func() { plotUsageBudget = budget })
	rows := []proxy.AccountUsageStatus{plotRow(accounts.ProviderClaude, "h-one", 40, 30)}
	local, home, noBoxes := plotLocalRows(t), plotHome(t), plotPeersBody(t)
	box := func(reachable bool, age time.Duration, reason string) http.HandlerFunc {
		return plotPeersBody(t, wirePeer("home", rows, reachable, plotThursday.Add(-age), reason))
	}
	body := func(accounts string) http.HandlerFunc {
		return plotJSON(`{"peers":[{"name":"home","url":"https://home.example:31416","reachable":true,"as_of":"2026-11-19T13:01:31Z","error":"","accounts":` + accounts + `}]}`)
	}
	unmeasured := proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: "l-cut", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}, SweepCut: true}
	ofAModel := plotRow(accounts.ProviderCodex, "spark-only", 90, 1)
	ofAModel.Windows[0].Name, ofAModel.Windows[0].Feature = "spark/primary", "spark"
	const noLocal = "LOCAL MISSING — this machine's accounts are not in the numbers below "
	const noHome = "HOME MISSING — this machine's peer link to it has no reading, so its accounts are not in the numbers below "
	const noBox = "BOXES MISSING — this machine's daemon did not say how they stand, so their accounts are not in the numbers below "
	for name, test := range map[string]struct {
		local, boxes http.HandlerFunc
		says         string
		scopes       string // "" when there are no numbers
	}{
		"an empty box is an empty pool":              {local, body("[]"), "", "local + home"},
		"a box without a body":                       {local, body("null"), noHome + "(no reading yet)", "local"},
		"a box whose body is no list":                {local, body(`{"a":1}`), noHome + "(its accounts did not decode)", "local"},
		"a box that the daemon cannot reach now":     {local, box(false, 10*time.Minute, "dial tcp: i/o timeout"), "home is a last-good reading — this machine's daemon cannot reach it now (dial tcp: i/o timeout)", "local + home, last good as of 10m ago"},
		"a box that was read long ago":               {local, box(false, 6*time.Hour, "dial tcp: i/o timeout"), "HOME MISSING — this machine's peer link last read it 6h ago, too old to count (dial tcp: i/o timeout)", "local"},
		"a reading of some minutes":                  {local, box(true, 5*time.Minute, ""), "", "local + home, as of 5m ago"},
		"a daemon from before its page":              {plotStatus(404), home, noLocal + "(no usage-status route)", "home"},
		"a daemon that is still reading":             {plotStatus(503), home, "local unreachable — HTTP 503", "home"},
		"a daemon that says nothing":                 {func(_ http.ResponseWriter, req *http.Request) { <-req.Context().Done() }, home, noLocal + "(timeout after 0.3s)", "home"},
		"a daemon from before the page of boxes":     {local, plotStatus(404), "", "local"},
		"a page of the boxes that failed":            {local, plotStatus(500), noBox + "(HTTP 500)", "local"},
		"a page of the boxes that is something else": {local, plotJSON(`{"peers":7}`), noBox + "(its answer did not decode)", "local"},
		"a key in an address":                        {local, box(false, 7*time.Hour, `Get "https://home.example:31416/t/srt_secret/_subrouter/usage-status": EOF`), "/t/[redacted]/", "local"},
		"nothing read":                               {plotStatus(500), noBoxes, "no scope could be read, so there are no numbers to show", ""},
		"nothing measured":                           {plotRowsBody(t, unmeasured), noBoxes, "no scope that answered has a measured account, so there are no numbers to show", ""},
		"only the week of one model":                 {plotRowsBody(t, ofAModel), noBoxes, "1 no weekly window — not in the numbers: spark-only", "local"},
	} {
		t.Run(name, func(t *testing.T) {
			plotMachine(t)
			if plotUsageBudget = budget; strings.Contains(test.says, "timeout after") {
				plotUsageBudget = 300 * time.Millisecond
			}
			serveLocalPlotDaemon(t, test.local, test.boxes)
			out, errOut, err := runPlot(t, nil)
			if !strings.Contains(plotWords(out), test.says) || test.says == "" && strings.Contains(out, "MISSING") || strings.Contains(out, "srt_") || errOut != "" {
				t.Errorf("it does not say %q, or more than that: %s\n%s", test.says, errOut, out)
			}
			if test.scopes == "" {
				var more bytes.Buffer
				if code := commandExit(&more, "sr", err); code != 1 || more.Len() > 0 || strings.Contains(out, "0 accounts") {
					t.Errorf("it ends with %d, %q\n%s", code, more.String(), out)
				}
			} else if err != nil || plotScopes(t, out) != test.scopes {
				t.Errorf("%v, and it is of %q, want %q", err, plotScopes(t, out), test.scopes)
			}
		})
	}
	if got := plotReason(errors.New(`Get "http://u:secret@127.0.0.1:1/x": refused`), time.Second); strings.Contains(got, "secret") {
		t.Errorf("a password in an address: %s", got)
	}
}

var updatePlotGolden = flag.Bool("update-plot-golden", false, "rewrite the pages of sr plot that are this code's own output")

// The whole page of two recorded pools, at two widths. In one, accounts that signed in to a workspace have the ID codex-owner-<hash>,
// also as their address, and their name as the label: on 2026-11-22 the list of what expires named one by 30 characters of its hash.
func TestPlotDrawsACapturedReadAsItsGoldens(t *testing.T) {
	pages, _ := filepath.Glob("testdata/sr_plot_parity/*/expected-*.txt")
	if len(pages) == 0 {
		t.Fatal("there is no recorded page")
	}
	for _, page := range pages {
		folder := filepath.Dir(page)
		var recorded struct {
			Now              time.Time
			UTCOffsetSeconds int `json:"utc_offset_seconds"`
		}
		if err := json.Unmarshal([]byte(readFile(t, filepath.Join(folder, "scenario.json"))), &recorded); err != nil {
			t.Fatal(err)
		}
		plotMachine(t)
		plotAt(t, recorded.Now.In(time.FixedZone("page", recorded.UTCOffsetSeconds)))
		t.Setenv("COLUMNS", strings.TrimSuffix(strings.TrimPrefix(filepath.Base(page), "expected-"), ".txt"))
		serveLocalPlotDaemon(t, plotJSON(readFile(t, filepath.Join(folder, "local.json"))), plotJSON(readFile(t, filepath.Join(folder, "peers.json"))))
		out, errOut, err := runPlot(t, nil)
		if *updatePlotGolden {
			if err := os.WriteFile(page, []byte(out), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if want := readFile(t, page); err != nil || errOut != "" || out != want {
			t.Errorf("%s: %v, %s\n--- want\n%s--- got\n%s", page, err, errOut, want, out)
		}
	}
}

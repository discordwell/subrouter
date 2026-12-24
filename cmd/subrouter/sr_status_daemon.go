package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr status`, bare `sr`, `sr pick`, `sr plot` and the page of one account show
// what this machine's daemon knows: its own accounts, and each box's as its
// link to the box last read them. They work nothing out for themselves, and
// they open no login, no Keychain and no connection but the one to the daemon.
// So they say the same in a shell whose macOS login has ended.

// usagePageBudget is the wait for the daemon's page of its own accounts. It
// reads them anew when its last reading is over 30 s old. A variable only so
// that a test need not wait it out.
var usagePageBudget = 15 * time.Second

const (
	// lastFiguresBudget is the wait for the reading that it has already.
	lastFiguresBudget = 3 * time.Second
	// boxesPageBudget is the wait for its page of the boxes, which it answers
	// within some three seconds, or six with token figures, whatever a box does.
	boxesPageBudget = 15 * time.Second
)

// fetchLocalDaemonUsage, fetchLocalPeerView and fetchLocalNeeds read the daemon's two pages.
// They are variables so that no test of this package reaches the machine's
// real daemon.
var (
	fetchLocalDaemonUsage = srRunner.localDaemonUsageStatuses
	fetchLocalPeerView    = srRunner.fetchLocalPeerUsage
	fetchLocalNeeds       = srRunner.daemonNeeds
)

// localDaemonUsageStatuses is the daemon's page of its own accounts. available
// is false for a daemon from before the route.
func (r srRunner) localDaemonUsageStatuses(ctx context.Context) ([]remoteServerUsageStatus, bool, error) {
	var statuses []remoteServerUsageStatus
	available, err := r.daemonPage(ctx, usageStatusRoute, &statuses)
	return statuses, available, err
}

// fetchLocalPeerUsage is the daemon's page of the boxes. available is false for
// a daemon from before the route, and for an address that is not this machine's.
func (r srRunner) fetchLocalPeerUsage(ctx context.Context) ([]proxy.PeerUsageView, bool, error) {
	if !loopbackEndpoint(localBaseURL()) {
		return nil, false, nil
	}
	var view proxy.PeersUsageStatus
	available, err := r.daemonPage(ctx, proxy.PeersUsageStatusPath, &view)
	return view.Peers, available, err
}

// daemonNeeds is what only the person can do, by what the daemon knows already: it asks
// no provider and no box for this. Nil is that it does not know, or did not answer.
func (r srRunner) daemonNeeds(ctx context.Context) []proxy.Need {
	var view proxy.PeersUsageStatus
	_, _ = r.daemonPage(ctx, proxy.PeersUsageStatusPath+"?snapshot=1", &view)
	return view.Needs
}

// daemonPage reads one page of this machine's daemon, over loopback with no
// credential, or over its drain socket where nothing listens there: a box's
// daemon listens on its tailnet address alone. The page of one account asks for
// the token figures of each too (r.detail). The caller's ctx bounds it.
func (r srRunner) daemonPage(ctx context.Context, path string, into any) (available bool, err error) {
	if r.detail {
		mark := "?"
		if strings.Contains(path, mark) {
			mark = "&"
		}
		path += mark + "detail=1"
	}
	return r.askDaemon(ctx, localDaemon(), http.MethodGet, path, into)
}

func (r srRunner) askDaemon(ctx context.Context, local srServerConfig, method, path string, into any) (available bool, err error) {
	if !loopbackEndpoint(local.URL) {
		// Any other address needs a credential and TLS.
		return false, fmt.Errorf("its address %s is not on this machine", redactedServerURL(local.URL))
	}
	baseURL, err := serverControlBaseURL(ctx, local)
	if err != nil {
		return false, err
	}
	request, err := http.NewRequestWithContext(ctx, method, baseURL+path, nil)
	if err != nil {
		return false, err
	}
	client, err := r.securedRequestClientForServer(local, baseURL, 0)
	if err != nil {
		return false, err
	}
	response, err := client.Do(request)
	if err != nil && nothingListens(err) {
		if socket := drainSocketHere(); socket != "" {
			response, err = drainSocketClient(socket).Do(request)
		}
	}
	if err != nil {
		var transport *url.Error
		if errors.As(err, &transport) {
			err = transport.Err // the address is this machine's, as each message says
		}
		return false, err
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		said := daemonWords(response.Body)
		if said == "" && (response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed) {
			return false, nil
		}
		return false, &adminStatusError{lead: "it answered ", code: response.StatusCode, status: response.Status, said: said}
	}
	if err := json.NewDecoder(response.Body).Decode(into); err != nil {
		return false, fmt.Errorf("its answer did not decode: %w", err)
	}
	return true, nil
}

// drainSocketHere is the drain socket of a daemon on this machine, or "". Where
// SUBROUTER_LOCAL_BASE_URL names a daemon, that one is asked and no other.
func drainSocketHere() string {
	if strings.TrimSpace(os.Getenv("SUBROUTER_LOCAL_BASE_URL")) != "" {
		return ""
	}
	socket, _, err := resolveDrainSocket("", os.Getenv)
	if err != nil {
		return ""
	}
	// Not through a link, as in drainCommand.
	if info, err := os.Lstat(socket); err == nil && info.Mode().Type() != os.ModeSocket || errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return socket
}

func drainSocketClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
}

// daemonWords is what an answer that is not a page says: the message of an
// error object, or a line of text. A router that does not know the path says
// nothing.
func daemonWords(body io.Reader) string {
	text, _ := io.ReadAll(io.LimitReader(body, 4<<10))
	var object struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(text, &object) == nil {
		return object.Error.Message
	}
	said, _, _ := strings.Cut(strings.TrimSpace(string(text)), "\n")
	if strings.HasPrefix(said, "404 page not found") || strings.HasPrefix(said, "<") {
		return ""
	}
	return said
}

// adminStatusError is a read that reached a daemon and got a status that it
// cannot use. The code is data, so that a caller can name the status without
// parsing the message.
type adminStatusError struct {
	lead   string
	code   int
	status string
	said   string
}

func (e *adminStatusError) Error() string {
	if e.said != "" {
		return e.lead + e.status + ": " + e.said
	}
	return e.lead + e.status
}

// noDaemonPage is what a person reads in place of a page that the daemon did
// not give, with what to do. A nil cause is a daemon from before the page.
func (r srRunner) noDaemonPage(cause error) error {
	program := r.programOrSubrouter()
	var status *adminStatusError
	switch {
	case cause == nil:
		// Not "daemon restart": where a supervisor serves, that ends it, and an
		// update puts this command in place seconds before its daemon.
		return errors.New("the daemon that serves this machine is of an older build than this command, and does not answer that. During an update, try again in a minute. If it stays so, deploy the build again")
	case waitedInVain(cause):
		return fmt.Errorf("the daemon of this machine did not answer in %s, so there is nothing to show. Try again in a minute; `%s daemon logs` shows what it is doing.%s",
			usagePageBudget, program, r.boxesByThemselves())
	case errors.As(cause, &status):
		return fmt.Errorf("the daemon of this machine did not say how its accounts stand: %w. `%s daemon logs` says more.%s",
			cause, program, r.boxesByThemselves())
	case errors.Is(cause, fs.ErrPermission):
		return fmt.Errorf("nothing answers at %s, and only root and the daemon's own user may ask a daemon that listens elsewhere: sudo %s status (%w)",
			redactedServerURL(codexProxyRootURL(localBaseURL())), program, cause)
	case nothingListens(cause):
		return fmt.Errorf("no daemon is running on this machine (nothing answers at %s), so there is nothing to show. Start it with: %s daemon start%s",
			redactedServerURL(codexProxyRootURL(localBaseURL())), program, r.boxesByThemselves())
	}
	return fmt.Errorf("the daemon of this machine could not be read: %w", cause)
}

func waitedInVain(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()
}

func nothingListens(err error) bool {
	var dial *net.OpError
	return errors.As(err, &dial) && dial.Op == "dial"
}

// boxesByThemselves names the boxes that `sr server status` can ask while the
// daemon here cannot.
func (r srRunner) boxesByThemselves() string {
	servers, _ := r.configuredRemoteServers()
	if len(servers) == 0 {
		return ""
	}
	commands := make([]string, len(servers))
	for i, server := range servers {
		commands[i] = r.serverCommand() + " status " + server.Name
	}
	return "\nA box answers by itself: " + strings.Join(commands, " or ")
}

// localRows is this machine's accounts, from its daemon. notice is a line that
// belongs above them when they are not its present reading.
func (r srRunner) localRows(ctx context.Context) (rows []srUsageRow, notice string, err error) {
	pageCtx, cancel := context.WithTimeout(ctx, usagePageBudget)
	statuses, available, err := fetchLocalDaemonUsage(r, pageCtx)
	cancel()
	var status *adminStatusError
	if err != nil && (waitedInVain(err) || errors.As(err, &status) && status.code == http.StatusServiceUnavailable) {
		// It is reading them, and that takes long: it has the last reading.
		lastCtx, cancel := context.WithTimeout(ctx, lastFiguresBudget)
		defer cancel()
		var last []remoteServerUsageStatus
		if ok, lastErr := r.daemonPage(lastCtx, usageStatusSnapshotRoute, &last); ok && lastErr == nil {
			return localRowsFromDaemonUsage(last), lastFiguresNotice(last, time.Now()), nil
		}
	}
	if err != nil || !available {
		return nil, "", r.noDaemonPage(err)
	}
	return localRowsFromDaemonUsage(statuses), "", nil
}

// lastFiguresNotice says that a new reading was not to be had, and how old the
// oldest of the figures below it is.
func lastFiguresNotice(statuses []remoteServerUsageStatus, now time.Time) string {
	var oldest time.Time
	for _, status := range statuses {
		if at := status.UsageFetchedAt; !at.IsZero() && (oldest.IsZero() || at.Before(oldest)) {
			oldest = at
		}
	}
	age := "of unknown age"
	if !oldest.IsZero() {
		age = "up to " + formatDuration(int64(now.Sub(oldest).Seconds())) + " old"
	}
	return "The daemon is still reading these accounts. These are its last figures, " + age + "."
}

// localRowsFromDaemonUsage is usageRowsFromServerUsageStatuses for the accounts
// of this machine: a Claude account goes by its profile's name, which every
// command here takes, and a repair is run here.
func localRowsFromDaemonUsage(statuses []remoteServerUsageStatus) []srUsageRow {
	statuses = slices.Clone(statuses)
	for i := range statuses {
		if statuses[i].Provider == accounts.ProviderClaude && strings.TrimSpace(statuses[i].ID) != "" {
			statuses[i].Email = ""
		}
	}
	rows := usageRowsFromServerUsageStatuses(statuses)
	for i := range rows {
		rows[i].fromServer = false
		rows[i].claudeProfile, rows[i].serverClaudeProfile = rows[i].serverClaudeProfile, ""
	}
	return rows
}

// printRowNotes follows a table: the rows whose figures are not a present
// reading, and the Codex accounts that their daemon does not serve.
func printRowNotes(out io.Writer, program string, rows []srUsageRow) {
	var old, unserved []string
	own := 0
	for _, row := range rows {
		if row.first != nil {
			fmt.Fprintf(out, "  %s\n\n", firstWords(displayUsageAccountName(row), usageProvider(row), row.first, time.Now()))
		}
		if row.stale && len(row.windows) > 0 {
			old = append(old, displayUsageAccountName(row))
		}
		if row.servingRefusal != "" {
			reason := codexNotServingReason(row.servingRefusal, row.active)
			if len(row.windows) == 0 {
				reason += ". Its daemon does not read its usage"
			}
			unserved = append(unserved, codexNotServingWords(program, displayUsageAccountName(row), codexRowLoginEmail(row), reason, row.box))
			if !row.fromServer {
				own++
			}
		}
	}
	if len(old) > 0 {
		fmt.Fprintln(out, style(colorEnabled(out), ansiDim, "  not a fresh reading (the daemon's latest read failed or its sweep was cut; "+
			"these show its last good one, up to 15 min old): "+strings.Join(old, ", ")))
	}
	if own >= 2 { // it signs in this machine's accounts and no box's
		unserved = append(unserved, "All at once: "+program+" codex migrate-isolation")
	}
	for _, line := range unserved {
		fmt.Fprintln(out, "  "+line)
	}
	if len(old)+len(unserved) > 0 {
		fmt.Fprintln(out)
	}
}

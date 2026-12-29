package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// srServerConfig is a daemon that sr gives a command: this machine's own, another box through it, or the hosted cmux.
type srServerConfig struct {
	Name string
	// URL is where it is. A box is only named by it: what goes to a box goes through this machine's daemon (AtPath), which has
	// the way there and the token.
	URL string
	// TenantKey is the hosted cmux's.
	TenantKey string
	// AccountImportToken is for this machine's daemon where it has no control.sock, on Windows.
	AccountImportToken string
	// box is its record, with tokens as [secret].
	box *config.Box
	// requestClient reaches this machine's daemon over control.sock.
	requestClient *http.Client
}

// place is where a box is, "" for a server that is none.
func (s srServerConfig) place() string {
	if s.box == nil {
		return ""
	}
	return s.box.Place()
}

// secrets is every credential here, for scrubbing error text.
func (s srServerConfig) secrets() []string {
	secrets := []string{strings.TrimSpace(s.TenantKey), strings.TrimSpace(s.AccountImportToken)}
	if parsed, err := url.Parse(strings.TrimSpace(s.URL)); err == nil {
		secrets = append(secrets, tenantKeyFromURL(parsed))
	}
	return secrets
}

// knowsABox is whether config.json names a box. A command or an option that does nothing without one is brought up only then. A file
// that this user may not read can hold one.
func knowsABox() bool {
	settings, _, _, err := config.Load(daemonFolder())
	return err != nil || len(settings.Boxes) > 0
}

// controlOfBoxes is the client that takes a command for a box to this machine's daemon. A variable for tests.
var controlOfBoxes = func() *http.Client { return localDaemon().requestClient }

// boxes are the other machines that this one's daemon knows. A machine that knows none names none.
func (r srRunner) boxes(ctx context.Context) ([]srServerConfig, error) {
	if !knowsABox() {
		return nil, nil
	}
	report, available, err := fetchSettings(r, ctx, false)
	if err != nil {
		return nil, fmt.Errorf("this machine's daemon, which knows the boxes, does not answer: %w", err)
	}
	if !available {
		return nil, nil
	}
	control := controlOfBoxes()
	var boxes []srServerConfig
	for _, box := range report.Settings.Boxes {
		boxes = append(boxes, srServerConfig{Name: box.Name, URL: box.Address, box: &box, requestClient: control})
	}
	return boxes, nil
}

// noBox says that name is no box, and which there are.
func (r srRunner) noBox(name string, boxes []srServerConfig) error {
	if len(boxes) == 0 {
		return fmt.Errorf("there is no box %q: this machine knows none", name)
	}
	var names []string
	for _, box := range boxes {
		names = append(names, box.Name)
	}
	return fmt.Errorf("there is no box %q. There are: %s", name, strings.Join(names, ", "))
}

// resolveServer is the box or the shared server of that name. A blank name is refused, since `--server ""` is what an unset shell variable gives.
func (r srRunner) resolveServer(name string) (srServerConfig, error) {
	if strings.TrimSpace(name) == "" {
		return srServerConfig{}, errors.New("--server needs the name of a box")
	}
	if shared, ok := sharedServer(name); ok {
		return shared, nil
	}
	boxes, err := r.boxes(context.Background())
	if err != nil {
		return srServerConfig{}, err
	}
	if i := slices.IndexFunc(boxes, func(b srServerConfig) bool { return strings.EqualFold(b.Name, name) }); i >= 0 {
		return boxes[i], nil
	}
	return srServerConfig{}, r.noBox(name, boxes)
}

// explicitServerTarget is the box that the environment names for one command, or "". SUBROUTER_SERVER goes before
// SUBROUTER_CODEX_SERVER, the older name. A local name (isLocalServerName) is this machine.
func explicitServerTarget() string {
	if name := strings.TrimSpace(os.Getenv("SUBROUTER_SERVER")); name != "" {
		return name
	}
	return strings.TrimSpace(os.Getenv("SUBROUTER_CODEX_SERVER"))
}

func explicitLocalServerTarget() bool {
	target := explicitServerTarget()
	return target != "" && isLocalServerName(target)
}

func isLocalServerName(name string) bool {
	return slices.Contains([]string{"", "local", "localhost"}, strings.ToLower(strings.TrimSpace(name)))
}

const hostedServerName = "cmux"

// hostedServer is the hosted cmux of the stored login.
func hostedServer(stored broker.Config) srServerConfig {
	return srServerConfig{Name: hostedServerName, URL: strings.TrimRight(stored.HostedURL, "/"), TenantKey: stored.TenantKey}
}

// sharedServer is a tenant's place on somebody's server: the one of that name, and for "" the one where this user works (works_on).
func sharedServer(name string) (srServerConfig, bool) {
	settings, _, _, _ := config.Load(daemonFolder())
	name = cmp.Or(name, settings.WorksOn)
	for _, one := range settings.SharedServers {
		if strings.EqualFold(one.Name, name) {
			return srServerConfig{Name: one.Name, URL: one.Address, TenantKey: string(one.Key)}, true
		}
	}
	return srServerConfig{}, false
}

// selectedRemoteServer is where an account command goes when not to this machine: the box that the environment names, or the
// hosted cmux while credentials are stored there.
func (r srRunner) selectedRemoteServer() (srServerConfig, bool, error) {
	target := explicitServerTarget()
	if shared, ok := sharedServer(target); ok {
		return shared, true, nil
	}
	if target != "" && !strings.EqualFold(target, hostedServerName) {
		if isLocalServerName(target) {
			return srServerConfig{}, false, nil
		}
		box, err := r.resolveServer(target)
		return box, err == nil, err
	}
	stored, err := cloudModeConfig()
	if err != nil {
		return srServerConfig{}, false, err
	}
	hosted := stored.EffectiveCredentialSource() == broker.CredentialSourceHosted
	return hostedServer(stored), hosted, nil
}

// launchServer is selectedRemoteServer for a launch. An agent runs on this machine's daemon, which takes each chat to the box
// that serves it, so a launch goes to no box by itself.
func (r srRunner) launchServer() (srServerConfig, bool, error) {
	server, ok, err := r.selectedRemoteServer()
	if err == nil && ok && server.box != nil {
		return server, false, launchGoesToNoBox(server.Name)
	}
	if err != nil && explicitServerTarget() != "" {
		err = fmt.Errorf("%w. SUBROUTER_SERVER or SUBROUTER_CODEX_SERVER names it: unset that to launch here", err)
	}
	return server, ok, err
}

func launchGoesToNoBox(name string) error {
	return fmt.Errorf("an agent runs on this machine's daemon, which takes its chats to the boxes: SUBROUTER_SERVER and SUBROUTER_CODEX_SERVER name a box for account commands only, and one of them says %s", name)
}

// localServingServer is this machine's daemon, with the credential that it asks for an account import where it has no control.sock.
func (r srRunner) localServingServer() (srServerConfig, error) {
	server := localDaemon()
	var err error
	server.AccountImportToken, err = secretFromEnvironment("SUBROUTER_ACCOUNT_IMPORT_TOKEN", "SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE")
	if err != nil {
		return srServerConfig{}, fmt.Errorf("load local account-import credential: %w", err)
	}
	return server, nil
}

// serverAdminCall is one admin request.
type serverAdminCall struct {
	method string
	path   string // with any query: /_subrouter/usage-status
	body   []byte
	// header carries the request's non-credential headers (Content-Type).
	header http.Header
	// timeout is the client's when the runner has no client of its own; clientTimeout replaces every client's (a claim waits
	// minutes for its answer).
	timeout, clientTimeout time.Duration
	// protected applies the transport policy of a request with a credential to one without.
	protected bool
}

// serverAdminError is an admin request that got no usable answer. nothingDone: it never reached a handler that could act on it, so
// a reset or an upload certainly did not land.
type serverAdminError struct {
	cause       error
	message     string
	nothingDone bool
}

func (e *serverAdminError) Error() string           { return e.message }
func (e *serverAdminError) Unwrap() error           { return e.cause }
func (e *serverAdminError) requestDidNothing() bool { return e.nothingDone }

func newServerAdminError(server srServerConfig, cause error, nothingDone bool) *serverAdminError {
	return &serverAdminError{cause: cause, message: redactServerRequestError(cause, server).Error(), nothingDone: nothingDone}
}

// requestDidNothing reports an admin request that certainly did nothing.
func requestDidNothing(err error) (nothing, known bool) {
	var admin interface{ requestDidNothing() bool }
	if errors.As(err, &admin) {
		return admin.requestDidNothing(), true
	}
	return false, false
}

// doServerAdmin sends one admin request. An answer is returned as it is, but for a box's refusal of this machine itself, which is
// an error that says what to do.
func (r srRunner) doServerAdmin(ctx context.Context, server srServerConfig, call serverAdminCall) (*http.Response, error) {
	baseURL, err := serverControlBaseURLFor(ctx, server, call.protected)
	if err != nil {
		return nil, newServerAdminError(server, err, true)
	}
	request, err := http.NewRequestWithContext(ctx, call.method, baseURL+call.path, bytes.NewReader(call.body))
	if err != nil {
		return nil, newServerAdminError(server, err, true)
	}
	for key, values := range call.header {
		request.Header[http.CanonicalHeaderKey(key)] = values
	}
	if place := server.place(); place != "" {
		request.Header.Set(proxy.AtPlaceHeader, place)
	}
	if server.AccountImportToken != "" && server.requestClient == nil {
		request.Header.Set("Authorization", "Bearer "+server.AccountImportToken)
	}
	secured, err := r.securedRequestClientForServer(server, request.URL.String(), call.timeout)
	if err != nil {
		return nil, newServerAdminError(server, err, true)
	}
	client := *secured
	if call.clientTimeout > 0 {
		client.Timeout = call.clientTimeout
	}
	var sent atomic.Bool
	response, err := client.Do(request.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Store(true) }})))
	if err != nil {
		return nil, newServerAdminError(server, err, !sent.Load())
	}
	if server.box == nil {
		return response, nil
	}
	return r.answerOfBox(server, call.path, response)
}

func (r srRunner) answerOfBox(server srServerConfig, path string, response *http.Response) (*http.Response, error) {
	refused := func(nothingDone bool, format string, args ...any) (*http.Response, error) {
		_ = response.Body.Close()
		return nil, &serverAdminError{nothingDone: nothingDone, cause: errors.New(response.Status), message: fmt.Sprintf(format, args...)}
	}
	if failed := response.Header.Get(proxy.AtFailedHeader); failed != "" {
		why, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		return refused(failed == proxy.AtNotSent, "%s", strings.TrimSpace(string(why)))
	}
	if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusNotFound {
		return response, nil
	}
	head, _ := io.ReadAll(io.LimitReader(response.Body, 512))
	route, _, _ := strings.Cut(path, "?")
	switch {
	case response.StatusCode == http.StatusUnauthorized && route == usageStatusRoute && server.box.Token != "": // read with that one (handleAtBox)
		return refused(true, "%s refuses this machine's token for turns (401): it is revoked or expired. Mint one there (subrouter token mint <name> --role peer), then: %s box add %s --token-file <file|->",
			server.Name, r.programOrSubrouter(), server.Name)
	case response.StatusCode == http.StatusUnauthorized:
		return refused(true, "%s refuses this machine's admin token (401): it is revoked, expired or no administrator's, or public_admin is off there and this machine is not on its tailnet. `%[2]s box` tells which. Mint one there (subrouter token mint <name> --role admin), then: %[2]s box add %[1]s --admin-token-file <file|->",
			server.Name, r.programOrSubrouter())
	case strings.TrimSpace(string(head)) == "404 page not found":
		return refused(true, "%s does not serve %s (404): public_admin is off there and this machine is not on its tailnet, or its build has no such route", server.Name, route)
	}
	response.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(head), response.Body), Closer: response.Body}
	return response, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// serverControlBaseURL is where a server's /_subrouter routes are: a box's are behind this machine's daemon.
func serverControlBaseURL(ctx context.Context, server srServerConfig) (string, error) {
	return serverControlBaseURLFor(ctx, server, false)
}

func serverControlBaseURLFor(ctx context.Context, server srServerConfig, protected bool) (string, error) {
	if server.box != nil {
		if server.requestClient == nil {
			return "", fmt.Errorf("a command for %s goes through this machine's daemon, which does not answer on %s", server.Name, controlSockName)
		}
		return "http://subrouter" + strings.TrimSuffix(proxy.AtPath, "/") + "/" + server.Name, nil
	}
	base := codexProxyRootURL(server.URL)
	if key := strings.TrimSpace(server.TenantKey); key != "" {
		base += "/t/" + key
	}
	if server.TenantKey == "" && (protected || server.AccountImportToken != "") {
		server.TenantKey = "protected-control-request" // the same transport policy, and no tenant in the path
	}
	return secureTenantServerURL(ctx, base, server)
}

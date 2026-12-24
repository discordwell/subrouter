package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

// What tests call by a shorter name than the program does.

func codexArgs(args []string, baseURL, userEmail, accountID string) []string {
	return codexArgsWithLocalProxyToken(
		args,
		baseURL,
		userEmail,
		accountID,
		"",
	)
}

func formatQuotaWindow(name string, window *accounts.UsageWindow, fetchedAt, now time.Time) string {
	return formatQuotaWindowWith(name, window, fetchedAt, now, false)
}

// sessionEvents returns switch events for one session, oldest first.
func (s sessionLedger) sessionEvents(agent, sessionID string) []sessionSwitchEvent {
	file, err := os.Open(filepath.Join(s.dir, "events.jsonl"))
	if err != nil {
		return nil
	}
	defer file.Close()
	agent = sanitizeLedgerAgent(agent)
	var out []sessionSwitchEvent
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 4096), 1<<20)
	for scanner.Scan() {
		var event sessionSwitchEvent
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		if event.Agent == agent && event.SessionID == sessionID {
			out = append(out, event)
		}
	}
	return out
}

func (r srRunner) requireNativeProxyDataPlane(ctx context.Context, root, proxyToken string) error {
	client := r.client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return r.requireNativeProxyDataPlaneWithClient(ctx, root, proxyToken, client)
}

func (r srRunner) requireNativeProxyAccount(ctx context.Context, server srServerConfig, spec nativeProxySpec) error {
	_, err := r.nativeProxyAccounts(ctx, server, spec)
	return err
}

func startNativeProxyRelay(targetRoot string, spec nativeProxySpec, sessionID, proxyToken, forcedAccountID string) (*nativeProxyRelay, error) {
	transport, err := nativeProxyRelayTransport(targetRoot)
	if err != nil {
		return nil, fmt.Errorf("secure proxy target transport: %w", err)
	}
	return startProxyRelay(targetRoot, spec.route, spec.agent, sessionID, proxyToken, forcedAccountID, "", "", "", transport)
}

func startLocalStoreAttestedProxyRelay(
	targetRoot string,
	route string,
	agent string,
	sessionID string,
	proxyToken string,
	forcedAccountID string,
	preferredAccountID string,
	store accounts.CodexStore,
) (*nativeProxyRelay, error) {
	return startLocalStoreAttestedProxyRelayWithResolver(
		targetRoot, route, agent, sessionID, proxyToken, forcedAccountID,
		preferredAccountID, func() (accounts.CodexStore, error) { return store, nil },
	)
}

func startLocalStoreAttestedProxyRelayWithResolver(
	targetRoot string,
	route string,
	agent string,
	sessionID string,
	proxyToken string,
	forcedAccountID string,
	preferredAccountID string,
	resolveStore func() (accounts.CodexStore, error),
) (*nativeProxyRelay, error) {
	return startLocalStoreAttestedProxyRelayWithResolvers(
		targetRoot, route, agent, sessionID, proxyToken, forcedAccountID,
		preferredAccountID, resolveStore, resolveStore,
	)
}

func startLocalStoreAttestedProxyRelayWithResolvers(
	targetRoot string,
	route string,
	agent string,
	sessionID string,
	proxyToken string,
	forcedAccountID string,
	preferredAccountID string,
	resolveBindingStore func() (accounts.CodexStore, error),
	resolveServingStore func() (accounts.CodexStore, error),
) (*nativeProxyRelay, error) {
	transport, err := localStoreAttestedRelayTransportWithResolvers(targetRoot, resolveBindingStore, resolveServingStore)
	if err != nil {
		return nil, fmt.Errorf("secure local proxy target transport: %w", err)
	}
	return startProxyRelay(targetRoot, route, agent, sessionID, proxyToken, forcedAccountID, preferredAccountID, "", "", transport)
}

func bindLocalServingStore(stateDir string, store accounts.CodexStore, out io.Writer) error {
	return bindLocalServingStoreIfCurrent(context.Background(), stateDir, store, out, localServingStoreExpectation{})
}

func newLocalDataClient(base *http.Client, rawURL string, store accounts.CodexStore) (*http.Client, error) {
	return newLocalDataClientWithResolver(base, rawURL, func() (accounts.CodexStore, error) {
		return store, nil
	})
}

func newLocalDataClientWithResolver(
	base *http.Client,
	rawURL string,
	resolveStore func() (accounts.CodexStore, error),
) (*http.Client, error) {
	return newLocalDataClientWithStoreResolvers(base, rawURL, resolveStore, resolveStore)
}

func claudeSettingsForLocal(path, root string) (routed, configured bool) {
	routed, missing := claudeRoutedSettingsForLocal(path, root)
	return routed, routed && len(missing) == 0
}

// resetRemoteGateCache is test-only: the Once is the production contract, and
// tests need to change HOME/SUBROUTER_STATE_DIR between cases.
func resetRemoteGateCache() {
	remoteGateOnce = sync.Once{}
	remoteGateCurrent = remoteGateVerdict{}
}

// remotePeersFromEnv is the peer set a daemon started now arms from its peers
// file (remotePeerSet), or nil when this machine holds no key or there is no
// peers file (the single-peer variables then apply, unchanged:
// remotePoolFromEnv).
func remotePeersFromEnv(warn io.Writer, stateDir string) []*proxy.RemotePool {
	set := remotePeerSet(warn, "", stateDir, context.Background(), "", nil)
	if set == nil {
		return nil
	}
	peers, present := set.Peers()
	if !present {
		return nil
	}
	return peers
}

func readSystemdAdminToken(input io.Reader) (string, error) {
	tokens, err := readSystemdTokens(input, 1)
	if err != nil {
		return "", err
	}
	return tokens[0], nil
}

func tailscaleServerURL(serverURL string, node tailscaleNodeStatus) (string, error) {
	candidates, err := tailscaleServerURLs(serverURL, node)
	if err != nil {
		return "", err
	}
	return candidates[0], nil
}

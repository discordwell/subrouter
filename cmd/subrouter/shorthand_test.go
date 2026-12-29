package main

import (
	"context"
	"fmt"
	"net/http"
	"time"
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
	return startProxyRelay(targetRoot, spec.route, spec.agent, sessionID, proxyToken, forcedAccountID, "", "", transport)
}

func claudeSettingsForLocal(path, root string) (routed, configured bool) {
	routed, missing := claudeRoutedSettingsForLocal(path, root)
	return routed, routed && len(missing) == 0
}

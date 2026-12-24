package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/discordwell/subrouter/internal/broker"
)

// readProxyToken reads the cloud config and the secret that a caller must show, and refuses an address that others reach without one.
func (w *worker) readProxyToken() (err error) {
	cloudConfigFile := strings.TrimSpace(*w.cloudConfigPath)
	if cloudConfigFile == "" {
		cloudConfigFile, err = broker.DefaultConfigPath()
		if err != nil {
			return fmt.Errorf("load cmux.com config: %w", err)
		}
	}
	w.cloudConfig, err = broker.LoadConfig(*w.cloudConfigPath)
	if err != nil {
		return fmt.Errorf("load cmux.com config %s, which holds the proxy token: %w", cloudConfigFile, err)
	}
	if strings.TrimSpace(*w.cloudBaseURL) != "" {
		w.cloudConfig.BaseURL = *w.cloudBaseURL
	}
	if strings.TrimSpace(*w.cloudCredentialSource) != "" {
		w.cloudConfig.CredentialSource = broker.CredentialSource(*w.cloudCredentialSource)
	}
	w.cloudConfig = w.cloudConfig.Normalized()
	if err := w.cloudConfig.Validate(); err != nil {
		return fmt.Errorf("configure cmux.com client: %w", err)
	}
	if w.cloudConfig.EffectiveCredentialSource() == broker.CredentialSourceTeam &&
		w.cloudConfig.LoggedIn() &&
		w.cloudConfig.TeamID == "" {
		return errors.New("cmux.com login has no selected team; run 'sr team use <team>'")
	}
	if w.cloudConfig.EffectiveCredentialSource() == broker.CredentialSourceTeam &&
		!w.cloudConfig.TeamModeReady() {
		return errors.New("team credential storage requires login and a hosted tenant; run 'sr login'")
	}
	if *w.multiTenant {
		if w.localProxyToken, err = secretFromEnvironment("SUBROUTER_PROXY_TOKEN", "SUBROUTER_PROXY_TOKEN_FILE"); err != nil {
			return err
		}
	}
	// The same argument as for the admin token (readSecrets), applied to the surface that
	// spends money instead of the one that leaks information -- and it has to
	// live here rather than beside that guard, because the proxy secret is not
	// resolved until this point.
	//
	// The gate itself asks a caller from another machine for a token whatever
	// is configured (proxy.Server.needsNoToken). On 2026-08-13 it did not, and
	// a box bound to a tailnet address served every subscription to the whole
	// tailnet for a day, because SUBROUTER_ADMIN_TOKEN was set and nothing said
	// that the proxy token was not. A tailnet is no trust boundary: it is
	// however many devices the ACLs admit, plus anyone those devices share a
	// node with. So an address that others reach still needs a token to start.
	if !*w.allowUnauthenticatedProxy && bindAddrRequiresAdminToken(*w.addr) && !w.anyToken() {
		return fmt.Errorf(
			"refusing to bind %s: no token is good here, so no other machine could use it. Mint one for each caller (subrouter token mint), listen on a loopback address, or pass --allow-unauthenticated-proxy to serve every host that reaches this address without any credential",
			*w.addr,
		)
	}
	return nil
}

package main

import (
	"errors"
	"fmt"
	"os"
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
	cloudConfigExists := false
	if info, statErr := os.Stat(cloudConfigFile); statErr == nil && info.Mode().IsRegular() {
		cloudConfigExists = true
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
	if w.cloudConfig.TeamModeReady() &&
		strings.TrimSpace(w.cloudConfig.LocalProxyToken) == "" {
		return errors.New("team credential storage has no local proxy secret; run 'sr setup' to repair it")
	}
	// The same fail-loud stance for local storage: a config file that selects
	// local storage but holds no proxy secret means some writer skipped the
	// key ceremony, and serving unauthenticated (or minting here, behind the
	// clients' backs) is how machines got bricked. A machine with no config
	// file at all still serves unenforced, exactly as before.
	if w.cloudConfig.EffectiveCredentialSource() == broker.CredentialSourceLocal &&
		cloudConfigExists &&
		strings.TrimSpace(w.cloudConfig.LocalProxyToken) == "" {
		return errors.New("local credential storage has no local proxy secret; run 'sr setup' to repair it")
	}
	w.localProxyToken = cloudServerProxyToken(w.cloudConfig)
	configuredProxyToken, err := secretFromEnvironment("SUBROUTER_PROXY_TOKEN", "SUBROUTER_PROXY_TOKEN_FILE")
	if err != nil {
		return err
	}
	if configuredProxyToken != "" {
		if w.localProxyToken != "" && w.localProxyToken != configuredProxyToken {
			return errors.New("configured proxy secret does not match the cloud config proxy secret")
		}
		w.localProxyToken = configuredProxyToken
	}
	// The same argument as for the admin token (readSecrets), applied to the surface that
	// spends money instead of the one that leaks information -- and it has to
	// live here rather than beside that guard, because the proxy secret is not
	// resolved until this point.
	//
	// localProxyAuthorized opens with `if token == "" { return true }`, with no
	// reference to the bind address. So an unset proxy token on a non-loopback
	// bind hands /v1/messages to every host that can reach the port: they spend
	// the pool's subscription accounts with no credential of their own, and the
	// response even names which account paid for it. A tailnet is not a
	// trust boundary here -- it is however many devices the ACLs admit, plus
	// anyone those devices share a node with.
	//
	// This was found the hard way: a box bound to a tailnet address booted
	// happily for a day because SUBROUTER_ADMIN_TOKEN was set, while the proxy
	// sat wide open and nothing said so. The admin check was written for
	// exactly this hazard and stopped one endpoint short of the expensive one.
	if !*w.allowUnauthenticatedProxy && strings.TrimSpace(w.localProxyToken) == "" &&
		bindAddrRequiresAdminToken(*w.addr) {
		return fmt.Errorf(
			"refusing to bind %s without a proxy token: every host that can reach this address would be able to spend the pooled subscription accounts through /v1/messages without any credential. Set SUBROUTER_PROXY_TOKEN (or SUBROUTER_PROXY_TOKEN_FILE), bind a loopback address, or pass --allow-unauthenticated-proxy to accept an unsecured deployment",
			*w.addr,
		)
	}
	return nil
}

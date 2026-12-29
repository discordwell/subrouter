package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/stackauth"
)

// readHostedLogin reads the settings of hosted tenants: the public URL and the Stack login.
func (w *worker) readHostedLogin() (err error) {
	if *w.publicURL == "" {
		*w.publicURL = strings.TrimSpace(os.Getenv("SUBROUTER_PUBLIC_URL"))
	}
	if *w.stackAPIURL == "" {
		*w.stackAPIURL = strings.TrimSpace(os.Getenv("SUBROUTER_STACK_API_URL"))
	}
	if *w.stackAPIURL == "" {
		*w.stackAPIURL = stackauth.DefaultAPIURL
	}
	if *w.stackProjectID == "" {
		*w.stackProjectID = strings.TrimSpace(os.Getenv("SUBROUTER_STACK_PROJECT_ID"))
	}
	if *w.stackPublishableClientKey == "" {
		*w.stackPublishableClientKey = strings.TrimSpace(os.Getenv("SUBROUTER_STACK_PUBLISHABLE_CLIENT_KEY"))
	}
	*w.stackTenantKeySecret, err = secretValue(
		*w.stackTenantKeySecret,
		"SUBROUTER_STACK_TENANT_KEY_SECRET",
		"SUBROUTER_STACK_TENANT_KEY_SECRET_FILE",
	)
	if err != nil {
		return err
	}
	*w.stackTenantDeleteToken, err = secretValue(
		*w.stackTenantDeleteToken,
		"SUBROUTER_STACK_TENANT_DELETE_TOKEN",
		"SUBROUTER_STACK_TENANT_DELETE_TOKEN_FILE",
	)
	if err != nil {
		return err
	}
	stackLoginValues := []string{
		*w.stackProjectID,
		*w.stackPublishableClientKey,
		*w.stackTenantKeySecret,
	}
	stackLoginConfigured := 0
	for _, value := range stackLoginValues {
		if value != "" {
			stackLoginConfigured++
		}
	}
	if stackLoginConfigured != 0 && stackLoginConfigured != len(stackLoginValues) {
		return errors.New("hosted Stack login requires all of --stack-project-id, --stack-publishable-client-key, and --stack-tenant-key-secret (or their SUBROUTER_STACK_* environment or secret-file equivalents)")
	}
	if *w.stackTenantKeySecret != "" && len(*w.stackTenantKeySecret) < 32 {
		return errors.New("--stack-tenant-key-secret or SUBROUTER_STACK_TENANT_KEY_SECRET must be at least 32 bytes")
	}
	if *w.stackTenantDeleteToken != "" && len(*w.stackTenantDeleteToken) < 32 {
		return errors.New("--stack-tenant-delete-token or SUBROUTER_STACK_TENANT_DELETE_TOKEN must be at least 32 bytes")
	}
	*w.publicURL, err = normalizePublicSubrouterURL(*w.publicURL)
	if err != nil {
		return err
	}
	return nil
}

// openTenants puts the tenants, when there are any, in front of the server.
func (w *worker) openTenants() error {
	w.multiTenantHandler = &proxy.MultiTenant{
		Base:              w.server,
		Registry:          w.tenantRegistry,
		ForgetTranscripts: w.forgetTranscripts,
		Enabled:           *w.multiTenant,
		PublicURL:         *w.publicURL,
	}
	if *w.stackProjectID != "" {
		stackHTTPClient := &http.Client{Timeout: 15 * time.Second}
		w.multiTenantHandler.StackVerifier = &stackauth.Verifier{
			APIURL: *w.stackAPIURL, ProjectID: *w.stackProjectID,
			HTTPClient: stackHTTPClient,
		}
		w.multiTenantHandler.StackTeams = &stackauth.Client{
			APIURL: *w.stackAPIURL, ProjectID: *w.stackProjectID,
			PublishableClientKey: *w.stackPublishableClientKey,
			HTTPClient:           stackHTTPClient,
		}
		w.multiTenantHandler.StackProjectID = *w.stackProjectID
		w.multiTenantHandler.StackTenantKeySecret = []byte(*w.stackTenantKeySecret)
		w.multiTenantHandler.StackTenantDeleteToken = []byte(*w.stackTenantDeleteToken)
		if *w.stackLegacyKeyGrace != 0 {
			until, err := w.tenantRegistry.LegacyKeysUntil(time.Now(), *w.stackLegacyKeyGrace)
			if err != nil {
				return fmt.Errorf("--stack-legacy-key-grace: %w", err)
			}
			w.multiTenantHandler.LegacyKeysUntil = until
			if time.Now().Before(until) {
				slog.Warn("a team's key from before keys named their rights opens everything of its team until then", "until", until.Format(time.RFC3339))
			} else {
				slog.Info("--stack-legacy-key-grace is over; a team's key from before keys named their rights opens nothing", "since", until.Format(time.RFC3339))
			}
		}
	}
	return nil
}

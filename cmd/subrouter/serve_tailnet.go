package main

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/discordwell/subrouter/internal/tailnet"
)

// readTailnet prepares the check of a caller's tailnet identity, when it is on, and the lookup that names a caller for the token counts.
func (w *worker) readTailnet() error {
	// Tailnet authentication is for self-hosted servers whose port is already
	// restricted to a tailnet by ACL. It is deliberately incompatible with
	// multi-tenant mode: a shared cloud deployment authenticates tenants, not
	// network peers, and must never fall back to trusting a network boundary.
	// Off by default, and never with an empty allowlist (tailnetAllowlistRefusal).
	if access := w.settings.TailscaleAccess; len(access.Users)+len(access.Tags) > 0 {
		if *w.multiTenant {
			return errors.New("access by Tailscale identity cannot be combined with --multi-tenant")
		}
		resolver, err := tailnet.NewResolver(*w.tailscaleCLI)
		if err != nil {
			return fmt.Errorf("tailscale auth: %w", err)
		}
		authorizer := &tailnet.Authorizer{
			Resolver: resolver,
			Users:    access.Users,
			Tags:     access.Tags,
		}
		w.tailnetAuthorizer = authorizer
		w.tokenUsageWhoIs = resolver
		slog.Info(
			"tailnet authentication enabled",
			"cli", resolver.CLIPath,
			"users", strings.Join(authorizer.Users, ","),
			"tags", strings.Join(authorizer.Tags, ","),
		)
	}

	if w.tokenUsageWhoIs == nil && !*w.multiTenant {
		// Token usage labels tailnet peers that send no client header by
		// their node name. Without a tailscale CLI they are "unknown".
		if resolver, err := tailnet.NewResolver(*w.tailscaleCLI); err == nil {
			w.tokenUsageWhoIs = resolver
		}
	}
	return nil
}

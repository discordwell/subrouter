package main

import (
	"context"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

// startClaims starts the passes that start a week, read when Codex resets end, and claim resets.
func (w *worker) startClaims(activeGenerationCtx context.Context) {
	// PATCHES §90: each pass reads the scores the usage reads already
	// published, so it adds no usage fetch; SUBROUTER_SELF_START_WEEK=0 keeps
	// every pass empty.
	go w.server.RunSelfStartWeek(activeGenerationCtx, selfStartScanInterval)
	// PATCHES §91.1: each pass reads the counts the last sweep published and
	// only reads the credit list.
	go w.server.RunCodexResetExpiryReader(activeGenerationCtx, codexResetExpiryScanInterval)
	// PATCHES §93.1: the reading moment. Each pass reads the rows the usage
	// reads already published; SUBROUTER_AUTO_RESET=0 keeps every pass empty.
	go w.server.RunAutoReset(activeGenerationCtx, autoResetScanInterval)
}

// resetCreditSearchInterval is how often the daemon looks for a Codex reset that is worth using.
const resetCreditSearchInterval = time.Hour

// startResetCreditSpender starts the hourly search for a Codex reset that is worth using.
func (w *worker) startResetCreditSpender(activeGenerationCtx context.Context) {
	// Find reset credits worth spending now (see proxy.planResetCreditSpends)
	// and log them; automatic resets alone redeem. Off with --fetch-usage=false, since it reads live
	// usage, and whenever tenant routing is active: --multi-tenant, or tenants
	// exist (checked each sweep, so a tenant added later stops it too). An
	// unreadable registry counts as active.
	if *w.fetchUsage && !*w.multiTenant {
		tenantRoutingActive := func() bool {
			tenants, err := w.tenantRegistry.List()
			return err != nil || len(tenants) > 0
		}
		go w.server.RunResetCreditSpender(activeGenerationCtx, proxy.ResetCreditAutospendWarn, resetCreditSearchInterval, tenantRoutingActive)
	}
}

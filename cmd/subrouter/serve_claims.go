package main

import "context"

// startClaims starts the passes that start a week, read when Codex resets end, and claim resets.
func (w *worker) startClaims(activeGenerationCtx context.Context) {
	// PATCHES §90: each pass reads the scores the usage reads already
	// published, so it adds no usage fetch; no start_codex_weeks keeps
	// every pass empty.
	go w.server.RunSelfStartWeek(activeGenerationCtx, selfStartScanInterval)
	// PATCHES §91.1: each pass goes by the counts of the usage pages, and reads
	// a list of Codex credits only where they contradict the one that is known.
	go w.server.RunCodexCreditReader(activeGenerationCtx, codexCreditScanInterval)
	// PATCHES §93.1: the reading moment. Each pass reads the rows the usage
	// reads already published.
	go w.server.RunAutoReset(activeGenerationCtx, autoResetScanInterval)
}

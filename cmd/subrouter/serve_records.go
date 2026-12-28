package main

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/discordwell/subrouter/internal/ledger"
	"github.com/discordwell/subrouter/internal/proxy"
)

// serveRecords is what this daemon writes down about the turns it serves.
type serveRecords struct {
	tokenUsage   *proxy.TokenUsageRecorder
	usageHistory *proxy.UsageHistory
	errorEvents  *proxy.ErrorEventLog
	ledger       *proxy.AccountLedger
}

// startRecords starts the token counts, the history of the meters and the log of failures. tokenUsageCtx lasts as long as the process.
func (w *worker) startRecords(tokenUsageCtx context.Context) {
	w.tokenUsage = proxy.NewTokenUsageRecorder(filepath.Join(filepath.Dir(*w.sessionPath), "token-usage.jsonl"), w.tokenUsageWhoIs)
	w.tokenUsage.RunFlushLoop(tokenUsageCtx)
	// Same lifetime as token usage, and beside it in the folder of
	// --sessions: only this daemon's own accounts feed it (PATCHES §92.1).
	if w.accountRef != nil {
		w.usageHistory = proxy.NewUsageHistory(filepath.Join(filepath.Dir(*w.sessionPath), proxy.UsageHistoryFile), slog.Default())
		w.accountRef.SetUsageHistory(w.usageHistory)
		w.usageHistory.RunFlushLoop(tokenUsageCtx)
		w.ledger = proxy.NewAccountLedger(filepath.Join(filepath.Dir(*w.sessionPath), ledger.File), w.accountRef, w.tokenUsage)
		go w.ledger.Run(tokenUsageCtx)
	}
	// Same lifetime as token usage: a retiring worker still records the
	// failures of the streams it finishes.
	w.errorEvents = proxy.NewErrorEventLog(filepath.Join(filepath.Dir(*w.sessionPath), "error-events.jsonl"), slog.Default())
	go w.errorEvents.Run(tokenUsageCtx)
}

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
	"github.com/discordwell/subrouter/internal/tenant"
	"github.com/discordwell/subrouter/session"
)

// worker is one run of serve: what each lane has read, opened and started. serve fills it from top to bottom.
type worker struct {
	serveFlags
	serveSettings
	serveUpstreams
	serveAccounts
	firstReading firstReading
	serveFallbacks
	serveTranscripts
	serveRecords

	onlyHere           atomic.Bool // other machines are refused (serveOnlyHere)
	cloudConfig        broker.Config
	localProxyToken    string
	credentialBroker   proxy.CredentialBroker
	outboundTransport  *http.Transport
	store              *session.Store
	machinePolicy      *proxy.MachinePolicy
	bedrockConfig      *proxy.BedrockConfig
	tailnetAuthorizer  proxy.TailnetAuthorizer
	tokenUsageWhoIs    proxy.TokenUsageWhoIs
	claudeSock         *claudeSocket
	tenantRegistry     *tenant.Registry
	multiTenantHandler *proxy.MultiTenant

	server       proxy.Server
	publicServer *http.Server
	chosen       chan struct{} // closed when a supervisor that hands over its sockets says that this worker is the one
}

// serve runs one worker. The order matters twice. At the start the first bad setting is the one that is reported, and a lane
// finds what the ones before it have opened. At the end, what a start function leaves running is ended here and nowhere else:
//
//   - A signal stops the background passes and drains the listeners and control.sock (shutdownOnSignal).
//   - Then the token counts, the meters' history and the transcripts are written for the last time, below.
//   - Then the deferred calls run, the last one first: the drain socket, the Claude socket, the public listener, the front,
//     the sessions, the records' loops, the background passes once more for a return without a signal.
func serve(args []string) error {
	w := &worker{chosen: make(chan struct{})}
	go w.leaveWithoutSupervisor()
	if err := w.readFlags(args); err != nil {
		return err
	}
	if words := w.notKnown(); len(words) > 0 {
		slog.Warn("this build does not know these words of its command line, and runs without them", "words", strings.Join(words, " "), "do", "take them out of the service: sr setup writes a person's anew without them, and a server has them in SUBROUTER_EXTRA_ARGS")
	}
	// Said first, before anything else can fail: a daemon that exposes admin on
	// its internet-facing listener says so at the top of every start.
	if err := w.readSettings(); err != nil {
		return err
	}
	if w.settings.PublicAdmin {
		warnPublicAdmin(slog.Default(), *w.publicAddr)
	}
	for _, read := range []func() error{
		w.readTranscriptSettings,
		w.readSecrets,
		w.readHostedLogin,
		w.readUpstreams,
		w.setRules,
		w.readProxyToken,
		w.readFallbacks,
		w.openStore,
		w.readMachineSharing,
		w.openAccounts,
	} {
		if err := read(); err != nil {
			return err
		}
	}

	activeGenerationCtx, stopActiveGenerationTasks := context.WithCancel(context.Background())
	defer stopActiveGenerationTasks()
	w.prepareScores()
	if err := w.openBedrock(); err != nil {
		return err
	}
	if err := w.readTailnet(); err != nil {
		return err
	}
	// Not activeGenerationCtx: a retiring worker still finishes its streams,
	// and their usage must keep flushing until the process exits.
	tokenUsageCtx, stopTokenUsage := context.WithCancel(context.Background())
	defer stopTokenUsage()
	w.startRecords(tokenUsageCtx)
	if err := w.openTranscripts(); err != nil {
		return err
	}
	// The opt-in Claude Code socket (PATCHES section 29). Read before the proxy
	// server exists so its health can report it; opened just before serving,
	// once the private http.Server it shares exists.
	w.claudeSock = newClaudeSocket(w.settings.ClaudeSocket, w.claudeSocketEnv)
	w.buildServer(activeGenerationCtx)
	w.server.Lifecycle.FollowMemory(machineMemory("MemTotal"), func() int64 { return machineMemory("MemAvailable") })
	defer saveSessionsBehind(w.store, w.server.Lifecycle.Leaving(), slog.Default())()
	stopFront, err := startFront(&w.server, filepath.Dir(*w.sessionPath), *w.publicAddr)
	if err != nil {
		return err
	}
	defer stopFront()
	if err := w.server.ValidateCredentialUpstreams(); err != nil {
		return err
	}
	if w.credentialBroker == nil {
		w.server.WarnControlPlaneIdentity(context.Background())
	}
	go w.followSettings(activeGenerationCtx)
	w.startTranscriptSync()
	w.startScores(activeGenerationCtx)

	go w.server.RunPaceSampler(activeGenerationCtx, paceSampleInterval)
	w.startClaims(activeGenerationCtx)
	go w.server.RunSharedClients(activeGenerationCtx)
	// PATCHES §102.2: after a landed claim whose own read did not read the
	// account's saved resets, each pass reads it again once the provider's
	// hold-off ends. Off with --fetch-usage=false, since it reads usage.
	if *w.fetchUsage {
		go w.server.RunClaimFollowUps(activeGenerationCtx, claimFollowUpScanInterval)
	}

	// No upstream idle score refresher (RunUsageScoreRefresher, #378): PATCHES
	// 44.3 took #378's hand-off only. The auto-switch sweep and the usage-status
	// reads keep an idle pool's scores minutes old, and a TTL loop would refresh
	// every account's token and fetch its usage around the clock.

	w.tenantRegistry = tenant.NewRegistry(storepath.StateDir())

	if err := w.openTenants(); err != nil {
		return err
	}
	signals, stopSignals := askForSignals()
	defer stopSignals()
	httpServer := w.privateServer()
	if err := w.startPublicListener(); err != nil {
		return err
	}
	if w.publicServer != nil {
		// Only the backstop for serve returning WITHOUT a signal (a failed
		// private bind, say). On SIGTERM the public server drains with the
		// private one (shutdownOnSignal) before this runs: a Close here was
		// the whole shutdown until PATCHES §38, and it cut every stream in
		// flight on this listener -- the peer and public traffic -- the moment
		// the private side, often idle, finished.
		defer w.publicServer.Close()
	}
	w.logListening()
	guard := w.inheritedListenerGuard()
	w.startNewAddress(httpServer, guard)
	if err := w.serveHanded(httpServer, guard); err != nil {
		return err
	}
	// Soft by design: a socket that cannot open is logged and reported in
	// health, and TCP serves regardless (claude_socket.go).
	w.claudeSock.startGuarded(httpServer, slog.Default())
	defer w.claudeSock.close()
	// The drain socket (PATCHES section 38.1), for the scripts that deploy.
	// Soft like the Claude socket. Deferred, so it answers drain-status through
	// the SIGTERM drain and closes only when serve returns.
	drainSock := startDrainSocket(os.Getenv, w.server.DrainSocketHandler(drainSocketCaller), slog.Default())
	defer drainSock.close()
	controlSock := w.openControlSock()
	defer controlSock.close()
	serveErr := listenAndServeWithSignals(httpServer, w.beside(controlSock), w.server.Lifecycle, *w.shutdownTimeout, slog.Default(), w.orOnlyHere(guard), signals, stopActiveGenerationTasks)
	if err := w.tokenUsage.Flush(); err != nil {
		slog.Warn("token usage flush at shutdown failed", "error", err)
	}
	// The history's one last write, after the drain; its flush loop writes
	// nothing when it stops. A failure was already logged by the history.
	_ = w.usageHistory.Close()
	// Transcript events are buffered; write them out once the server has
	// drained so a graceful stop loses nothing.
	if err := errors.Join(w.server.Transcripts.Close(), w.multiTenantHandler.Close()); err != nil {
		slog.Warn("flush of transcripts and tenants on shutdown failed", "error", err)
	}
	return serveErr
}

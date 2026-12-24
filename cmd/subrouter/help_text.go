package main

import "fmt"

func usage(program string) {
	fmt.Print(visibleUsageText(program))
}

// visibleUsageText is usageText with the gated commands removed when this
// machine holds no key. usageText itself stays whole -- see srRunner.helpText
// for why the constant is not the thing that changes.
func visibleUsageText(program string) string {
	text := usageText(program)
	if remoteUnlocked() {
		return text
	}
	return stripRemoteHelp(text, program)
}

func usageText(program string) string {
	if program == "" {
		program = "subrouter"
	}
	return fmt.Sprintf(`%[1]s routes AI coding-agent traffic across subscription accounts.

Getting started:
  %[1]s login              Sign in to cmux.com with Stack Auth and choose a team
  %[1]s setup              Install and start the local proxy daemon, then verify it
  %[1]s setup --storage local
                           Set up this machine without shared credentials
  %[1]s doctor             Diagnose login, team vault, daemon, and local egress
  %[1]s cleanup            Remove the local daemon (--yes to apply, --purge for local credentials)
  %[1]s version            Print build version, commit, and build date
%[3]s
Credential storage:
  %[1]s storage            Show the active credential source
  %[1]s storage hosted     Use credentials hosted for the selected Stack team
  %[1]s storage local      Keep and use credentials only on this machine
  %[1]s storage legacy     Use the selected legacy remote Subrouter server

Team vault management:
  %[1]s team list          List Stack Auth teams
  %[1]s team current       Show the selected team
  %[1]s team use <team>    Select the team whose credentials this machine leases
  %[1]s account list       List credentials shared with the selected team
  %[1]s account add <codex|claude|openai-key|anthropic-key>
                           Add one credential to the selected team vault
  %[1]s account import --only <label> [--dry-run]
                           Copy one local credential for a canary
  %[1]s account import --all --dry-run
                           Copy local credentials into the selected team vault
  %[1]s account import --all --yes
                           Confirm the reviewed bulk upload
  %[1]s account repair <id>
                           Replace a broken shared credential in place
  %[1]s account remove <id>
  %[1]s logout             Revoke this machine's cmux.com session

%[2]s
Usage:
  %[1]s                    Show usage across all configured providers
                           Local accounts first, then each server its daemon reaches
  %[1]s add                Add an account; asks whether it is Codex or Claude
  %[1]s add codex [<email>] [--device-auth]
                           The same as %[1]s codex add
  %[1]s add claude <name>  Add a Claude profile from a 1-year setup token (same as %[1]s claude add)
                           With a selected server the token is also copied there
  %[1]s addr claude [<name>]
                           Add a Claude profile with the browser OAuth login: a refresh token
                           (same as %[1]s claude addr / %[1]s claude login). It stays on this machine
                           When exactly one server already holds that name, it MOVES there
  %[1]s claude move <name> [<server>]
                           MOVE a Claude profile to a server: upload, verify, remove the local copy;
                           --cancel [--force] keeps one whose move did not finish
  %[1]s claude rename <old> <new>
                           Re-label a local Claude profile
  %[1]s claude remove <name> --server <server>
                           Remove a Claude account from a server
  %[1]s add-key            Add an API key account
  %[1]s g [email]          Switch active account and restart Codex.app
  %[1]s gui [email]        Switch active account and restart Codex.app
  %[1]s gui-switch [email] Switch active account and restart Codex.app
  %[1]s status [--json]    Show usage across all configured providers (non-interactive)
  %[1]s status <account>   Show one account: its resets, tokens and what they would cost
  %[1]s status --why       Show every account in the router's order, and why it takes new chats or not
  %[1]s status <chat id>   Show the account of a chat, since when, and why (--chat: of this one)
  %[1]s plot               Chart 7-day burn pace per provider, with its ceiling
                           and the unspent accounts expiring soonest
  %[1]s plot --json        Print what is spent an hour, what would have to be, and what is lost
  %[1]s agent claude|codex -m MODEL -e EFFORT -f BRIEF.md
                           Start another agent through the pool and print its answer
                           as JSON. %[1]s agent help has the options
  %[1]s agent resume|wait|stop <ID>
                           Go on with an agent, wait for it, or stop it
  %[1]s agent list         List the last 20
  %[1]s qwen login [--console-account <email-or-label>] <account>
                           Authorize live Qwen Token Plan quota status
  %[1]s qwen [args]        Launch Qwen Code through the selected Token Plan pool
  %[1]s qwen --account [account] [-- args]
                           Pin one Qwen account with no account failover
  %[1]s qwen proxy [args]  Explicit launcher alias for %[1]s qwen
  %[1]s kimi login <label> Add an isolated Kimi subscription account
  %[1]s kimi [args]        Launch Kimi Code through the selected Kimi pool
  %[1]s kimi --account [account] [-- args]
                           Pin one Kimi account with no account failover
  %[1]s kimi proxy [args]  Explicit launcher alias for %[1]s kimi
  %[1]s kimi list          List Kimi CLI and managed subscription accounts
  %[1]s kimi remove <label>
                           Remove one managed Kimi subscription account
  %[1]s reset [email]      Redeem a rate-limit reset credit (best candidate, or --all)
  %[1]s claude reset <name|email>
                           Claim a Claude account's one saved usage-limit reset now (same as
                           %[1]s reset claude <name|email>); asks first only when the week has
                           more than 10%% left or rolls within a day

  %[1]s remote -v          List local, cmux hosted, and self-hosted remotes
  %[1]s remote use local   Route agents through this computer
  %[1]s remote use cmux    Route agents through hosted cmux
  %[1]s remote add <name> <url>
                           Add a self-hosted Subrouter
  %[1]s remote use <name>  Route agents through a self-hosted Subrouter

  %[1]s daemon start       Start this machine's local proxy
  %[1]s daemon stop        Stop this machine's local proxy
  %[1]s daemon restart     Restart this machine's local proxy
  %[1]s daemon status      Show local proxy health
  %[1]s daemon logs        Follow local proxy logs

  %[1]s server             Manage legacy remote Subrouter servers
  %[1]s server up          Compatibility alias for daemon start
  %[1]s server down        Compatibility alias for daemon stop
  %[1]s server restart     Compatibility alias for daemon restart
  %[1]s server status      Compatibility health view
  %[1]s server add <name> --url <url> [--default]
  %[1]s server use <name|local> [--no-codex-config]
  %[1]s server rename <old> <new>
  %[1]s server install <name>
  %[1]s server login <name> [--device-auth]
  %[1]s server sync <name> [--device-auth] [--yes]

  %[1]s peer add <name> --url <url> --token-file <path|-> [--fingerprint <sha256>]
                           Spend another daemon's pool from this one; the running daemon picks it up
  %[1]s peer remove <name>
  %[1]s peer list

  %[1]s tenant create <name> [--server <name>]     Create an isolated per-tenant account pool
  %[1]s tenant list [--server <name>]
  %[1]s tenant key create <tenant> [--server <name>]
  %[1]s tenant key revoke <tenant> <key-prefix> [--server <name>]

  %[1]s admin-keys         List stored OpenAI admin keys
  %[1]s add-admin-key      Add an sk-admin-* key
  %[1]s remove-admin-key <label>
  %[1]s attach-project <api-key-label> [--project-id <id-or-name>]

  %[1]s claude             Interactively launch pooled Claude through Subrouter
  %[1]s claude-aws [--model fable] [claude args...]
                           Launch Claude Code on AWS Bedrock via the server (Fable 5)
  %[1]s claude-direct [claude args...]
                           Launch Claude Code directly on Anthropic (bypass subrouter)
  %[1]s spend              Show AWS Bedrock spend tracked by the server

  %[1]s serve [--addr 127.0.0.1:31415] [--unix-socket PATH] [--fetch-usage=true] [--multi-tenant] [--codex-upstream URL] [--claude-upstream URL] [--kimi-upstream URL] [--zai-upstream URL] [--openrouter-upstream URL] [--deepseek-upstream URL] [--together-upstream URL] [--fireworks-upstream URL] [--opencode-zen-upstream URL] [--grok-upstream URL] [--grok-subscription-upstream URL] [--qwen-upstream URL] [--qwen-token-upstream URL] [--qwen-anthropic-upstream URL] [--openai-compatible name=URL] [--transcripts DIR] [--transcript-gcs-uri gs://bucket/prefix] [--transcript-gcs-sync-timeout 30m] [--transcript-local-retention 24h] [--transcript-max-local-bytes 2GiB]
  %[1]s supervise --worker-bin PATH [--addr 127.0.0.1:31415] [--control-socket /var/run/subrouter-supervisor.sock] [--local-data-socket PATH] [--upgrade-inhibit-file PATH] [--expect-proxy-protocol] [--drain-timeout 10m] [--worker-stop-grace 30s] [--worker-probe-interval 15s] [--worker-probe-timeout 10s] [--worker-probe-misses 3] [--claude-socket-yield-exits 3] -- [serve flags]
  %[1]s standby [--state-dir ~/.subrouter] [--socket PATH] [--control-socket PATH] [--daemon-addr 127.0.0.1:31415] [--worker-config PATH] [--peers-file PATH] [--tailnet name=IP,...] [--hold 30s] [--policy-every 30m] [--check]
                           stand in on the daemon's Claude socket while the supervisor does not hold it, and send turns to a box;
                           --check prints whether it would arm now, and changes nothing
  %[1]s relay --box https://HOST:PORT#FINGERPRINT [--box ...] --token-file FILE [--listen 127.0.0.1:31415]
                           all that a machine with no accounts needs: send each session to the box that holds its account
  %[1]s probe [--url http://127.0.0.1:31415]
  %[1]s accounts
  %[1]s codex [codex args...]
  %[1]s install-daemon [--start=true]       macOS LaunchAgent
  %[1]s install-systemd [--start=true]      Linux systemd service
  %[1]s install-launchd [--start=true]      macOS shared-server credentials
  %[1]s fingerprint                         print this box's public-listener TLS pin
  %[1]s drain|resume|drain-status [--socket PATH]
                                            on the daemon's machine, with no token: drain it (new
                                            sessions get 503), lift the drain, or read it, over its
                                            drain socket. On the box: sudo %[1]s drain
  %[1]s token mint <name> --role membership|peer|admin [--expires 90d]
                                            mint a named access token for this daemon (shown once)
  %[1]s token list                          list this daemon's named access tokens
  %[1]s token revoke <name>                 revoke one; refused from its next request

Session stickiness:
  Prefer sending X-Subrouter-Session per conversation.
  Send X-Subrouter-Agent when the client is not Codex.
  Send X-Subrouter-User-Email for teammate-level observability.
  Send X-Subrouter-Account-ID to force a specific account, including an API-key account.
  Subrouter refreshes routing scores and rotates the active Claude profile every 10m by default;
  set --sr-switch-interval=0 to disable. It never rewrites ~/.codex/auth.json.
  For %[1]s codex, set SUBROUTER_CODEX_USER_EMAIL and/or SUBROUTER_CODEX_ACCOUNT_ID instead.
  The proxy also checks common session headers, query params, and small JSON bodies.
`, program, helpForProgram(program, srCodexAccountsHelp), helpForProgram(program, srCompletionHelp))
}

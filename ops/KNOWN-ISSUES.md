# Known issues (condensed)

[Known issues](../docs/known-issues.md) has what a user meets today. This page is for whoever runs the tools in `ops/` or an older build: problems, gotchas, and meters that mislead, each with its status. A heading that starts with "Before §N" describes a build older than that `PATCHES.md` section. This copy is condensed.

## Not mended today, for the one who builds

Looked up in the code and played on 2026-12-29. Whoever mends one takes its row out.

| What | How it shows | Where |
|---|---|---|
| A turn can run twice when a box is removed while a provider may be running the turn for it. Another box is then free to take it. Found by reading, not played | One answer, and twice the use. Somebody has to type `sr box remove` in that second | `turn.know` in `internal/relay/turn.go`: `t.only` becomes nil when the box is off the list |
| After an update of a box, each running chat of a laptop crosses the line whole once more. A box keeps the bodies for sending only what is new in memory alone, and the new worker begins with none | On a thin line, slow minutes after each update: on 2026-12-30 it was 65 MB in four minutes, and ten minutes until all was quick again | `Kept` in `internal/pieces/kept.go`. The old worker runs on beside the new one until its turns have ended, and each has a unix socket of its own. If it is cheap, the old one could hand its bodies to the new one there: in memory, and never in a file |
| Tests that have been red under load and green alone | `TestARefusalOutlivesAKill`, `TestAnAnswerReachesItsOwnTurn` and `TestEveryKindOfAccountIsOffered`. In 125 rounds, 24 at once on 8 processors, none was red | `login_doors_test.go`, `proxy_websocket_test.go` and `offer_test.go` in `internal/proxy` |
| World 1 of `tunnels` can run out of time under load | It ends without a broken promise, and passes alone | `go test ./internal/edge -run TestWorlds -kind tunnels -seed 1` |
| Promises that the program is known to break in made-up worlds, above all in `hearsay`, where the providers' words are old | The net prints them as `known`, and is red when one comes up more often than its limit | `internal/edge/testdata/known-breaks`, a line for each promise, and `known-breaks-in-worlds`, the limits. The net reads both, so they stay there. `known_test.go` says how they are counted |

## Fixed here, still open upstream: the router refuses traffic while every account has quota

Symptom: `no non-exhausted claude accounts available` while `sr claude list` shows accounts at 100% headroom. Fixed by §9. Upstream still has it, so a rebase onto newer `manaflow-ai/subrouter` reintroduces it unless §9 is ported. It presents as a quota problem but is not one.

Cause: the usage sweep (default 10m, `GET https://api.anthropic.com/api/oauth/usage`) returned `401 Unauthorized` for every Claude OAuth account on every cycle. The sweep was codex-shaped: the auto-switch loop's default `FetchScores` and the startup fetch looked accounts up in the Codex store and hit the Codex endpoint, where Claude tokens are invalid. With no usage data the scheduler scored every Claude account exhausted, and the pick-then-refuse check in `accountForSessionProviderWithOptions` returned a 503.

`sr claude list` and `/_subrouter/usage-status` read rate-limit headers from real proxied responses (`usageWindowsFromHeaders`), a separate path. A healthy `sr claude list` is not evidence the scheduler can see anything.

Pick-then-refuse is kept on purpose: it is correct once scores are honest. The code refuses to reject on the softer `UsableForNewSession` signal, because stale scores there caused bogus 503s. Fable has a real fallback instead of a refusal (§11). If the error returns, ask what the sweep is failing at, and look for `account score` lines reading zero (restored for this diagnosis). Workaround on unpatched upstream: `subrouter serve --fetch-usage=false` (cost: no headroom-aware selection and no auto-switch).

## Rolling back the binary is more dangerous than rolling forward

Putting the old binary back re-arms a pool-wide brick. Capture `~/Library/Logs/subrouter.err.log*` (since PATCHES §39 that includes rotated copies `.1` to `.3`, which hold the pre-deploy history) and fix forward. Forward is safe: later guards only refuse to start on states that were already broken, and say why. Three one-way doors:

Without PATCHES §7 (keychain payload compaction): the old binary writes indented JSON, `security -w` hex-encodes multi-line payloads, and every pooled Claude credential becomes unreadable after its first token refresh (§7, across 100% of the pool). Without PATCHES §5 (`SaveConfig` stopped minting): a `cloud.json` recovery path can re-mint `localProxyToken`, desyncing it from the `ANTHROPIC_AUTH_TOKEN` in `~/.claude/settings.json` that every client uses. Those two values must stay byte-identical.

Older than the 2026-09 upstream merge (Codex credential isolation, §23): once Codex records are attested or re-logged, a pre-merge binary writes a pool chain back into `~/.codex/auth.json` at start or within one interval. Each refresh it makes also erases `oauthCredentialOrigin`, so the next upgrade refuses those accounts again. The box's deploy script, `deploy-laptop.sh` and `rollback-laptop-peer.sh` refuse that restore unless `ALLOW_PRE_ISOLATION_ROLLBACK=1`.

## From the provider-first fold to §19, re-auth Claude only with `sr add local claude`

On those builds, the provider-first fold turned `sr claude login main` into `sr login claude main`, the cmux.com sign-in, which ignores the name and rewrites `cloud.json`. On the same builds, a machine with a default server answers `sr add claude <name>` and `sr claude add <name>` with a refusal pointing at `sr add <server> claude <name>`, which moves the account off the machine. Fixed by PATCHES §19. Until a machine carries that build, use `sr add local claude <name>`. On a build with the §22 grammar pass, OAuth re-auth is `sr claude addr <name>`, and `sr claude add <name>` mints a one-year setup token. Delete this entry once no machine runs those builds.

## Gotcha: `opus-weekly` reads 0% because it is synthesized, not measured (pre-§24 builds)

On a daemon older than §24, `/_subrouter/usage-status` shows `opus-weekly` and `sonnet-weekly` on every Claude account whose usage fetch succeeded. When Anthropic's response has no opus bucket (normal, since Opus has no limit of its own), that build appends a 0%-used placeholder, so 0% means "no data", not "unspent". Opus use lands in the general `7d` bucket. The only independent meter is Fable's (the usage answer's `limits[]` Fable row since §64, else `seven_day_oauth_apps`; upstream header `anthropic-ratelimit-unified-7d_oi-utilization`).

The placeholder existed only on the usage-endpoint path. So a one-year setup token, or an OAuth account whose usage fetch failed while the probe answered, had no Opus/Sonnet pool, and `ForModel` zero-filled it out of Opus and Sonnet routing. §24 removes the placeholder and routes a model with no separate limit on the account's `5h`/`7d`. Delete once no machine runs a pre-§24 build.

## A spent pool used to roll back a healthy laptop build

Fixed. Since PATCHES §155 no check in a deploy script reaches a provider. The laptop's and the box's ask for the route with `TRACE`, which the daemon answers itself, and the laptop's reads the identity from `/_subrouter/health`.

What it was: `verify()` probed `POST /v1/messages` and failed on 404 or 000. On a daemon that asked this machine's programs for no token the probe passed the token gate, so it was a real upstream request that walked the retry chain. With the weekly overage allowance gone, every account answered 429, the chain outlived `curl -m 10`, and curl reported 000, the same code as a missing route, so the deploy rolled back. On 2026-09-16 the same check failed 3 of 3 runs against the build already deployed.

Nearly every local Claude account seemed to have headroom while all 429d: `5h` and `7d` had room, but the binding meter was `anthropic-ratelimit-unified-7d_oi` (PATCHES §40). `sr status` has it in the `Fable` column. The daemon's new-session verdict ignores the Fable meter, so read that column too. The identity probe also needed one usable account then, so a spent pool failed two checks at once.

## Targeted peer forwards (PATCHES §31): known gaps

The answering daemon serves a peer's named account or refuses it (`409` + `X-Subrouter-Target-Refused`, `internal/proxy/target_placement.go`). Gaps:

Mid-socket Codex quota failover commits the local alternate and tells the client to reconnect (1013), since an open websocket has no turn to forward. The session is marked (`markForcedRerank`, 5 min) and the reconnect is the forced re-rank across every pool. A client that does not reconnect within 5 minutes keeps the local alternate as an ordinary pin. The decider reads the request's pool verdict (`normalized.pools[k]`'s `new_session`) when present. A peer that publishes no pools is judged on its account-wide verdict, and a spent Fable pool shows up as the request-time refusal, which recomputes.

A dead credential found by the request-time refresh (`invalid_grant`) refuses after the pin is written: `409 auth_invalid`, nothing sent upstream, no substitute, and the account is marked exhausted. The stale pin is harmless, but "refused before any session-store write" holds only for scheduler-derived reasons. A Codex `usage_limit_reached` 429 is recognized by peeking the error body; a body over 1 MiB reads as transient for one turn and refuses on the next.

On 2026-09-27 the laptop's local sweep was cut (`local_known=false`), a bug in the deciding daemon mostly fixed by §34 (34.2, 34.3). Since then, for an account whose keychain answered within the minute, neither a sweep refresh nor the sweep's pre-read waits on a profile's locks or runs `security`, and no refresh waits on another profile's lock through `ClaudeConfigDir`'s shared history lock. A turn sent to the peer because its refresh reached no verdict logs that account with `local_cause`, and `local_failed_over_from` when it was a failover candidate. The rest is in "Residual gaps §34 leaves open". A peer account's debit counts only this daemon's targeted turns; other deciders' and the peer's own traffic appear only in its next usage body. With one decider this is the whole draw. Only a Codex model-unsupported 400 is stamped `X-Subrouter-Target-Refused: model_unsupported`; a Kimi capability failure on a target is not stamped and would reach the client (no Kimi peer exists today).

A targeted Codex turn runs the same-account capacity ladder (bounded at 10s, under the decider's 30s header timeout) and a failure past it is stamped `X-Subrouter-Transient: overload`, so the hold is kept. It does not mark the account (a mark steers a switch, and the targeted account is the decider's to move), so the box's placement does not learn from it. A peer that served through the transport-level stage is stamped `X-Subrouter-Pool: local` with no `X-Subrouter-Peer`; the hold, `/_subrouter/sessions` and the `local pool exhausted; served from remote pool` line name the peer and account.

## Baseline test failures on the host (expected, upstream, environment-dependent)

Current state is 2026-09-28, through PATCHES §45. CI runs the suite on Linux for every PR touching `subrouter/` (§45). Linux passes every package in a runner-like container (non-root, umask 022, `--init`, 2 CPUs, no Docker seccomp filter). Under a Debian `su` shell (umask 002), 19 Unix-socket and attested-store tests fail the private-directory check, and under Docker's default seccomp the two `TestTakeoverTCPListener*` tests fail on `pidfd_getfd`. Both are container artifacts.

On macOS on that build, 14 tests fail every host run and CI cannot see them. Twelve are the §30 Unix-socket tests (`TestClaudeSocket*`, `TestSrClaudeUnixSocket*`): `t.TempDir()` under `/var/folders/…` exceeds the 104-byte `sun_path`, and a later fix binds them in a short dir. The other two are `TestAGenuinelyDeadCredential{StillMovesItsSessionsOnce,IsPublishedAsAVerdict}` from §28, fixed by §34.6. All 14 pass on Linux. On a tree with both fixes, any of the 14 red is a regression. The owner decided on 2026-09-29 against a macOS CI job and against a required check; the macOS suite runs locally on demand with `bin/sr-local-ci` (§45.1).

Load-sensitive on macOS at load average 45 to 60: `TestClaudeSettingsGuardianRemovesFileAfterLauncherSIGKILL`. At that load `cmd/subrouter` and `internal/proxy` can exceed `go test`'s default 10-minute timeout, so use `-timeout 40m` (as `bin/sr-local-ci` does; it also re-runs each red alone and files passes as "load/timing reds").

A shell from an ended macOS login session fails 336 test names in `cmd/subrouter`, `internal/agents/claude` and `internal/proxy`, nearly all `user: unknown userid <uid>` from Keychain paths (measured 2026-09-30, with `CGO_ENABLED=0`, a temporary `HOME` and the store variables unset). The shell is the cause; `launchctl managername` exits non-zero there. Run from a new Terminal.app window (a new Superset tab shares the ended session).

A plain `docker run golang:1.26 go test ./...` on a clean pre-§29 tree fails up to seven container-caused tests.

## Before §25: an evicted session never leaves its spent account

Fixed by PATCHES §25. Affects builds from the 2026-09 upstream merge (§23) up to §25, box and laptop. A session on a spent 5h or weekly account logs `rerouting cold sticky session from constrained account` every turn with the same `account` and a changing `to_account`. `sessions.json` keeps the spent account with a frozen `updated_at`, and the session returns there when the window resets, with no errors and no `session moved to another account` lines. Cause: the provisional move commits only on reading the stream's terminal event, and the proxy forwarded Claude Code's `Accept-Encoding`, so the compressed stream's event was never read. From §25 an uncommitted move logs `provisional session move not committed` with the reason.

## A Claude login that cannot be read is a dead login in the end

A login is one file, `~/.subrouter/codex/claude/<folder>/.credentials.json`. One that the system refuses (owned by root with mode 0600, a folder, a loop) or that is torn takes its account out at once, and so does a refused lock beside the folder (`<folder>.refresh.lock`). The log says `no access token can be read`. Give it back to the daemon's user, or sign in again with `sr claude addr <name>`, which repairs a torn file.

On a Mac, Claude Code run on such a folder moves the login into the Keychain when it renews it. The next turn moves it back. While the Keychain does not answer, a login without a file has no verdict: warm chats keep the account and each turn gets a marked 502, new chats go elsewhere, and after 15 minutes of refusals, or an hour in which `security` only hung, it counts as a dead login (`Claude credential store has not answered`). The first read that answers ends that. A login that has its file is served and renewed without the Keychain.

If Claude Code renewed a login that was in the Keychain and in the file, the file holds the spent one. That shows as `the provider refused the login in the file, and the Keychain may hold a newer one` while the Keychain is locked, and ends when it is unlocked.

## Before §29: a 429 mark is wiped in seconds; a failed-over Codex HTTP 429 is never marked

Fixed by PATCHES §29. Affects builds before it, box and laptop. An account answers 429 with a reset hours away, but new sessions keep landing on it and each pays a 429 and a failover; pool.json shows it routable seconds later. On Codex's HTTP path (box pool, 426-to-HTTP fallback), a `usage_limit_reached` account is never marked once failover succeeds, so a spend cap or depleted credits refuses every new session's first request indefinitely while its windows read healthy. Causes: any Fresh score with headroom deleted the mark, even one measured before the 429 (the 30 s sweep every read republishes, or windows up to 2 minutes old from the cache), and a Codex 429 was classified without reading its body, so after failover only the replacement's 200 was seen. A live Codex mark shows in `/_subrouter/usage-status` as a synthetic `request-limit` window at 100%.

## Before §29: the transcript dashboard shows every requester as `(unknown)`

Fixed by PATCHES §29. Affects only daemons run with `--transcripts`, on builds from the 2026-09 upstream merge (§23) up to §29. `/_subrouter/dashboard` shows one Users row, `(unknown)`, and the transcript list's User column is empty. Cause: the proxy records the requester as `user_hash`, but the readers looked for the old `user` key. Transcripts on disk are complete, and a fixed build reads them retroactively as `user:<hash>`.

## Before §29: `sr up` or a reinstall restarts a serving daemon; GCP install drops the public listener

Fixed by PATCHES §29 (29.7, upstream #370). Affects builds before it. On the laptop, `sr up` (anything calling the launchd `start()`) on a running daemon logs `5: Input/output error` from `launchctl bootstrap` and the pid changes, cutting in-flight streams and forcing a cold reconnect for every session. On a Linux box, a reinstall without `--addr`, `--sr-switch-interval` or `--sessions` silently reverts them to defaults, and a moved bind keeps listening on the old address because only the service, not the `.socket`, restarted. On GCP, every `sr server install` forwarded `--extra-args ''`, which this fork reads as "clear the extra args", so the public TLS listener's flags vanished on the next restart.

## Before §35: Codex moves on a burst 429, lapsed Codex accounts go unmarked, on-hold accounts 503 or go to the peer

Fixed by PATCHES §35. Affects builds before it: the Codex issues on any daemon serving Codex over HTTP, the on-hold issue on any daemon holding a Claude OAuth account. A Codex 429 with no usage-limit code (a burst) logs `retrying replayable upstream request after usage limit` and then moves the pin (`committed_after_success=true`). A Codex 429 saying `usage_not_included`, `insufficient_quota` or `quota_exceeded` fails over every first turn but is never marked. Cause: Codex had no `transientFailoverKeepsPin`, its capacity layer committed every move the failover below it made, and `responseUsageLimited` marked only `usage_limit_reached`.

An account whose refresh returns Anthropic's `account_on_hold` never logs `selected OAuth account refresh failed, trying another account` and keeps getting new sessions until the next sweep zeroes it. With no peer (the box) the turn gets `503 refresh selected account: Claude OAuth refresh failed: 403 ... account_on_hold`. With a peer (the laptop) the peer serves it and the warm session is handed over with a 70-minute hold (a Fable turn first tries the Fable fallback chain and the Opus substitution), and the client sees a 503 only when no peer takes it. A session-lease request gets `503 no account is available for the requested lease`. Cause: `account_on_hold` was neither transient nor on `refreshFailureCannotServe`, so `refreshSelectedAccount` returned it unmarked instead of failing over. From §35 only a spent window (account-refusal codes included), a dead credential, an unsupported model, or a capacity switch after two failures in a row moves a Codex pin. A burst 429 then logs `codex 429 names no usage limit; account ranked last for new placements until the mark expires` and `transient failover served this turn; the session keeps its account`.

## Residual gaps §29 leaves open

Burst 429s are settled by §35: a no-code Codex 429 no longer rebinds the session (35.1) and leaves a mark ranking the account last for new placements for 30 s to 5 min (35.3). It still takes no exhaustion mark (29.3a) and no §27 capacity mark, which would release every warm session at its second failure in a row. Unpinned on-hold accounts are fixed by §35 (35.2). Two wall-clock proxy tests that flaked under load (`TestAccountFetchSweepsUseOneDeadlineAcrossAllBatches`, 75 ms; `TestUsageStatusesLiveRotatesStarvedTailAcrossSweeps`, 150 ms) now run on synctest's clock (§45), with `TestSharedScoreDeadlinePreservesSeedsForQueuedAccounts`.

Still open: account import trusts a tailnet identity without the browser checks (29.4), latent because `tailscale_access` names nobody in our deploys. A process with nothing in memory (such as `sr`) that reaches a torn `sessions.json` before the daemon starts the file empty, and the daemon then reloads that empty file (29.6); this needs an out-of-band writer tearing the file while the daemon runs. A folder trusted only inside `sr claude proxy` is asked again in plain `claude` (29.9.4), by design. Only `sr claude` launches and Subrouter profile dirs get `ENABLE_TOOL_SEARCH=true`; nothing writes it to `~/.claude/settings.json` until a routed session confirms MCP tools load through tool search and the owner signs off (29.9.1), so set it by hand meanwhile.

## Residual gaps §45 leaves open (CI and test isolation)

CI is Linux only by the owner's 2026-09-29 decision against a `macos-latest` job, and the check stays advisory, not required (as a required check, its path filter would leave it pending on every PR touching none of its paths, unless the filter moved into the job). Darwin-only code is compiled and vetted, never run, and the 14 macOS reds merged unseen. Nothing forces a `bin/sr-local-ci` run, so ask for one on PRs touching `*_darwin.go`, keychain, launchd or Unix-socket code. TestMain clears `SUBROUTER_STATE_DIR`, `SUBROUTER_CLOUD_CONFIG`, `CODEX_HOME` and `CLAUDE_CONFIG_DIR` only in `cmd/subrouter`, `internal/accounts` and `internal/proxy`, the only packages where a decoy run found a writer. A new package writing those stores needs the same TestMain, and a new store-relocating variable must join `testenv.HomeOverrides`; CI clears the variables anyway and will not notice. `HOME` is still the developer's own for tests that set none.

A bare host `go test` on macOS still reaches the login keychain. `bin/sr-local-ci` does not: it puts a fake `security` first on `PATH`, and its sandbox refuses `/usr/bin/security` by absolute path. §45 fenced off only the #451 upload test, with an empty `PATH`. On 2026-09-29 a `security` shim recorded about 1,240 calls per host run of `cmd/subrouter` and `internal/proxy` (999 to 1,001 `find-generic-password`, 239 `delete-generic-password`), about 1,190 from `internal/proxy` and mostly temp-named items. The rest name real items: `TestInstalledClaudeAcceptsPrivateSettingsTransport` runs the installed `claude --version` on purpose, which reads `Claude Code-credentials` and `Claude Code`. `TestClaudeAddDefaultsToSetupTokenAndRecordsExpiry` and `TestClaudeAddTokenFlagNeedsNoClaudeCLI` set `PATH` to `<dir>:/usr/bin:/bin` and run the real `/usr/bin/security`, so their macOS keychain branch is verified nowhere; the fix is a fake `security` in their own `PATH` dir. Isolating the rest needs an empty `PATH` or a keychain seam, test by test, in a separate change.

`bin/sr-local-ci` relies on deprecated `sandbox-exec` (works on macOS 26.6); if it breaks, nothing runs and the exit code is 2. `deploy/docker/test.sh` is the fenced run on Linux. A process linking Security.framework would reach the keychain without `security` (no Go test does today, since the module has no cgo). Upstream's flake and speed series (#385, #404, #415, #419 to #421) is not ported, nor is the fix for our `TestClaudeSettingsGuardianRemovesFileAfterLauncherSIGKILL` create-then-write race.

## Before §33: every peer-forwarded turn is cut at 5 minutes, silently

Fixed by PATCHES §33. Affects builds before it that forward to a peer (the laptop forwarding to the box). An HTTP turn served by the peer that is still streaming 5 minutes after it was sent stops mid-answer, and the handler relay gives the client a well-formed end of stream. Short, local and websocket turns are unaffected. Cause: the peer client's `http.Client.Timeout` (5 minutes) also bounds the body read, and the relay dropped the read error. From §33 a peer answer is cut only after 5 minutes of silence, and every cut logs `remote pool stream cut` with a `cause`; a `client_gone` line with `silent_ms` near 300000 is a peer stall the client noticed first.

## Residual gaps §35 leaves open

A Codex account that keeps bursting keeps its pinned sessions. Over HTTP each of them pays a 429 and a failover per turn while new sessions avoid the account, and on a websocket its turns wait up to a minute. Whether some number of bursts in a row should count as forced is 35.3's open question. The rate-limit mark is visible only in the log: `sr` explain calls it "the other is at capacity", and `CapacityMarkList` does not list it.

## Residual gaps §34 leaves open

- **R4-2: under `--sharing-policy enforce`, the silent-store filter can still 503.** The `refused` closures at the two pick sites (`selectionRefusesAccount`) skip `scheduler.MachineRefusal`. With `a` recovered but its streak still open (the silent one) and `b` leased by another machine, `placeableAccounts` drops `a` because `b` looks usable, then the pick refuses `b`. The new session gets `503 no account available to this machine` where `a` could serve. No test reproduces it. Latent, because the laptop runs `observe`. Fix: the closure also checks `MachineRefusal` when `MachinePolicy.Enforcing()`.
- **What can still lose a renewed login:** a daemon that is killed in the milliseconds between the provider's answer and the write; and a place that was held for it and then takes nothing for 10 seconds (`Claude login renewed and not saved`). A login that is on the disk and could not get its file's name lies beside it as `.<file>.after-<version>` and is read there. Never delete such a file by hand.
- **The `account-status` loop and a reload** still go through `ClaudeConfigDir`, which takes the shared-history lock with no deadline.

## Before §34.6: a Mac daemon that cannot start `security` loses every keychain-only login

Before §34.6 the store runs `security` by name, so a Mac daemon whose PATH lacks `/usr/bin` cannot start it (`sr install-daemon --path` without it, a hand-edited plist, `sr serve` from a stripped environment). Each keychain-only read is then unchecked and the profile is out of new placements at once. After about 15 minutes and three reads, every such profile gets the dead-login verdict and its warm sessions move for good. A `security` earlier on PATH (`~/bin`, `/opt/homebrew/bin`, `/usr/local/bin`) answers for the login keychain instead, and its exit 44 is a verdict at once. A fork that fails for want of processes, or a jetsam-killed `security`, also counts as a refusal on those builds (the 15-minute clock, out of placements at once). The installed daemon's default PATH has `/usr/bin`, and the box never runs `security`.

Fixed by [PATCHES.md §34.6](PATCHES.md): it runs `/usr/bin/security` by path on a Mac and bounds a `security` that never ran like a hang (the hour), never taking the account out of placements. Until it deploys, check a hand-run daemon's PATH has `/usr/bin` and no other `security` ahead. Do not "fix" it by reading a missing `security` as absence: that gives every keychain-only profile a dead-login verdict at once.

A pre-§34.6 build fails two §28 proxy tests on every Mac (pass on Linux), in their missing-file subtests: `TestAGenuinelyDeadCredentialStillMovesItsSessionsOnce` (`502 transient="1"`) and `TestAGenuinelyDeadCredentialIsPublishedAsAVerdict` (`auth_checked:false ... exec: "security": executable file not found in $PATH`). Without §34.6 a red run with exactly these is that baseline. With it, any red in them is a regression, because the subtest starts no process and cannot race a clock.

Do not run a bare `go test ./internal/proxy` or `./internal/agents/claude` on a Mac: most tests do not pin PATH and call the real `security` (`find-generic-password`, `delete-generic-password` on test-only names), measured at 141 calls from `claude` and about 1,200 from `proxy`. Use `ops/bin/sr-local-ci ./internal/proxy ./internal/agents/claude` (throwaway HOME, fake `security` first on PATH, sandbox). Since §61, TestMain in `cmd/subrouter`, `internal/accounts` and `internal/proxy` gives the test process an empty HOME, so a test that sets none never reaches the developer's. Pinning PATH in the packages is still open.

## Before §44: a lost rotated pair, a pin on a refusing Opus account, a wait on the score sweep

Fixed by [PATCHES.md §44](PATCHES.md) (the second upstream harvest). It affects builds before it.

- **`invalid_grant` right after a successful refresh.** A rewrite of the same login with new plan, tier or scopes landed mid-refresh, and the refresh threw away its rotated pair, leaving the spent refresh token on disk. Unlike §28's slow keychain write there is no `signal: killed` line, and `subscriptionType` changed around then. The only cure on an affected build is `sr claude addr <name>`.
- **Codex finds no login during `sr switch`, or `~/.codex/auth.json` is missing after a failed switch** (only `auth.json.bak` left): restore from the `.bak`. If `auth.json` holds the account you switched away from (an `sr` command refreshed it during the switch), switch again.
- **A Fable session sits on an account that refused it:** `claude opus substitution declined by upstream`, then its next turns on that account. Dormant while clients send Opus directly.
- **One request per ~30 s of traffic is slow before its first byte** by the pool-wide score sweep's duration (up to 60 s), as is the first request after any `sr` command that changes account files. Not visible in logs: the sweep's completion line is Debug.
- **A recovered account stays out of failover** after its 429 mark lapses, while its usage fetches fail, so the client gets the 429. After §44 look for `usage-limit retry probing an account whose exhaustion mark has lapsed`.

Left open by §44:

- The lapsed-mark probe fixes one request per lapse, not the session (44.4). A serving probe does not heal the score, so the next turn is refused at selection (`no non-exhausted claude accounts available`, then fallbacks or a 503) until a usage fetch succeeds, unbounded while the usage endpoint throttles. Healing needs the allowance wired into selection.
- The first turn after a stale period is routed before the sweep's verdict. A dead credential is found by that turn's refresh or upstream 401, at one extra upstream call (44.3).
- An account reload during a sweep starts a second one, so two pool-wide rounds briefly overlap.
- A shutdown that reaches `--shutdown-timeout` cuts a sweep mid-exchange (`subrouter shutdown timed out waiting for background work`). The auto-switch sweep and the startup fetch were never waited for.
- The Codex websocket quota reconnect still pins its alternate before the reconnect answers (`oauthRetryAccount`). The Codex failover branch owns that block.
- Not ported: upstream #401 (latent, no API-key accounts in either pool), #377 (body-decoding optimisation), and from #378 the idle refresher loop, the usage-window single-flight (§26's limitation stands) and the pool-match log level.

## First-party socket mode: settings.json cannot carry it (PATCHES §30)

Claude Code 2.1.284 reads `ANTHROPIC_UNIX_SOCKET` only from the process environment. A settings.json with `ANTHROPIC_BASE_URL=http://api.anthropic.com` (with or without the socket key) sends every prompt as cleartext HTTP to api.anthropic.com:80, and it never reaches the pool. Measured 2026-09-28: the TCP catch-net saw `POST http://api.anthropic.com/v1/messages` and the socket saw nothing. Use `sr claude --unix-socket` or a shell alias.

Since §36, `sr doctor` FAILs (`Claude settings`) when setup's settings.json holds a non-empty `ANTHROPIC_UNIX_SOCKET` or a plain-http base URL to another host, `http://api.anthropic.com` included however it is spelled or resolves. Since §36.4 "another host" means one sr's transport rule refuses: a Tailscale node verified online (full MagicDNS name or address) passes, and an unverifiable tailnet address or name (Tailscale stopped, no CLI, node offline) is a `warn` saying why. A build between §36 and §36.4 FAILs a tailnet URL too, and a pre-§36 build prints no `Claude settings` line. A clean file prints `ok  Claude settings` naming it. `sr setup` no longer marks such a file done and its write restores the TCP base URL and drops the socket key; while setup's Claude item waits for an account, fix the file by hand. The doctor reads only that one file, not project or managed settings, profile directories, or exported shell environment.

A socket-mode session with a dead socket hangs for minutes with no fallback. Watch `claude_socket` in `/_subrouter/health`, or under the supervisor in `supervisor-status`, a page on its socket (`curl -s --unix-socket ~/.subrouter/supervisor.sock http://supervisor/_subrouter/supervisor-status`). Since §77.1 a running daemon binds a deleted or dead socket path again within about 2 seconds. Since §77.2 the supervisor replaces a worker that stops answering, 30 to 75 seconds after it goes silent. A request already sent to that worker still waits until its client sends it again, which Claude Code 2.1.330 does after 183 seconds without response headers. Since §77.3 the supervisor lets go of the socket on the third worker failure within 10 minutes. With no process standing by on the socket's lock, that costs socket-mode sessions 5 seconds without a socket, once, and the supervisor then keeps the socket through later failures. The hang remains while the daemon itself is down. `subrouter standby` (§79.3) answers the socket from a box in that case, once `install-standby.sh` has installed it (§79.5).

## Before §36: `sr claude env` answers the active profile, `sr status` misdirects OAuth re-auth

`sr claude env <name>` ignores the name and prints the ACTIVE profile's `CLAUDE_CONFIG_DIR`. On 2026-08-28 it printed main's directory for both seven-alpha and ten-alpha, and a `claude auth login` pointed there overwrites the account serving you. Re-auth in place with `sr claude addr <name>`, and read a profile's directory in `source` of its `/_subrouter/usage-status` row.

`sr status` prints `(re-add with: sr add claude)` under every Claude `invalid_grant` or failed refresh. That is the one-year setup-token verb, which refuses without a name. Following it on 2026-09-27 minted setup tokens for accounts whose OAuth login had died. The OAuth repair is `sr claude addr <name>`, and only an expired setup token is `sr claude add <name>`. A pinned `sr claude proxy --account` refusal gave the same wrong advice. Delete this entry once no machine runs a pre-§36 binary.

## Before §37: reinstall drops daemon env, rebooted box stays down, server install is upstream's

Fixed by [PATCHES.md §37](PATCHES.md). It affects every build before it.

Symptoms. On the laptop after `sr setup` or `install-daemon`, the plist's `EnvironmentVariables` hold only `HOME` and `PATH`: no fall-through to the box, no `claude_socket` in `/_subrouter/health`, reservations and the identity account ignored, and on a token-enforcing daemon local 401s because the exemption of this machine's own programs went too. The quickstart script runs `sr setup` only when the daemon is not answering, and with `--peer` writes the peer keys and loopback exemption back, so after a quickstart only the Claude socket, reservations and identity account are missing. On the box, the bootstrap script removes hand-added `/etc/default/subrouter` lines (for example `CODEX_HOME`, reservations, the identity account). After a box reboot `subrouter.socket` is `failed` (`Cannot assign requested address`) and nothing listens on `:31415` until `sudo systemctl restart subrouter.socket subrouter.service`. Any host `sr server install` reached has upstream's release binary at `/usr/local/bin/subrouter`.

Check on a pre-§37 build by comparing plist key names (names only, since values include the pool token) before and after a reinstall: `python3 -c 'import plistlib,os; print(sorted(plistlib.load(open(os.path.expanduser("~/Library/LaunchAgents/ai.manaflow.subrouter.plist"),"rb"))["EnvironmentVariables"]))'`. On the box, `systemctl cat subrouter.socket | grep FreeBind` prints nothing on an affected unit, and `journalctl -b -u subrouter.socket` shows the failed bind.

After §37 the live box keeps its old socket unit until a drop-in or a re-run of its bootstrap script. `install-daemon` still resets `ProgramArguments` and top-level plist keys, so upgrade with `deploy-laptop.sh`. It now refuses, changing nothing, when a kept key stops `serve` from starting. A pre-§37 `install-daemon`, including the upstream rollback recipe's, still drops the keys.

## Before §41: draining accounts queue behind the earliest roll under a quarter-step taper

Fixed by [PATCHES.md §41](PATCHES.md). It affects every build before it, on laptop and box, each for its own accounts.

With two or more accounts inside 24 h of their weekly roll, the first to roll takes every new session until its taper cap, and a sibling a few hours behind takes none. The cap is `ceil(WeeklyHeadroom / 0.25)`: 1, 2 or 3 sessions with a request in flight at or below 25, 50 or 75 % of the week left (owner's reserve not subtracted), 4 only above. Once every draining account is capped, new sessions go to accounts days from rolling, and the draining accounts forfeit what they hold at the roll. The leader's board `reason` reads `both draining; this one rolls first`. It looks like design.

From §31 usage-status publishes `new_session.live_sessions` / `allowed_sessions`. A pre-§41 account inside its window reads 1, 2 or 3 with at most a quarter, a half or three quarters of its week left, and 4 only above that. A §41 build reads 4 above 18.75 % spendable above the owner's reserve, and 1 when the 5 h window is projected to run dry. For a local, unreserved, not weekly-only Claude account, a §55 build reads both on its last usage reading, not that reading less the per-request live debit. While an account sits at the old cap, `remote pool decision` lines and `/_subrouter/sessions` show new sessions landing far from their roll.

## Before §43: the pool token has no identity and reads the account roster

Before §43 the box has two credentials, the static proxy and static admin tokens. Neither names its holder, expires, or can be revoked per caller. On public `:31416` the proxy token also returns `/_subrouter/accounts` and `/_subrouter/usage-status` (every pooled account's email and spend), and no log line says which credential was used. §43 adds named tokens: a **membership** token spends the pool, gets 403 on the roster, is never told which account served it, and cannot pin or probe; an **admin** token is admin on the private listener and refused on `:31416`. Every `proxy request` line carries `caller=`, and static-token roster and admin reads are logged hourly.

Still open after §43:

- **The static tokens still work, roster included, until rotated.** The rotation is an operator step not yet done. The leak is as wide as the set of static proxy token holders.
- **The peer link could not use a named token before §43.1**, because the laptop ranks the box by reading its `usage-status` on `:31416`, which no named token could read there. §43.1 adds a `peer` role that can. Until a peer token is minted and swapped in, the laptop stays on the static proxy token and it cannot be retired.
- **A revoke ends the caller's next request, not one in progress.** An open Codex websocket or a stream runs until it closes.
- **Admin on `:31416` is opt-in (§43.1).** `public_admin` in `config.json` lets named admin tokens use 15 admin routes there behind one bearer: account import and delete, drain, `sessions`, reset credits and (since §46.9) the Claude reset claim. Since §43.2 `transcripts` is not one. `sr` uses the public path (pinned, with `publicAdminToken`) only when the private URL is unreachable, for a Claude upload to a plain-http, non-loopback entry with no `tailscaleNodeID` (§51), or for a Codex login upload to an entry whose public trio is usable (§51.5). Without a usable trio (none, a static token as `publicAdminToken`, a bad pin, a tenant-scoped entry), a Codex login (no warning), and on any such entry `sr add-key`, Kimi uploads and `sr qwen login`, go private first: plain http to whichever online tailnet node owns the address. `curl -k` with an admin token sends it to whoever answers: use `--pinnedpubkey`.
- **Membership hiding covers only what subrouter stamps.** Error bodies are not scrubbed, so a failed credential refresh can name a Claude profile.
- **A box 401 on the peer link is served as-is.** The laptop keeps the hold, logs nothing about the forward, and its ranking reads show only `peer could not be measured`. It predates §43. A static-token rotation that misses the plist triggers it, and since §43.1 so does an expired or revoked peer token. Peer tokens expire (90 days by default), so renew before `EXPIRES`.
- **Rollback.** A pre-§43 binary ignores `access-tokens.json`, so every named-token caller gets 401. A §43 binary without §43.1 refuses only `peer` tokens, so put the laptop back on the static proxy token before rolling back past §43.1.

## Before §38: a box restart cuts every stream in flight on :31416, and the box cannot be drained

Fixed by [PATCHES.md §38](PATCHES.md). It affects every build before it, on the box and any daemon with `--public-addr`. The restart that installs §38 runs the old binary, so it cuts as before.

A restart exits within milliseconds of SIGTERM whatever `--shutdown-timeout` says (9 ms on 09-28). Turns the laptop forwarded to the box are cut mid-stream, as is every Codex websocket turn on either port. `POST /_subrouter/drain` to the box's tailnet address answers 401 `admin token required` without the admin token and 403 `drain is only available from loopback` with it. Cause: `serve` closed the public server with a deferred `Close` as soon as the private server's graceful `Shutdown` returned, and the box's private side is usually idle. `Shutdown` never waits for websockets (hijacked connections). The drain route admitted only loopback peers, and the box binds only its tailnet address.

Check on a pre-§38 build by comparing `subrouter shutdown signal received` with the next start in `journalctl -u subrouter`. From §38 a restart waits for in-flight turns, `drain-status` reports `active_websocket_turns`, and drain and resume log `subrouter lifecycle control`.

Left open (full list in PATCHES.md §38, "Left open"):

- The box's bootstrap script and a manual `systemctl restart` wait out the whole drain, up to `TimeoutStopSec` (10 min), with :31416 closed.
- The box's deploy script by default holds :31416 closed as long as its bootstrap script does (still open after §38.1). Before §38.1 it force-killed a drain after 25 health probes (roughly 25-75 s). Since §38.1 step 4 waits `DRAIN_GRACE_SECONDS` of wall-clock time, defaulting to the 600 s drain ceiling by owner decision 7: no turn is cut before the daemon or systemd would end it, and one long turn keeps :31416 closed up to 10 minutes. Running the deploy script with `DRAIN_GRACE_SECONDS=60` keeps the old bound. The rollback's restart waits at most 60 s by default (`ROLLBACK_DRAIN_GRACE_SECONDS`).
- Before §38.1 a hand drain needed the admin token even from a shell on the box. Since §38.1 `sudo subrouter drain` there uses the daemon's drain socket with no token.
- :31416 refuses new connections while the box drains. The laptop has no socket activation and refuses every connection while it waits for a turn, up to launchd's `ExitTimeOut`.
- The laptop's side of a forwarded websocket, and non-Codex websockets, are not waited for.

## Before §39: the laptop's daemon log grows without bound

Fixed by [PATCHES.md §39](PATCHES.md). It affects every launchd build before it. The box logs to the rotating journal and is not affected.

`~/Library/Logs/subrouter.err.log` only grows: 930 MB on 2026-09-28, unrotated since 08-03, on a disk 98% full. It averaged about 16 MB a day, but since the §31 build started (2026-09-24) it grew 17 to 108 MB a day, about 95 MB a day in its last 10 hours. In those hours 55% of bytes were `remote pool decision ... reason="session is warm on its account; staying local"`, written at Info on every turn of every live session (11% across the whole file). Most Error lines are `proxy request failed ... error="context canceled"`, Codex abandoning its `/api/hello` and `/wham` probes, not a failure. Cause: no rotation anywhere (not the plist, not newsyslog, which needs root for a user agent, not `deploy-laptop.sh`), `serve` logs through Go's default handler fixed at Info, and §31 made the decision line about 800 bytes.

On a pre-§39 build, check with `ls -lh ~/Library/Logs/subrouter.err.log` and free space with `: > ~/Library/Logs/subrouter.err.log` (copy it aside first for history). That is safe because launchd opens the file O_APPEND. **Never `rm` it:** the daemon keeps writing to the deleted file and the space is not freed until it restarts. After §39 the daemon caps the file at 64 MiB, keeps three copies, and never rotates to below 1 GiB free. The first start rotates the existing file into `subrouter.err.log.1` (all of it if the disk has room, else its newest 64 MiB). Delete `.1` by hand once a post-deploy check passes. Kept-turn decision lines are Debug and a client hang-up is Warn (PATCHES §39).

## Residual gaps §40 leaves open

- **Box rows on the pool board have no rank.** `rank`/`reason` come from `Scheduler.Explain` over LOCAL accounts, so box rows in `pool.json` have no `rank` and sort after local rows. The real cross-pool rule is the spill line (`spill[].prefer_peer`, `account`), and the page labels box rows "on a box; not ranked here", but `pool.json` rows or row order alone read as a local-first ranking. Fixing it needs the board's rank to become the cross-pool one, which changes the local ranks.
- **The ops-tools refresh only moves forward, to merged commits.** It moves a detached, clean tools checkout only when the deployed binary's commit is on its `origin/main` and ahead of HEAD. A deploy from a feature worktree reports the tools STALE and leaves them, so they can describe a different build until that work merges and main deploys. A checkout whose `origin/main` was never fetched, a branch or dirty checkout, a clone missing the commit, the script's own checkout, and a copied (not linked) skill are only reported. A binary outside any checkout is compared with the script's own tree, and the report says so.
- **Pre-isolation leftovers are named, not removed.** Only `subrouter.bak-<stamp>` files are pruned. Anything else in `~/bin` (e.g. `subrouter.fable51`) is named once a Codex record is migrated. Hand-rolled swap scripts are not detected. Delete them by hand.

## Before §42: a usage-based Codex seat reads 100% left at 99% of its spend cap

Fixed by [PATCHES.md §42](PATCHES.md). It affects every build before it, on box and laptop, for any Codex seat on plan `self_serve_business_usage_based`.

`sr status` and `/_subrouter/usage-status` show the seat with no windows and "100% left" (`normalized.headroom` 1.0, `usable: true`, `new_session.eligible`) whatever it has spent. When every other Codex seat is below the new-session floor, new sessions land on it however close it is to its cap. Once capped, only a 429 keeps it out, until the hold expires (an hour for a workspace-typed refusal, `codexWorkspaceExhaustionTTL`), and then it is chosen again. Cause: the usage response has `rate_limit: null`, and its only quota, `spend_control.individual_limit`, was not parsed. Check with `curl -s …/_subrouter/usage-status | jq '.[] | select(.plan_type=="self_serve_business_usage_based") | {id, windows}'`: pre-§42 prints `windows: null`, and from §42 there is a `spend` window (`spend/reached` once capped).

From §42 the seat is gated on its real cap (the 5% floor, `spend/reached`) but has no weekly pace or month-end drain. It ranks below every paced usable seat, as before, so billed usage is spent only when no prepaid seat can take the session. Left open: `SUBROUTER_RESERVED_ACCOUNTS` does nothing on it (it reserves a weekly budget the seat lacks). `individual_limit: null` reads "100% left" by design (no per-member cap). An unreadable `spend_control` fails the fetch, so the seat is unmeasured (`fresh: false`, an error on its `sr status` row) but still routes on its seed.

## §46: the saved-reset claim is undocumented; Anthropic accepted one from subrouter

The saved usage-limit reset (`cedar_ember`, §46) is claimed from the daemon with Claude Code 2.1.284's request and `User-Agent`. Observed 2026-09-29 (§46.7): Anthropic accepted one claim from the box's daemon with `result: "reset"`, `resets_left` 1 -> 0, the 7d meter 100% -> 0%, and `cooldown_until` about two minutes out (grant `opus55-launch-promax-20260921`). It is still a caution: the endpoint is not published, Anthropic's help centre says the reset "isn't currently available in Claude Code", and that can change. On `result: ineligible` with `reason: surface`, nothing is spent: `sr claude reset` says so and exits non-zero, the daemon logs the answer verbatim, and the reset stays saved (claim it on claude.ai before 2026-10-22 16:00 UTC). Do not retry or change the `User-Agent` to pose as another surface. A `cli_version` refusal is different: the daemon presents Claude Code 2.1.284, so if Anthropic requires a newer one, set `SUBROUTER_CLAUDE_CODE_VERSION` to the current Claude Code version in the holding daemon's environment and restart (no rebuild). That version is sent on every sweep usage read, so a stale one may grade the column `1 left !elig` pool-wide.

The usage endpoint rate-limits per login. Two reads of `/api/oauth/usage?cedar_ember=1&skip_spend=1` seconds apart drew `429 rate_limit_error: Rate limited. Please try again later` on 2026-09-29, failing the first two claims, and a read about two minutes later succeeded. Since §46.7 a claim uses the sweep's cached block when it is under 30 minutes old, and waits out any 429 (`Retry-After`, else 30 s, 60 s, 90 s) inside 4 minutes, resending with the same request_id, and it says how long it waited. A second claim inside the `cooldown_until` window was not tried.

Unverified: the sweep asks `?cedar_ember=1` without `skip_spend=1` (it needs `spend`), which Claude Code never sends. If that returns `cedar_ember: null`, the daemon reads the block with `?cedar_ember=1&skip_spend=1` in the background at most once an hour per account, so the column may be up to an hour stale. The owner should confirm the combination with one read-only GET. A claim takes the grant from that cached block only when it is under 30 minutes old and offers a claimable `next_grant_id`. A cached refusal is re-read live, Anthropic's POST answer decides, and a block read before the account's last claim POST or with another token (new login or refresh since) is never used.

The request shape is copied from the 2.1.284 binary and observed working once, not captured on the wire. An `unavailable` answer (`stamp_indeterminate`, `reset_unconfirmed`, or an unknown result) means the claim may have landed. The daemon keeps the request_id on disk until it knows, and the next claim on the account asks the usage page first (§170.4).

## §43.2 and §46.8: the public admin path from `sr`, and Codex anytime

What the commands for a box over the internet (`public_admin`, §43.2) leave open:

- **A named admin token lives on the laptop and crosses the internet.** It is the box's `admin_token` in `config.json` (0600) and travels over TLS pinned to the box's certificate. Leaked, it opens every public admin route from anywhere until revoked or expired. Renew before `EXPIRES`: `sr box` then says that the token is refused.
- **It is full admin on the private listener too**, `transcripts` included, to anyone reaching `:31415`, flag or not. Turning public admin off does not revoke it.
- **Every active admin-role token on the box becomes public with the flag.** The enable procedure audits them first. Nothing enforces it.
- **Account credentials can cross the internet.** With the tailnet down, `sr claude move` and `push` upload through the public listener, pinned. A box with `public_admin` off takes them over the tailnet alone.
- **A leaked token can spend every Claude account's one saved reset (§46.9)**, since `claude-reset` is on the public listener with the flag. Calls log `admin request by access token caller=<name> ... listener=public`, and each claim POST logs `claude reset claim sending` at WARN. Mitigate with `subrouter token revoke <name>` on the box. A spent reset does not come back.
- **A leaked token can spend Codex credits early.** The daemon honours `anytime=true` (§46.8) from any admin credential, public listener included, logging `WARN codex reset credit redeem anytime caller=<name> listener=…`. Refusing `anytime` on the public listener is an owner decision not yet taken.
- **The second way is only for a first one that makes no connection.** A tailnet connection that opens and then stalls is an error, because the request may have gone out.
- **A pin mismatch may be an impersonator, and nothing is sent.** Take the new pin only on the box over the tailnet (`subrouter fingerprint`), never from the endpoint, then `sr box add <name> --pin <pin> --keep-tokens`. A new box or reassigned address needs new tokens too: `sr box add` refuses to carry the stored ones to a new address or pin without `--keep-tokens`.

`sr codex reset` redeems anytime (§46.8), not verified live. No credit has been spent on a Codex account below its weekly limit, so whether ChatGPT's consume endpoint then resets, refuses, or spends the credit for nothing is unobserved. The daemon reports the answer verbatim and the line says it was early. Credits are finite, so the verb now spends one on an account that did not need it. Only the verb sends `anytime` (a CLI convention), but the daemon accepts it from any admin credential. A pre-§46.8 holding daemon ignores `anytime` and refuses as before, and the verb says to deploy it.

## Superset's terminal daemon outlives a logout; its shells lose Keychain, TLS, launchd (§47)

Measured 2026-09-30 with Superset 1.32.0 (bundled pty-daemon 0.3.5). `pty-daemon.js` survives a macOS logout and the app **adopts** it at the next login, so every Superset terminal, old tab or new, is a shell in the ended login's launchd bootstrap namespace. A tmux or screen server started before a logout does the same. In such a shell the user lookup fails (`user: unknown userid 502`, `id -un` prints the uid), `security` cannot create a keychain search (-50, then exit 44, read as "item not found"), Go 1.26's TLS verifier fails every handshake with `x509: OSStatus -26276`, `launchctl managername` exits 153, and `print` exits 141 `Reentrancy avoided` for every label. The subrouter daemon, a launchd job of the current login, is fine. How this broke `sr` and the deploy scripts, and the fix, is PATCHES.md §47.

How to tell: `launchctl managername` exits 153 (`Could not get manager name.`), where a current GUI login prints `Aqua`. On a §47 build `sr doctor` opens with `FAIL  login session`, verbs that write exit 2 with `refused: this shell belongs to a macOS login session that has ended`, and `bin/sr-triage` prints a `session:` line. Do not use `TERM_PROGRAM`: Superset sets `TERM_PROGRAM=kitty` and `TERM_PROGRAM_VERSION=0.42.0` on purpose. Its own variables are `SUPERSET_TERMINAL_ID` and `SUPERSET_HOME_DIR`, and `$SUPERSET_HOME_DIR/host/$SUPERSET_ORGANIZATION_ID/pty-daemon-manifest.json` has the daemon's `pid` and `startedAt`. A daemon started before your last login is the cause.

`gh` working proves nothing. `gh` 2.101.0 is built with Go 1.27.1, which on macOS loads roots from disk and skips the platform verifier when `SSL_CERT_FILE` or `SSL_CERT_DIR` is set, and Superset sets `SSL_CERT_FILE=/etc/ssl/cert.pem` when unset. In the same shell `gh api user` worked and `env -u SSL_CERT_FILE gh api user` failed with `-26276`. `sr` and `subrouter` (Go 1.26.5) ignore `SSL_CERT_FILE` on macOS. curl and node use their own CA stores and work. None of this reaches the Keychain or launchd.

Superset's own guard did not fire. Its daemon probes trustd (`security verify-cert` on the first certificate in `/etc/ssl/cert.pem`) once at daemon start and reports that in every hello. The supervisor acts only at adoption, replacing a daemon whose startup probe was unhealthy if its own probe is healthy, and by design never re-probes or kills one mid-life. The measured daemon was an auto-update handoff successor started at 02:31 in a live login, probed healthy, and was adopted by the 19:06 login still reporting `trustdHealthy: true`. Rerun from its shells, the probe exits 1 with `-26276`. The fix belongs in Superset: re-probe on hello or when host-service starts in a new login, and offer the restart. The restart closes every session, so it should ask first.

Remedy: open a new Terminal.app (or other non-Superset) window, since logout quits every app. A new Superset tab, tmux window or screen window is no way out. For tmux start a new server (`tmux -L <name>`; plain `tmux` joins the old one), for screen a new session (`screen`, not `screen -r`). Superset's Settings > Terminal > Terminal daemon > **Restart daemon** closes every Superset terminal and host-service starts a new daemon in the current login. That is a person's call: an agent never signals the daemon pid, which ends every Superset terminal (so `sr` does not print the pid). Quitting and relaunching Superset is not enough (it adopts the same daemon). "Quit Completely" stops host-service and the v1 terminal host, not the v2 pty-daemon (read from source, not run). No setting turns adoption off.

Left open (§47.7): pooled launches (`sr claude`, `sr codex`) are refused in such a shell, not served. On a team (cmux.com) credential source `sr status` still fails there with x509 (the refusal names no command for it). The quickstart script's `--peer` has no session check. The `Aqua` answer in a live GUI terminal was not observed from the shell this was built in.

## Before §50: a Fable session's first turn on the peer runs on Opus, the rest on Fable

Fixed by [PATCHES.md §50](PATCHES.md). It affects every build before it with a peer pool, on a Fable turn no local account can serve on Fable or Opus. That is every Fable session on a machine with no local Claude account (a cloud test box), on its first turn and after each hold ends, and any machine whose local Fable is spent with no local Opus account able to take the turn. The peer serves that turn on Opus although its target account has Fable left, and the next turns, forwarded under the hold, run on Fable. The model changes one turn in and the second turn reads the prefix uncached. The forwarding daemon logs `claude opus substitution unavailable; surfacing the fable error`, then `serving from remote pool` for the same session.

## Residual gaps §59 leaves open

- **A lookup that answers wrongly is believed.** Only a failed lookup falls back to the remembered address. A private or hijacked answer (10/20 handed out 172.16.0.1 at times) is dialed, and when that dial fails, the turn waits at the front.
- **A resolver that hangs** costs each new connection the dialer's 30 s before the remembered address is tried. A Codex websocket dial carries its 30 s handshake deadline in its context, so a lookup that hangs that long leaves no time for the fallback.
- **The memory is not on disk.** A daemon restarted during an outage (a deploy, a crash) remembers nothing until a lookup works.
- **A remembered address that moved** within the maximum age (a week) fails TLS, and a certificate error is answered at once, not held.
- **Codex websocket turns** get sticky DNS and never wait.
- **Tool calls** (`ssh`, `gh`) use the system resolver and still fail during a DNS outage.

## Residual gaps §96 leaves open

- **Two daemons can still read need differently near the bar.** Each daemon holds its own answer, so a daemon that read 1.02 holds `yes` at 0.98 while one that has read nothing above 0.98 since it started says `no`. The hold steadies each daemon's answer over time, not the pool's at one moment, and each daemon decides only for its own accounts.
- **Need's memory is lost at a restart and at a worker swap.** The new process answers from the figures alone. An unsettled claim is not lost: its record is on disk (§93.2).

## Residual gaps §102 leaves open

- **The record of a claim and its follow-up live in memory.** A restart or a worker swap forgets them. The next reading then speaks, and until it does the restored snapshot shows what it shows, without `resets_from_claim`.
- **The score refresh shows a Codex account's windows, not its count.** After a redeem that leaves the usage-status snapshot in place (the failover's), the re-score that follows republishes the account's windows from its read and keeps the row's count from before the redeem, unmarked, until the next sweep, at most 30 seconds later. This predates §102.
- **A 429 that names no deadline holds the account off for the daemon's own five minutes.** The follow-up waits it out, as every read of the account does.
- **The follow-up waits for the saved resets, not for every meter.** A meter whose usage answer never carries it, on an account that takes no turn, stays named in `not_read_since_claim` until a probe or a reply measures it.
- **Not measured:** how long Anthropic's usage endpoint holds a login off after a claim, what `Retry-After` it sends then, and whether a read at that deadline is answered.

## Residual gaps §103 leaves open

- **A hold at the claim's last check reads as a failed claim.** When §103's gate holds a real claim just before it sends (the roll came under 24 hours), nothing is sent, but the decision's verdict is `failed` and `sr status <account>` shows it so, as for the other last checks of §93.2. The reason says `nothing was sent: §103 holds it on the reading before the claim`.

## Residual gaps §105 leaves open

- **A Fable reset behind a week reset is not claimed for Fable.** Only the grant Anthropic names next is ever claimed, so an account out of Fable whose next grant is a week reset waits until that week reset is used, as before §103.

## Residual gaps §113 leaves open

- **The prices are a table that goes stale.** `sr status` names each plan with its monthly list price as of 2026-11 (`usagePlanLabels` in `cmd/subrouter/sr_status_table.go`). A price change, or a plan Anthropic or OpenAI adds, needs an edit there; until then a new plan prints as the provider names it, with no price.
- **The Codex Pro tiers rest on reports, not documentation.** OpenAI documents no `plan_type` strings. `prolite`, `pro` and `promax` for Pro 100, Pro 200 and Pro 500 come from third-party reports and one live reading of `pro` on an account billed $200; only `promax` was confirmed against a live answer there. If OpenAI names a tier otherwise, that row prints the raw string. Nothing in a Codex credential or usage answer is read beyond `chatgpt_plan_type` and `plan_type`. Since §136 a Codex add names the plan from the login token's `chatgpt_plan_type` claim and prints `Pro`, with no number, for `pro`, because nothing recorded tells the Pro tiers apart in that claim.
- **A server from before §113 says only `Max`.** It publishes `plan_type` `max` with no multiple, so its Claude rows have no price until it deploys. A Claude credential whose `rateLimitTier` names no multiple says `Max` too.
- **One Status per row.** The first fact that holds wins, so a spent week hides that the account is the active one, and a draining account does not say it is active.

## Residual gaps §114 leaves open

- **A switch back pays a cache write when only another daemon knows the way.** A chat goes back to the account that served its model within the hour (§114.3), and only the daemon that decided that turn remembers which one it was. If an outage hands the chat to another box in between, or somebody goes on with it on another machine, the turn is ranked like any change.
- **Codex sessions are not released on a model change.** A Codex websocket turn names its model inside the socket, after the account is chosen.
- **A change to a box's account whose turn is answered nowhere is not tried again.** The model is recorded when the turn is decided. When the turn then fails everywhere, the session is still on its account here, and the next turn on the same model is no change.
- **Haiku never sets the main model.** Nothing but the model tells Claude Code's main-thread Haiku requests (titles, summaries) from its turns, so a session that runs only Haiku, or a model outside Fable, Opus and Sonnet, records none.

## Residual gaps §115 leaves open

- **A main thread idle past the warm window goes cold while its subagents work elsewhere.** Their turns no longer keep its session warm, so its next turn is ranked again. Its own cache had expired by then too.
- **A Haiku subagent takes a drain slot while it runs.** Each subagent placed on its own is a live session on its account, though a Haiku turn spends little of the week.
- **Subagents started in the same instant landed on a draining account past its allowance.** Fixed by §117: see *Before §117* below.
- **The laptop ranked a box's accounts on the live counts the box last published.** Fixed by §117: it counts its own placements since the box's last body, so a fan-out started one subagent at a time spreads past the draining account in drain order.
- **A large fan-out keeps the session store above its 512-record cap for an hour.** The store never drops a warm record, and every new placement rewrites the whole file.
- **`sr status <session id>` names the main thread's account.** Of the subagents it says only how many are there too. For the place of each, read `/_subrouter/sessions`, where such a row carries `parent_session_id` and `agent_id`.

## Before §116: a Fable turn becomes Opus while a box has Fable left

Fixed by [PATCHES.md §116](PATCHES.md). It affects every build before it on a daemon with peers whose own accounts have their Fable meters spent and can still serve Opus, which is the laptop once its own account's Fable is spent. Each new Fable session, each Fable subagent placed on its own (§115), and each forced switch of a Fable session is rewritten to Opus and ranked on the Opus pool, where an account whose Fable is spent leads (§65). The laptop logs `substituting claude opus for exhausted fable pool` with `stage=pool_selection`, though a box account has Fable left. A turn the Opus ranking sends to a box account whose Fable is spent reaches it as Fable on the next turn, is refused (`remote pool target refused ... reason=exhausted`), and lands on another account, often the laptop's own as Opus.

## Residual gaps §116 leaves open

- **A held session placed as Opus moves when Fable comes back anywhere.** While no account has Fable left, its Fable turns go to its account as Opus (§116.1, rule 4). Once one has, the next turn is sent as Fable, refused, and moved there as Fable, on a cold cache. That is the rule (a Fable turn goes where Fable is), but it costs one cache write per session.

## Before §117: new sessions placed at once fill a draining account past its allowance

Fixed by [PATCHES.md §117](PATCHES.md). It affects every build before it, on a daemon's own accounts and through a box. A session counted as live only once its request was under way, so new sessions placed in the same instant all read a draining account under its allowance: twenty at once all went to an account allowed 4. A parallel fan-out of subagents is that many new sessions (§115). On a daemon's own accounts the admission gate moved six of the twenty elsewhere when they reached it. Through a box all twenty were served on that account, and every one of the box's `targeted placement` lines read `live_sessions=0`.

## Residual gaps §117 leaves open

- **A placement made while the laptop reads a box's usage body can count on neither side for a moment.** The laptop stops counting its placements once a body read after them arrives, and the box counts a turn once it judges it. The box then refuses a turn past the allowance `at_cap`, and the laptop places it again.
- **A warm session's turn is not part of a choice.** One that starts while a new session is being placed can leave the choice reading its account one session low, as before §117.
- **A Codex socket served here after its ranking chose a peer counts on no local account.** Only the transport that replays a POST moves a placement to the account it sends to, so the socket, or a request too large to replay, keeps its placement on the peer's account until it ends.
- **A session started on a preferred account on a daemon with no peers holds no placement.** `X-Subrouter-Preferred-Account-ID` places it without a ranking, so it counts once its request is under way.
- **The pool board's "would a new request go to a peer" row ranks the peers on their bodies alone**, without this daemon's placements since.
- **One daemon's placements are chosen one at a time.** Each choice reads the session store under one lock, so a large burst waits in line for a few milliseconds a choice.

## Before §118: Opus spends the week an account's Fable needs

Fixed by [PATCHES.md §118](PATCHES.md). It affects every build before it. An Opus or Sonnet turn ranks an account with Fable left on its pace, with §65's factor only reordering, and a warm session stays on its account until the week is spent. On 2026-11-30 six accounts had their week spent with 21% to 69% of their Fable meter left, about three accounts' worth of Fable no turn could spend before the roll, and one account nine hours after its roll had a quarter of its week spent by one Opus session.

## Residual gaps of keeping week for Fable

- **A pool short of week still loses Fable.** Nothing refuses an Opus turn for Fable, so where all accounts run out of week the rule changes little.
- **The share is a constant, half a week.** If Anthropic changes what a full Fable meter costs of the week, `WeekShare` in `internal/models/table.go` has to follow. Read the ratio of the week's burn to the Fable meter's on accounts that serve mostly Fable in `/_subrouter/burn.json` (0.48 to 0.57 on 2026-11-30).
- **A daemon that has just started measures nothing for half an hour**, unless its history covers the last hour, and keeps nothing back for Fable until then.
- **A family of Claude that nobody knows is taken for a small one.** Its turns go to accounts whose week is spent, as Haiku's do, until Anthropic's usage page shows a weekly limit under its name or somebody gives it a row in `internal/models/table.go`.

## Residual gaps §119 leaves open

- **The list prices leave some spend out.** Haiku 5.5's price above 100K prompt tokens ($0.50 and $2.50 per million) is not applied, because tokenomics prices hourly sums, not prompts. Bedrock and Azure answers count under the `fallback` account, which no row shows, and have cost routes of their own.
- **A warm session moved between daemons still reads `first` on the daemon it lands on.** Each daemon remembers only the threads it served. The move is subrouter's, but its rebuild counts as the client's.
- **A main thread's Haiku requests make the next rebuild read `model`.** Claude Code's titles and summaries are turns of the main thread, so the thread's latest turn is a Haiku one, and a rebuild after it compares against Haiku. A substitution that begins just after one counts as the client's.
- **The first rebuild of each thread after a restart reads `first`.** The thread memory is process memory, as the switch counter's is.

## Before §134: a pool session reads whatever feature flags another process saved

Fixed by [PATCHES.md §134](PATCHES.md). This affects every `claude-route` before §134. A pool session never fetches Claude Code's feature flags. It reads the copy saved in its config's `.claude.json`, so whichever process wrote that copy last decides the session's flags. On 2026-11-30 a process that was not pooled saved a copy that was not the operator's own login's answer. In that copy, `tengu_saffron_lattice` was enabled with a `planLimitsEndDate`. Claude Code 2.1.332 and 2.1.333 then said "Fable requires usage credits" on every Fable turn, and seven pool sessions were switched to Opus.

## Residual gaps §134 leaves open

- **A session that is already running keeps the flags it started with.** The shim refreshes the copy only before a launch. Whether Claude Code reads the saved copy again while it runs is not tested, so restart a session that was switched.
- **A process that is not pooled can still write its own answer between two pool launches.** The next pool launch writes over it. Whether pool sessions that are already running read it is not tested.
- **A `claude` started from a pool session's Bash tool does not ask.** It takes route `inherited` and reads the copy its parent's launch wrote.
- **A new Claude Code build can bring a client key the shim cannot see.** It happened from 2.1.339 to 2.1.354 (§147). The shim now tries every string in the build that has a key's form, and the last key that worked. A build that hides a new key gets no refresh, and `claude-route status` says `flags now:   NOT REFRESHED`.
- **A launch that does not get its answer within 3 seconds runs on the copy it found** (§147). The answer is saved for the next launch. If another login had written that copy, that one session has the wrong flags: restart it.
- **A lock that a crashed Claude Code left behind keeps the refresh off** until a running Claude Code clears it on its next config save.

## Before §136: Codex account words went to Codex as prompts, and a switch took accounts out of serving silently

Fixed by [PATCHES.md §136](PATCHES.md). It affects every build before it. `sr codex list`, `sr codex remove <email>` and `sr codex addr <email>` went to the real Codex CLI, as a prompt or an unexpected argument, and `sr codex add <email>` was refused as retired. A Codex add printed `Added account:`, or `Updated account:` for a re-login, and `Local Codex auth was left unchanged.`, which named neither the pool nor the plan. `sr switch`, `sr g` and `sr pick` took the exported record, and sometimes a second one, out of serving and printed only `Switched to <account>`. `sr status` counted the records the daemon refuses without naming one, and a Codex row's footnote said `re-add with: sr add`. `sr remove claude work`, `sr claude remove work --server <server>` and a local `sr remove <fragment>` could each remove a Codex account whose email contains the word. A pin of `--email a@example.com` was satisfied by a stored `data@example.com`. `sr switch` exported another provider's API key into `~/.codex`, OpenCode and pi as an OpenAI key.

## Residual gaps §136 leaves open

- **Every error of `sr` and `subrouter` starts with `subrouter:`.** `main` calls `commandExit(os.Stderr, "subrouter", err)` (`cmd/subrouter/main.go`) whatever program was typed, so `sr` prints `subrouter: usage: sr …`. Changing it moves many test pins.
- **The isolated Codex login ignores `SUBROUTER_CODEX_BIN`.** `isolatedCodexLogin` (`cmd/subrouter/sr_cloud.go`) runs the literal `codex` from `PATH`, while the launcher honours the variable. A machine whose Codex CLI is reachable only through `SUBROUTER_CODEX_BIN` cannot add a pool account. Honouring it needs `SUBROUTER_CODEX_BIN` in the tests' environment isolation first: an exported value would otherwise slip past the empty `PATH` that keeps the `migrate-isolation` tests from opening a real browser login.
- **A switch's pre-sync can still destroy a pool account's isolated login.** Before every switch, `SyncActiveToStoreBeforeSave` (`internal/accounts/codex_auth.go`) copies the login `~/.codex` holds into the pool record of the same account and stamps it `interactive-import`, without checking that record's origin or chain. When `~/.codex`'s token is newer, an isolated pool chain is overwritten and lost. The switch now prints `<email> now holds your own Codex login, copied from ~/.codex, …` for that record, even when the switch is then refused or fails, but the chain is still gone, and only a new `sr codex add <email>` gives the pool its own login again.
- **`--allow-shared-active` matches only a stored key or a ChatGPT account ID.** `codexIsolationSharedAccountAllowed` (`cmd/subrouter/sr_codex_migrate.go`) compares the selector with the record's stored key and its account ID, never its login email. For an account enrolled with owner claims the stored key is `codex-owner-<hash>`, so its email does not select it. The same holds for `SUBROUTER_CODEX_ISOLATION_ALLOW_SHARED`.
- **The daemon's refusal log names the stored key.** `logCodexRefreshSkipped` (`internal/accounts/codex_auth.go`) logs a refused record by its stored key, `codex-owner-<hash>` for an owner-keyed record, which no view prints (§87). Match the log to `sr list --ids`.
- **An add reports only the isolation gate's refusals as fixed.** `It was not serving the pool before, and now it is.` follows the isolation gate's answer alone, the check that the daemon's own page of its accounts gives (`codexDaemonRefuses` and `readCodexServing`, `cmd/subrouter`). A record the daemon refused for a terminal refresh failure or another host's claim also serves again after the add, because the new login clears both, and the add does not say so.
- **A row's re-add hint can pin a name that is no bare email.** `pinnableCodexEmail` (`cmd/subrouter/sr_codex_serving.go`) takes anything `net/mail` parses as an address, so `alice@example.com (workspace 1111aaaa)` passes, as a comment, and so does a legacy key `alice@example.com#ws`. A row whose login email and display name are both empty can still take such a pin from its stored key, and the `sr codex add` its hint names then does not work as typed. Local rows carry the login email, so they are not affected.
- **Some repair hints still name the bare add or a hard-coded `sr`.** The launch picker's reason for a broken Codex server row says `re-add with: sr add` (`claudeRowBrokenReason`, `cmd/subrouter/sr_claude_picker.go`), and so does the footnote of a Kimi subscription or Grok row (`providerReaddCommand`, `cmd/subrouter/sr.go`).
- **`trace`, `switch`, `g`, `attach-project` and `sr qwen` still take a fragment.** They find a stored record with `FindStored`, whose substring fallback picks the one record that contains the selector. Only removal and the add's pin take a whole name.
- **One `cmd/subrouter` test may be red under `sr-local-ci` on the Mac, and passes on Linux.** The test that deleted the path of the supervisor's Claude socket failed there on the base of §136 as at its head. `TestTheClaudeSocketComesBackWhateverHappensToItsPath` has taken its place, and nobody has run that one on a Mac.
- **`--only` cannot select every record alone.** When a legacy record is keyed by its bare login email and has no workspace of its own to tell it apart, and another record shares that email, `--only <email>` is refused, and the name the refusal suggests for the legacy record is that same email (`codexRecordSoleName`, `cmd/subrouter/sr_codex_migrate.go`). Where both records are in one workspace, the refusal names the other by its stored key, `codex-owner-<hash>`.
- **Two records of one email and one workspace get the same name.** A legacy `<email>#<workspace>` record with no user ID beside an owner-keyed record of the same account counts as another identity, so both can be stored, and the workspace suffix that tells records apart is the same for both (`codexRecordNames`, `cmd/subrouter/sr_codex_serving.go`). A failed migration login can name the same two things in its error.
- **The workspace suffix is an ID, not the name the login page shows.** Where two records share a login email, the views add `(workspace <id>)`, the first eight characters of the workspace ID (`InWorkspace`, `internal/accounts/codex_store_names.go`). No record stores the workspace's name, so the suffix cannot show it.
- **A not-serving reason and attest-legacy's skip can differ for one record.** A legacy record whose chain `~/.codex` holds reads `it was stored before isolated logins` in `sr status` and `isolation-check`, because the predicate checks provenance first, while `attest-legacy` skips it as `it holds the same login as your own Codex login (~/.codex)`. Both give `sr codex add <email>` as the remedy.
- **`held_as` does not see everything a server holds under a name.** A `provider=codex` removal that finds no Codex account reports a Claude profile only when its name matches exactly, in case too, and never a Kimi subscription, which lives in another store (`handleAccountDelete`, `internal/proxy/account_routes.go`). Then `sr remove WORK` with a server selected answers `server <server> has no Codex account named "WORK"` though the server holds a Claude `work`. The answer names another provider by its id (`a qwen-token API key`). `sr claude remove <name> --server <server>` for a name the server holds only as a Codex account gets no such answer.
- **A Claude row the sweep refused can still show its old meters.** §136 stops the usage-status backfill only for a Codex row built from a terminal credential verdict. A Claude row whose terminal error does not read like an auth failure, such as `reauth required`, `no refresh token` or a missing profile, is still backfilled with its last good meters for up to 15 minutes (the merge in `internal/proxy/usage_sweep.go`).
- **Team and hosted storage take only `codex` for a Codex add.** `sr account add openai` and `sr account add chatgpt` answer `unknown provider` (`cloudAccountAdd`, `cmd/subrouter/sr_cloud.go`): the fold makes only `sr add <vendor>` canonical. `sr add <email>` under that storage answers `unknown provider "<email>"; use codex, claude, openai-key, or anthropic-key`, not the `sr codex add <email>` pointer this machine's pool gives.
- **Team and hosted re-logins never say `Signed in again`.** A shared pool does not say whether it already held the account, so its add always reads `Added`. Only `sr account repair` of a shared account says it signed in again.
- **A server re-login can be called `Signed in again` when the server makes a new record.** If the server holds a legacy record keyed by a bare login email, a login of another workspace of that email matches it through `CodexIdentifierMatchesAuth`'s email clause, so the report says `Signed in again` while the server stores a new record (`serverHoldsCodexLogin`, `cmd/subrouter/sr_server.go`).
- **A server error is unreadable with a one-character admin token.** `redactServerRequestError` (`cmd/subrouter/sr_server_account_import.go`) replaces every occurrence of each secret, so a one-character token turns the message into `[redac[redac…`. Real-length tokens are not affected.
- **The same account under another name is not caught.** The near-name question compares names only. A Claude login's account email is known only after the login, and a setup token's organization only after Anthropic's probe, where `warnSetupTokenSharesOrganization` warns after the fact. A Codex add matches its login to a stored record by identity after the login, so the same account never makes a second record.
- **Some adds skip the near-name question.** Hosted storage builds its Claude profiles in a throwaway runner, which is not checked, and a Codex add to team or hosted storage is not checked either.
- **`--new` on a setup-token add does not check a server's exact name.** `sr claude add <name> --new` under a name a configured server holds exactly makes a profile of that name on this machine, where a browser login with `--new` is refused (`confirmNewProfileName`, `cmd/subrouter/sr_near_account.go`).
- **A named Claude add on a keyed machine can wait 5 seconds first.** It reads every configured server's Claude names before the login, so a server that does not answer delays it by up to 5 seconds. A setup-token add read no server before §136.
- **Some guesses surprise.** A Codex prompt whose first word is one letter from an account verb, such as `sr codex stats`, `track`, `pack` or `lint`, alone or with more words after it, is refused and needs `sr codex -- stats`. `sr export` suggests `sr import`, and `sr go`, `sr gs` and `sr gh` suggest `sr g`, which switches the account if run. A refusal that names two providers repeats the rest of the line in each offer, so `sr codex list claude work` offers `sr codex list work`, which is a usage error, since the Codex list takes no account. Nothing runs a suggestion.
- **`sr codex g`, `sr codex gui` and `sr codex add-key` reach Codex as prompts.** They are too far from an account verb for the typo rule, so they launch the real Codex CLI. Use `sr g` and `sr add-key`. So `sr g`, `sr gui` and `sr gui-switch`, which switch as `sr codex switch` does and cost the pool the same, have no `sr codex` form.
- **Completion has gaps.** No script registers for `cx`, though `cx __complete` answers. Codex API-key records (`apikey:<label>`) and the provider words in an account slot (`sr reset cl<TAB>`) are not offered. With `SUBROUTER_CODEX_SERVER=<box>`, `sr remove <TAB>` offers this machine's Codex names and those of every box that gets turns, not only that one's. A box for commands alone adds no names. With `--server <server>` typed before an account slot, as in `sr claude remove --server box <TAB>`, nothing is offered, though the daemon's peer names could serve it. Bash splits `--server=box` at the `=`, so only `--server box` completes there. On a Linux box whose systemd socket unit is active, completion's loopback read can start a stopped daemon.

## Before §142: a saved reset the pool did not reach in time expired unused

An automatic claim needed under 1% left on the meter, so a reset on an account the pool did not empty before the expiry was lost, with nothing in the log. `sr status` shows the first expiry of each account. On an older build, claim by hand with `sr claude reset <name>` before then.

## Residual gaps §142 leaves open

- **A daemon that is down or asleep for the whole last hour loses its resets.** Only the daemon that holds an account claims for it. A laptop that sleeps through the hour claims nothing, so claim by hand before you close it.
- **With every reading refused, a daemon that starts in the last hours claims nothing.** It has no answered reading of its own to go by (§169), and a claim by hand has none either. The same goes for a second try after Anthropic refused the first claim, since any claim outdates the reading before it.
- **After a claim whose answer got lost, nothing is sent while no reading can be had** (§170.4). If that lasts to the end of the hour, and the claim used nothing, the reset is lost. The log says `may_have_landed`. By hand the same holds.
- **A page that shows the old figures for more than ten minutes after a claim is believed** (§170.4). The same request then goes out again, with the same id and for the same reset. That the provider takes it for the claim it had is what both clients count on, and was not seen live. Only a grant with several uses left could lose one more.
- **A reset the provider will not accept yet cannot be claimed.** A grant that applies only at a limit, a paused one and one in a cooldown are judged again at each pass, and the decision says why. None of the resets held on 2026-12-21 needs a limit.
- **A Codex credit has not been seen redeemed below the weekly limit** (§46.8), and that it restarts the seven days is assumed. OpenAI can answer `nothing_to_reset` there, which uses no credit. The daemon then tries again every ten minutes of the last hour (§170.1), and what is refused to the end expires as it would have.
- **A Codex expiry comes from the credit list, which the daemon reads when the usage page's count contradicts the last one, and else once a day.** When somebody uses a credit in Codex itself within minutes of another one coming, the count stays the same, and the page may show the wrong date for up to a day. While no read has succeeded, the daemon knows no date and claims nothing for it.
- **What the account spends in the last hour is not given back.** That is 0.6% of a week for an account on pace.

## A client machine's relay (§153)

- **A withdrawn token is good at the other box for up to 15 seconds,** and for as long as the two boxes cannot reach each other. Revoke it at both when that matters.
- **Two different tokens with one name.** When each box has minted its own token under the same name, neither takes the other's, and the log says `a client token of another box has the name of a different one here`. Give one of them another name.
- **A relay's own restart refuses new turns until its running ones end,** for up to 5 minutes, since it closes its port first. To change its binary, stop it at a quiet moment.
- **After a reload the next worker counts no session that still runs on the old one** (§151.3), so for the length of those turns an account can be given more than its number, by either box.
- **A Codex socket whose account runs out shows the client that error once** when its box has no other Codex account, as before. The client's next turn is served by the other box's.
- **An account can go one session over its allowance when the whole pool is full.** After two refusals a turn is served on the box's own first choice (§31).

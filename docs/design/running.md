# Running it without a gap

Every agent on a machine talks to one daemon. When that daemon is away for two minutes, every agent waits. When it is away for two hours, they die. So a change of build, of a setting or of a machine happens beside something that serves, and whatever fails leaves the old thing serving.

A *worker* is the process that serves. The *supervisor* starts it, holds the addresses and replaces it. A *box* is a machine whose daemon holds accounts.

## One process holds the addresses

The supervisor opens every address a client uses, once: the TCP port, the public TLS port, Claude Code's socket and the socket for draining. Workers come and go behind them. A deploy closes none of them.

- **A worker never opens a client's address itself.** Two workers live side by side during a deploy. The one that leaves would remove the socket's file under its successor.
- **Running out of file descriptors ends no listener.** Too many open files, or a client that hung up before it was accepted, says nothing about the listener. The accept loop pauses and tries again. Ending it ends every connection.
- **An address that cannot be opened stops only itself, where another one serves.** A bad path for Claude Code's socket is logged, and TCP clients go on. If it stopped the daemon, launchd would start it again without end, and everybody would be down.

### The socket's path is watched

A Claude Code session knows one address for its whole life, the path of the socket. It has no second one.

- A deleted path is bound again within seconds. The process that holds the socket sees nothing by itself: it goes on listening on a file that no client can find, and reports that it serves.
- A path where somebody else's live socket answers is left alone, and tried again. Only a dead socket of this user, private to them, is removed.
- A folder that others can write to, or that is a symbolic link, is refused. When the folder is replaced, the path is bound in the new one.

### After a reboot the address may not exist yet

A box listens on its Tailscale address. At boot that address does not exist until Tailscale is up, long after sockets open. A plain bind fails, systemd does not try a failed socket again, and the box stays down until a person logs in (found in the audit of 2026-09-28). So the bind must not need the address (`FreeBind`), or it must be tried until it works, with no limit on the number of tries. To start after `tailscaled` does not help: its process runs before the address is there, and for a socket unit the order is a cycle.

## A new build takes over

The new worker starts beside the old one. It gets the clients when it is ready, and the old one finishes what it has. If it does not come up, the old one goes on, and nothing has to be put back but a file.

- **An update restarts nothing.** The owner accepted one restart of the laptop, by 2026-11-21, so that no later deploy needs one. A deploy of a running supervisor works over ssh too, since it asks launchd for nothing.
- **A changed setting is an update too.** A change to the service file needs the job unloaded and loaded, which closed a team's port for about a minute on 2026-09-22. So what may change lives outside that file and is read by each new worker.
- **A box serves throughout.** On 2026-12-22 a box answered nobody for 6 minutes and 36 seconds, because its old process waited for stuck requests before the new one started. The owner, 2026-12-22: "we probably should fix that stealing on stuck requests with some sort of dead letter pattern. Good program design." So the next worker serves before the last one leaves, and [a stuck request is cut](#what-a-leaving-worker-waits-for).
- **The supervisor's own build is proved as well,** before what serves is let go. A supervisor that does not start takes every address with it.
- **Whoever asked hears how it ended.** A refused build is an error for the command that asked, and the reason is in it.

### Not ready is not dead

Ready means that the daemon can rank its accounts. It serves without that. While one provider's logins are all dead, the ready route answers 503 for as long as that lasts.

| Situation | What a 503 on the ready route means |
|---|---|
| The first worker after a start | Serve with it, and log it. On 2026-09-04 a supervisor refused such a worker, and one provider's dead logins took the whole proxy down, twice. |
| A new build beside a ready one | Refuse it. The old one serves. |
| A new build beside one that is not ready either | Take it. Otherwise such a box can never be updated. |
| A running worker that is probed | It is alive. Any answer counts. Only no answer at all means that it serves nobody. |

### What a deploy asks

- **Health is not enough.** The health route answers 200 from a daemon whose other routes are broken. The provider's route, the identity account and Claude Code's socket are asked too. Without an identity account, every session on the socket loses tools without a word.
- **Ask which build answers.** A deploy printed success while the old binary went on serving, once because launchd had not done the restart and once because the file it replaced was not the one the job ran. The process that answers names its build, and that is compared with the new file. An answer that got lost, a timeout for one, is settled the same way.
- **Ask who answers.** Something at the socket's path that says "ok" need not be the daemon. A stand-in says so as well, and must, so that new sessions take the pool. A check that cannot tell them apart reports a dead daemon as deployed.
- **Compare with the build before.** A check that fails in the same way for the old build measures the machine and not the build. A machine that holds no accounts of its own fails some checks with every build.
- **A build that serves is kept when only the machine is at fault.** Accounts that need a new login, or a socket that another process holds, end in "incomplete" and not in a rollback. Going back would not repair either.
- **No check asks a provider.** On 2026-09-16 a deploy put a good build away because the pool was spent: the check was a real turn, which waited too long, and the timeout read as a missing route. The owner, 2026-12-22: "my plans are meant for Claude Code". So the route is asked with a method that the daemon refuses by itself, and nothing here dresses up as Claude Code. Where a real turn has to be proven, the real client makes it, and the daemon's log says which account served it.

### The file on disk is the build that serves

A worker that dies is started again from the file on disk. So a build that nobody has seen serve must not stay there. A refused build is taken off the disk again, by a process that outlives the shell that asked. An agent's tool that runs into its time limit kills its shell. One such kill left a build that never came up in the worker's place, ready for the next crash. What could not be put back is named, with the command that does it.

### A binary is never written over

On 2026-09-01 a hand-made deploy took the laptop's daemon down for about 14 minutes and 53 restarts. It copied the new binary over the running one.

- macOS ties a signature to the file. A copy onto a file that a process has open leaves a signature that no longer fits, and every start is killed. Copying the good bytes back does not help. So a build is staged beside the old one, signed and renamed. A rollback does the same.
- Every build is signed under the same name. The Keychain knows the daemon by it. A bare `go build` does not sign. A build is run once before it takes the place of another, so one for another machine never gets there.

### Going back

The way back is the build before, and nothing older. The laptop held 25 old binaries on 2026-09-28, 19 of them too old to be started safely, and a swap script picked one of those by default. So a deploy keeps a few and removes the rest. Forward is safe. Three doors open one way only:

| A build from before | Does this to the pool |
|---|---|
| Claude logins were packed for the Keychain | Every pooled login becomes unreadable after its first refresh. |
| The daemon stopped making its own proxy token | The daemon's token and the one in `~/.claude/settings.json` part, and every client gets a 401. |
| Codex logins became the pool's own (2026-09-24) | It writes a pool login into `~/.codex/auth.json`, and the next refresh by either side ends the other's. |

## What a leaving worker waits for

A worker that is told to stop takes nothing new and finishes what runs.

- **Every listener drains, and Codex sockets too.** On 2026-09-28 a restart ended 9 milliseconds after the signal: only the private port was waited for, and every answer on the public one was cut. The server's own shutdown does not wait for a websocket.
- **It waits for turns and not for connections.** A Codex client keeps its socket open between turns. Waiting for sockets would hold each restart to its limit. Until the end an open socket may start turns. After that a new turn is refused with code 1012, and Codex connects again and sends it again.
- **It tells clients to go.** A client with an open connection stays on the old build for hours otherwise, and fixes never reach it. An answer says `Connection: close`, and nothing in flight is cut.
- **An idle connection is kept for 620 seconds** by a worker that stays (the owner's decision of 2026-09-24, over 90 seconds). A load balancer keeps its own for up to 600. If the worker closed first, a request could meet the closing.
- **What has stopped moving is cut.** In a leaving worker a request that has moved no byte in either direction for 5 minutes ends, with one line in the log that names its session and what it waited for. Clients give up a silent turn after about 300 seconds, so nobody waits for it. What moves is never cut, however long it takes. A worker that stays cuts nothing.
- **The limit is the daemon's own, 10 minutes.** The owner decided on 2026-09-29 that a deploy waits for the old process by the clock and up to that limit, and kept it when a reviewer asked for 90 to 120 seconds: no turn is cut before the daemon itself would end it. A rollback waits one minute, since it leaves a build that failed.
- **A stop closes the addresses first.** A port that takes a connection and has nobody to answer it is worse than one that refuses it. The client waits and does not try again.

### Draining by hand

A person on the box drains it, resumes it and reads its state with no token (the owner, 2026-09-29). It goes over a private socket that only root and the service's user can open. Both can stop the daemon anyway. From elsewhere it needs the admin token or an admitted Tailscale identity, and the public address offers it only to a named admin, where that is switched on.

A forgotten drain looks like a spent pool, so each drain and resume is logged with its caller. Once the daemon has been told to stop, no resume undoes that. There is no need to drain before a restart. A restart drains.

## When a worker fails

| It | Then |
|---|---|
| exits | The next one starts at once from the file on disk. |
| goes silent | It is replaced after three probes in a row without an answer, 30 to 75 seconds. The new one starts first. What the silent one still sends is left to finish. |
| goes silent and no other comes up | It stays. It may still be sending answers, and nothing better is there. |
| comes up, and exits again and again | At the third failure in 10 minutes another machine answers Claude Code's socket, until a worker has stayed up. |

- **A silent worker has to be noticed by the supervisor.** With retries on, Claude Code sends its turn again every 10 minutes without end (measured 2026-11-21).
- **A sleeping Mac is not a silent worker.** Sleep stops every process. A probe that comes late says nothing, and neither do the misses before it. Lateness is read from the wall clock, because Go's own clock stands still during sleep.
- **Ready and then dead is the failure that hides.** Each start succeeds, so nothing gives up, and each exit cuts every answer. It has to be counted. The time a worker must stay up doubles each time, from 90 seconds to 15 minutes, so that sessions do not move back and forth.
- **A stopped process never closes a connection.** It is killed 15 minutes after its last client left.
- **The supervisor can be stopped at any time,** also while no worker comes up.

## When the daemon is gone

On 2026-11-21 a stopped test run unloaded the laptop's job. launchd forgets a job that is unloaded, so its promise to keep it alive had nothing to hold. It stayed out for 2 hours and 22 minutes, and 242 agents died while both boxes were healthy. Two things follow: something loads the job again, and another machine answers meanwhile.

### Something loads the job again

A second job, with nothing else to do, looks for the first and loads it.

- Only launchd's code 113 says that a job is not loaded. Any other answer says that this shell may not ask.
- It never restarts a job that is loaded, however quiet. Two watchers that restart each other are worse than none. A daemon that hangs is the supervisor's to notice. A job loaded from another file, or whose file is missing, is reported and left alone.
- It tells the person when it had to act, in a banner that needs no click. It runs `launchctl` by its full path, never by name.

A stop that is meant is announced, with an end, at most a day away. A mark that is over, unreadable or about another job counts for nothing, so a forgotten one cannot switch this off. A plain `sr daemon down` announces nothing and is undone, because a stray one from an agent is the accident itself. A script that has to unload the job announces that, and a script that dies in between leaves a mark that ends within three minutes.

### Another machine answers meanwhile

While no worker serves, Claude Code's socket is answered from a box.

- **It waits 30 seconds first.** A crash is over in about 15. A session that moves for that pays for its whole prompt cache for nothing. A request that waited is then sent on, or its connection is closed without an answer, which a client tries again at once.
- **A session goes to the box that holds it,** and any other to the same box each time. The record of who holds what is read however old it is, since nobody renews it now.
- **A 401 never reaches the client.** Claude Code would drop the pool for the login stored on the machine. A box's 401 becomes a 503.
- **No wait over 60 seconds reaches the client.** Without its retry setting Claude Code fails at once on a longer one, and with it the session sleeps for the whole of it.
- **A turn is sent on only while no box has seen it.** After that the client repeats it. A silent connection is given up after about 20 seconds, and not after the 150 that a slow first byte may take.
- **One 401 from a box proves nothing about the box.** It may be the provider's, passed on. Two such answers once took both boxes out for 10 minutes while they served every turn. The box is asked directly whether it takes this machine's token.
- **A pinned session waits.** It was promised one account, and a box has others.
- **Account calls are not a box's to answer.** The client keeps whichever identity answers. The one exception is `policy_limits`: a session that starts without an answer to it loses web fetching and two more tools for an hour (seen live 2026-11-21). It gets the daemon's last answer, and a box's when there is none.
- **Going back is decided by what serves.** On 2026-11-25 the stand-in probably kept the socket from a working daemon for three and a half hours, because it waited for "ready" from a daemon that had no Codex score.
- **It can be tried on the living job.** The supervisor lets go of the socket for a stated time, at most an hour. A way out that is only tried in an outage is not known to work.
- **It ends itself when it is in the way.** A process that holds the path and does not serve makes a healthy daemon unreachable.

## launchd and systemd

- **Wait for the job and never for the port.** The port is free a second after the signal, while the old process drains for minutes. Loading a job whose name is still taken fails with a bare "Input/output error".
- **Once a job is unloaded, it is loaded again whatever else failed.** A step that returned early left the laptop with no job at all.
- **What runs is what launchd says,** and not what the file says. The two differ after an interrupted run.
- **Change only a job that can be loaded again:** one loaded from the file in hand, while that file exists.
- **A shell that outlived its login cannot reach launchd,** and one over ssh can unload a job but not load it. Such a shell is refused before anything changes.
- **A service file is written whole and at once,** and what a person added to it survives. On 2026-09-28 a second run of the installer would have dropped seven settings from the laptop's file, the socket and the box among them, and the daemon would have come back healthy without them.
- **An installer refuses what the daemon would refuse at start.** Otherwise the daemon comes back in an endless loop of restarts.

### One change at a time

One lock covers every program that changes the job or its files. It is held by the process that works, so it is free when that process dies, and no wait for it is without a limit. On 2026-11-21 six stray runs sat on a helper that ignored the signal to stop, for hours, and would have blocked every deploy. A backup is taken under the lock. One taken before it once overwrote what another run had just written.

## The log

On 2026-09-28 the laptop's log was 930 MB on a disk that was 98% full. Nothing on a Mac rotates a user's log, and more than half of it was one line for each turn that stayed where it was.

- The daemon keeps its own log small: 64 MB and three older copies. On a box the journal does it.
- It copies the log and empties it in place. The supervisor and every worker write to one open file, and after a rename they would go on in the old one. For the same reason nobody removes the live file: its space comes back only at a restart.
- Rotating leaves 1 GB of the disk free, or keeps only the newest part. A retry that filled the disk would fail the daemon's own files.
- What happens on every turn and changes nothing is logged at debug. A client that hung up is a warning. An error is ours.
- A bad log setting is reported, and the default is used. A refusal to start would be an endless loop.
- `grep -q` at the end of a pipe ends the program before it. A deploy misread a long log that way on 2026-10-01.

## Memory and speed

### A request is in memory once

A conversation is megabytes, and it is sent with each turn. On 2026-12-22 a box with 1.9 GB began to swap at about 130 open turns, each with its request held twice.

- Everything inside shares one copy: the look at its model, the retries, the wait and the way to a box. It is let go at the first byte of the answer, since nothing sends the turn again after that.
- All turns without an answer together keep at most a third of `GOMEMLIMIT`, or 1 GB when none is set. One past that gets a 503 that asks it back in 5 seconds. A turn that finds nothing kept is always let in, or a large one would never be served.
- During a deploy two workers live side by side, and each has the whole of `GOMEMLIMIT` for itself. So that is under half of the machine's memory. When the kernel kills a worker for memory, the supervisor starts the next, and systemd must not stop the service for it (`OOMPolicy=continue`).
- The conversation is not read to find the model. Three passes over every request took 21% of a box's processor. Whether it is valid JSON is the provider's to say.

### A place is held only while it is used

A large upload takes one of four places. On 2026-12-22 a turn that moved to another account before it was sent kept its place for ever, and after four of them every large turn waited until its client gave up. So a place is held only while the provider's connection reads, it comes back however the attempt ends, and after 30 seconds without one the turn is sent anyway. The queue for the account comes first and the place second. Otherwise four turns for one busy account hold up everybody.

### A turn costs the same with 10 sessions or 10,000

On 2026-12-22 a box with 2,200 stored sessions spent a whole core on 10 requests a second. It read and sorted the list several times for each. Now the file is read again only when another process has replaced it, and sessions are counted as they change. `BenchmarkTurn` measures it.

## Tests stay off the living machine

The outage of 2026-11-21 was a test's. It had its own `PATH` with a false `launchctl` and no name of its own for the job. When the test was stopped, its folder went, and a run that outlived it reached the real `launchctl` with the live job's name.

- A test that can change a service uses a job name, an address and a folder of its own. It fails when it sees the live ones.
- Nothing that a test starts outlives it. It signals only processes that it can prove are its own: a wrong number in a file could have stopped everything the user runs.
- On a Mac the scripts' tests refuse to run outside a sandbox that is shown to hold. A variable that says so is no proof.
- No test sees the developer's home. One printed live login tokens on 2026-10-29. An exported setting beats a changed `HOME`, so every variable that moves a store is cleared as well (`testenv`). A new one is added there.
- The clock and the load do not decide a test. A fixed date that passed made every pull request red from 2026-10-22. A test waits for the event and not for a number of milliseconds, and a red one is repaired at its cause, with no longer wait and no second try.

### Which tests run where

- **The full suite runs when somebody starts it.** The owner, by 2026-11-21: "we were probably doing way too much CI". A push runs the public check and two short tests. A bad merge costs a fix and not an outage. When other people depend on this, deleting one early exit in `ci.yml` brings the gate back.
- **No macOS job on GitHub, and no required check** (the owner, 2026-09-29). GitHub compiles the Mac's code and never runs it. `ops/bin/sr-local-ci` runs the suite on a Mac when asked, away from the live pool, the logins and the Keychain. Ask for it when a change touches launchd, the Keychain or a Unix socket.
- **Docker keeps its build cache under about 6 GB.** On 2026-11-22 the caches had filled the disk to 98%. What a run used within a day stays, so it is a goal and no ceiling.

## Releases and upstream

- **Every way to install or update fetches this repository's releases** (the owner, 2026-11-25), never upstream's, which have none of this fork's changes. `ops/publiccheck` fails on an address that does. The names on npm and PyPI are upstream's.
- **The Go module is `github.com/discordwell/subrouter`** (the owner, 2026-11-24), so that agents and tools that look for subrouter land here. Easy merges from upstream are not needed. Code that is ported gets its imports renamed.
- A release is a tag on `main`, tested, with checksums, and it is never changed afterwards.

### What was decided at the merge with upstream

The owner's decisions of 2026-09-24. Some are explained elsewhere.

| Question | Decision |
|---|---|
| Codex logins | The pool has its own. `~/.codex` is the person's. `sr switch` puts a pool login there when asked, and the pool stops serving it. |
| Tokens for clients | Each has a name. |
| Tailscale | It stays for now and is allowed, but it is never the default. Access by Tailscale identity is off, and refuses to start with an empty list. |
| Claude's one-year tokens | As upstream has them. |
| The words of the commands | Upstream's. |
| Health | The full answer on both ports. |
| An idle connection | 620 seconds. |
| The admin routes without a token | Open to this machine, as upstream has it. The public port has the API only. |

## A box on Lightsail

The owner, 2026-12-22: "something that somebody else can just pick it up and throw it to their agent, and their agent will be able to make a similar setup and not have to figure everything out the hard way". So the [guide](../../ops/deploy/lightsail/GUIDE.md) is written for an agent that has the repository and nothing else. Every command says what to expect, and a test runs every one.

- **One machine runs a box's logins.** A login dies when a second daemon renews it. A file on the machine names the one that may start, and it is checked at every start, so a machine that gave its state away stays silent after a reboot. A copy made from a snapshot does too.
- **A move goes to a fresh machine,** bigger or smaller. A snapshot of 60 GB took 21 minutes and fits no smaller disk. A move takes about a minute without service (64 and 77 seconds by hand on 2026-12-22).
- **The way back copies the state first.** The old machine's logins are spent by then.
- **After a failure the same command goes on** from what it finds, and not from its notes. A failure before the stop leaves the old daemon serving.
- **A daemon that others can reach needs a proxy token to start.** Until 2026-08-13 one without a token served every subscription to the whole tailnet.
- **The guide says what the plans' page hides.** The small plans sustain 0.4 cores, and traffic can cost far more than the machine: about $5,000 a month at 8 requests a second. On 1 GB a daemon was killed for memory five times in half an hour, so that is the least.
- **Count what is passed on.** A turn that goes on to another box is logged in another line. Counting one of the two lines misses 4 in 10.

## Tools that answer a person

A wrong answer that sounds sure costs more than none.

- **A tool prints the daemon's verdict and does not work one out.** On 2026-09-16 `srq` said that nearly every account had room while every one of them refused. The limit in force was one that it did not show.
- **What was not read is "unknown",** and never 0 or the last value. A window that a provider does not publish is a third thing, and it is not shown as a fault.
- **A deploy says when the tools are older than the daemon they read.** On 2026-09-28 one ran seven merges behind.

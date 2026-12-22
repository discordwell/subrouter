# How logins are kept

A login is what an account signs in with. A browser login has an access token that lasts hours and a refresh token that gets the next one. A Claude setup token lasts one year and has no refresh token. An API key never changes.

Nearly every rule here exists because of the refresh token. It works once. Whoever presents it gets a new pair, and the old one is dead. So a login can be lost in three ways: two holders present the same token, the new pair is not written down, or a command deletes the only copy. Only a person at a browser can bring it back.

## A refresh token has one holder

**A browser login is never in two places.** Two daemons that hold one login both renew it in the same minute, just before its access token expires. The second presents a token that the first has spent. Two Claude accounts that had been copied to a server were lost this way.

- A setup token and an API key may be copied, because nothing rotates.
- A browser login is moved and never copied. A request to copy one is refused.
- `sr claude add <name>` mints a setup token, and `sr claude addr <name>` is the browser login (the owner, 2026-09-24, on taking over upstream's commands). The two words stay apart because the two logins may be handled so differently.
- A pool login is not the login that you use yourself. [Your own logins stay yours](#your-own-logins-stay-yours) has that half.

## Renewing a login

One place renews, under one lock for each login, and it reads the login again after it has the lock. The caller that waited finds the new pair and presents nothing. That holds for two workers side by side during an update, and for a command beside the daemon.

### After the token is presented, nobody may cancel

The provider ends the old pair when it reads the request. From then on the only copy of the new pair is in its answer. So the exchange and the write run on clocks of their own, and a caller that hangs up changes nothing. A caller may give up while it waits for the lock, and only then.

### The new pair is written until it is stored

A failed write is tried again until its clock runs out. On 2026-09-27 a loaded Mac killed four Keychain writes after five seconds each, and two accounts were dead minutes later. The owner approved the repeated write on 2026-09-28.

When the usual place does not take the new pair, it goes to another place on the disk, and the next read finds it there. An error in the log names the login. Three rules come with that:

- **Never delete such a file by hand.** It can hold the only live refresh token.
- **An older rotation never replaces a login that was given later.** The spare copy says which pair it replaces, and it counts only while that pair is still stored. "The later expiry wins" is not enough: a login from another machine can expire sooner than the dead one it replaces.
- **Compare the token pair and nothing else** when you ask whether the stored login changed meanwhile. Claude Code changes other fields without renewing.

What still loses a login is a process that dies between the answer and the write, and a machine on which nothing can be written.

### When the provider refuses an access token

A refused access token is not yet a dead login. Somebody else may have renewed it.

- For Claude, the stored login is read again before the account is marked. A different token there replaces the refused one, and nothing is marked. The daemon does not force a renewal of a Claude login after a 401.
- For Codex, an answer of 401 with the code `token_expired` renews that login at once, whatever expiry the token itself claims. On 2026-11-16 two accounts were refused every 30 seconds for hours while their tokens claimed eight more days, after a change of plan. It is renewed only if the stored token is still the refused one, so two readers of the same refusal present the refresh token once.
- A lookup of the stored login goes by its exact key. A search by part of a name can answer for a removed account with another one whose email contains its name.

### A login ends by itself

A Claude login ends some weeks after the browser sign-in, however often it was renewed. In the month to 2026-12-22 nearly every Claude account of two boxes went dark that way, for 1 to 18 hours, until somebody saw it. So `sr status` says it from five days before, with the command that signs in again.

- The date is in the credential from the sign-in, as `refreshTokenExpiresAt`. It has to survive every renewal, move and import.
- An account whose date is lost has none, and nothing is guessed for it.
- A login may end up to three days before its date, so a range is shown.

## Claude Code renews the same login

Claude Code can run in the folder of an account that the daemon serves, with `sr claude run` or `claude remote-control`. It renews that login itself, five minutes before the expiry. When its refresh token is refused, it clears the login from the store that both read. One overlap cost an account until somebody signed in again (measured with Claude Code 2.1.332 on 2026-11-30).

So Subrouter takes Claude Code's own locks, in Claude Code's own way:

| Lock | What it guards | Rules |
|---|---|---|
| `.oauth_refresh.lock` in the folder, then `<folder>.lock` beside it | A renewal, and the whole of a move | Each is a directory. One that was not touched for 60 seconds is stale and may be taken over. The holder touches it every 5 seconds. |
| `.storage-write.lock` in the folder | One read and write of the store | Stale after 15 seconds. A new pair in hand is written even without this lock. |

- `<folder>.lock` is a directory of Claude Code's. A lock file of ours with that name shuts us out.
- Under the locks the login is read again. A new access token there is used, and nothing is presented, even when a renewal was asked for by force.
- Just before the token is presented, the locks are checked once more. A laptop that slept may have lost them.
- A lock that is not free within 10 seconds is no verdict on the account. The next caller tries again.
- The locks are for a renewal and a move, never for the read of a turn.
- A cleared login is left as it is, and the message says that it needs a new sign-in.

Two gaps stay. A turn that is under way when Claude Code renews gets a 401. And another version of Claude Code may lock in another way, so read its build again when renewals start to collide.

## No answer is not a dead login

Only a forced switch moves a conversation: a spent window, a dead login, an account that is gone, a refusal. A deadline, a network fault or a store that does not answer keeps the account (the owner, 2026-09-28). In that night a slow Keychain read was taken for "no login". Of 15 moves, 14 followed such a reading, every account was healthy, and each move cost a warm cache.

| What the store says | What it means |
|---|---|
| A login, no login, a login without tokens, or the provider's refusal of the refresh token | An answer. It stands at once. |
| The file or its lock is refused by the system: wrong owner, a directory, a loop | An answer too. Every later try would say the same. |
| A deadline, a killed process, too many open files, a locked Keychain | No answer. Nothing is marked, and the conversation keeps its account. |

**No answer has an end.** A store that never answers would keep its conversations for good, and each turn would fail: 20 of 20 warm turns and 5 of 5 new sessions did in a test. So these bounds hold:

- After 15 minutes of refusals the login counts as dead until the store answers. At least three reads must have failed, with no gap of over 12 minutes between two of them.
- When the reads only hang, the bound is one hour. A loaded Mac hangs too, and load must keep the account.
- A read that was cut by the caller's own deadline never counts.
- One answer ends the count, and the account is back at once.

Until then, new conversations go to other accounts, unless no other can serve. (With `--sharing-policy enforce` that check overlooks an account leased to another machine, so a new conversation can be refused although this one could serve it.) A warm one stays. A warm turn that finds no answer is served by another machine for that turn or gets an error that the client tries again.

The same holds for a list of accounts that cannot be read. An account whose login did not answer at start stays in the list. A reload that dropped such accounts ended their conversations' places for good.

**A refused login leaves at once.** A Codex record that the daemon will not serve is out of new placements from the first look, and its row never shows the limits of the time when it still served.

## The macOS Keychain

Claude Code on a Mac stores a browser login in the Keychain. The Keychain is slow under load, and it has more than one way to say something false. Linux uses files and had none of these faults.

- **A long value may come back as hex.** `security` does that to a value with a line break in it. Every account of one pool became unreadable after its first renewal. A value is written on one line, and a hex value is decoded.
- **Exit code 44 means "no such item", except when the text names `SecKeychainSearchCreateFromAttributes`.** Then nothing was searched. That is no answer, for a read and for a delete.
- **`security` runs as `/usr/bin/security`.** A daemon with another `PATH` would find none, or a wrong one. A tool that did not start is no answer and never "no login".
- **The item's name comes from the folder's path as it was typed.** Two spellings of one folder are two items. An import clears every spelling, or an old item hides the new login.
- **A file and an item can both exist.** Of two kinds, the login that can be renewed wins over a setup token, whose expiry is a year ahead. Of one kind, the later expiry wins. An old file once hid three new sign-ins in a row (2026-08-28). A file that is there and cannot be read ends the search, because the item beside it may hold a spent token.

A turn does not wait for the Keychain while the last answer is under a minute old and its token is good. In five hours of 2026-09-28 the reads for turns and sweeps failed 313 times on one laptop, and three warm turns were served without their cache.

## A sign-in is checked where it must land

`sr` runs Claude Code's own browser login and then reads the account's own store. The sign-in counts only if a new access token is there. What `claude auth status` says proves nothing. A wrapper around `claude` made it answer "logged in" for any account, while the login went to another store.

- `CLAUDE_SECURESTORAGE_CONFIG_DIR` names Claude Code's store before `CLAUDE_CONFIG_DIR` does. It is taken out of the environment and the settings of every Claude that `sr` starts, and set to the account's own folder.
- A sign-in that landed elsewhere is an error that says so. A new account is rolled back. An account that existed keeps what it had.
- When the store does not answer, nothing is rolled back, because the login may be in it.
- A repeated sign-in reads the old login before the browser opens. Otherwise the old token could pass for a new one.
- `claude auth logout` is refused in the folder of a pool account. It would sign the pool's account out.

## Moving a login to another machine

A move sends the login, checks that the server can use it, and then deletes the copy here. Every failure keeps the copy here. The check asks whether the server can use the account, not whether it lists it: on 2026-08-28 a server listed two accounts that it could not use, and a check of the list would have deleted the last good copies. A copy too many is a nuisance, and a copy too few is a lost account.

### A move that is cut short

Before the login leaves, the account here is marked as moving to that server. A marked account is neither served nor renewed here, so only the server can use its refresh token. The mark survives a crash, and running the move again finishes it:

| The server says | What the second run does |
|---|---|
| It has the account and can use it | Deletes the copy here. Sends nothing. |
| It has no account of that name | Sends the login, checks it and deletes the copy here. |
| It has the account and cannot vouch for it | Sends nothing. Both copies stay, and the one here stays marked. |
| Nothing | Changes nothing. |

- A login is never sent a second time over one that the server may have renewed.
- A marked account moves only to the server that it is marked for.
- `--cancel` takes the mark off after the server says that it has no such account. `--cancel --force` is for a server that is gone for good.
- The locks of [Claude Code](#claude-code-renews-the-same-login) are held through the upload and through the removal. Stop a Claude Code that runs on the account first all the same, because it does not know the mark.
- A new sign-in takes the mark off. If it arrives during a move, it stays, and the server's copy goes.
- A build that does not know the mark serves a marked account. Finish or cancel every move before you go back to one.

### Which server

"I should be able to push to a target remote!" (the owner, 2026-11-26). `sr claude push` and `sr claude move` go to the server that is named, else to the chosen default, else to the only server there is. With several servers and no default they send nothing and print the command for each. They never advise `sr server use`, because that rewrites the files through which every agent on the machine signs in.

"When I have an existing token name that's on a remote, doing claude addr without params should automatically put it onto that remote." (the owner, 2026-11-27). So a browser login under a name that exactly one server holds moves there, even if the server's copy is dead. That is the usual reason to sign in again. When two servers hold the name, nothing is sent and both moves are printed. A server that does not answer is named and holds up nothing. The names are compared exactly, and a different account under the same name replaces the server's copy.

A setup token that is added goes to the chosen default server and to no other. An add is not a request to send a login somewhere, and a push is.

### Never over an open line

A Claude login never goes over plain http to an address that is not pinned to one Tailscale machine. It goes over the pinned public address or not at all, and there is no way back to the open line when that fails.

Codex does the same where the server has a public address, and nothing else changes (the owner, 2026-10-07). Where it has none, a Codex login still goes over the plain address, and an API key goes there first in any case. To close that gap, pin the machine or give it a public address.

## Naming an account

**The account is a plain word after the command.** `sr codex add <email>` pins who must sign in, and `--email` is the same pin (the owner, 2026-12-19, after four tries to add one account). The pin is exact. A login as anybody else is refused before anything is stored or sent.

**A new name one letter from an existing one is asked about first** (the owner, 2026-12-19: "if you're one character off & making a new account it'll warn you"). A name with one letter missing had made a second account of the same login, and two daemons served it. The question comes before the browser opens. It looks at this machine and at every server that answers within five seconds. A name that differs from a server's only in its capitals is asked about too. Without a terminal the add is refused, and `--new` says that the name is meant. `--new` is refused for a browser login under a name that a server holds, because the login would replace the server's. Names that differ only in their digits, such as `box2` and `box12`, are not asked about.

The question compares names. The same Claude account under a quite different name is not noticed.

**An account is shown by its login email**, never by the key it is stored under. Two workspaces with one email carry the workspace's ID behind it.

## Removing an account

- **A removal takes the whole name.** A part of a name removes nothing and gets "did you mean". By a part, removing the Claude account `work` can delete a Codex account whose email contains `work`.
- **A removal says which provider it means**, to a server too. A server that is too old to understand that is refused, and nothing is sent in the old form.
- An old client that names no provider still gets the search by part of a name.
- **A blank name is an error.** An unset shell variable gives one, and it must not mean the default server or the only account there is.
- A Keychain that does not answer has not deleted anything, and the removal says so.

## Your own logins stay yours

**The pool's Codex logins are its own.** Each comes from a separate sign-in, and `~/.codex` is yours (the owner, 2026-09-24). The daemon never writes there. It refuses a record that holds the same login as `~/.codex`, one that came from there, and one from before separate sign-ins. `sr status` names each refused account, the reason, and the `sr codex add <email>` that repairs it. An API key is never refused, because nothing renews it.

An export to `~/.codex` with `sr switch` takes the account out of the pool, and the command says so. It can also overwrite the pool's login of a second account with an older chain from `~/.codex`, and that login is then lost. So never use it on an account that the pool should keep. A key of another provider is never exported as an OpenAI key.

**Nothing of yours is read just because it is there.** An empty pool does not import `~/.codex`. A Google login is not read, copied, renewed or used at all: Google's terms for Antigravity forbid its use in other software. "Don't get me banned of course" (the owner, 2026-12-21). Starting the vendor's own unchanged program is allowed, and `sr naked agy` does that. Before a login of another vendor is supported, read that vendor's terms.

## Commands that touch accounts

- **The provider comes first:** `sr claude <verb>`, `sr codex <verb>`, and `sr add <provider>` too (the owner, 2026-09-24, final). Which pool is meant comes from the settings and never from a word in the middle.
- **A word that reads as an account command never becomes a prompt.** Codex would take "list" for a task. A command that means nothing for that provider, or that is gone, gets one line and starts nothing. `sr codex -- <word>` sends the word as a prompt. `sr codex login` and `logout` stay the real program's, on your own login.
- **A command that names both providers is refused.** If the later word wins, `sr codex remove claude work` removes a Claude account.
- **A typing mistake gets one suggestion and runs nothing.** Where two commands are equally near, nothing is suggested.
- **Tab completes commands and account names**, "just a little convenient not a huge thing" (the owner, 2026-12-19): no new dependency, no file of its own, no setting. It offers only what the program accepts. It asks the daemon on this machine for 300 ms at most, reads no login, prints no error and starts nothing.
- **A command says what it did to the pool.** An add names the account, the plan and the pool. It does not claim that an account serves unless it knows.
- A machine without `remote.key` hears of no server in any of these lines.
- The daemon's refusal is the answer that counts. What `sr` shows about an account comes from the same check.

## A Mac shell whose login session has ended

A terminal program with a daemon of its own, and tmux and screen, outlive a logout. Their shells then have no Keychain, no certificate check for Go programs and no launchd, while the Subrouter daemon is fine (measured 2026-09-30). In such a shell `security` answers "no such item", and a deploy reported success while the old build kept serving.

- `sr` tells such a shell by one test: the system does not know the user's own ID. It then allows what only prints or asks the daemon, and refuses everything else before it touches anything. A new command is refused until somebody allows it. The other way round, a move could stop half way with the login in two places.
- The cure is a new window of an ordinary terminal program, not a new tab. The message says so. It never names the process to kill, because that would close every terminal.
- Do not work around it by reading the user's name or the certificates from elsewhere. That hides the sign and does not bring the Keychain back.
- Every launchd command first asks whether this is the desktop session (`launchctl managername` answers `Aqua`). From ssh a daemon can be stopped and not started again. A restart is done when a new process answers, and not before.

## A token for another machine

`sr peer` keeps the token for another machine in a file that only you can read. The token comes from a file or from standard input, never from the command line, and no command prints it. What is written is first checked in the way the daemon will check it, and a file that does not load is left as it is.

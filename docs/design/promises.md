# What subrouter promises

Each promise holds in any situation that a test makes up. The inside of the program may change, and these may not.

`go test ./internal/edge` runs the whole program against made-up providers, and a turn that breaks a promise fails it with the anchor of the heading here. A scenario is a fixed story, and a world is made up from a number. [internal/edge/README.md](../../internal/edge/README.md) says how to read them and how to add one. What today's program still breaks is listed in `internal/edge/testdata/known-breaks`, each with the step of the rebuild that ends it.

The promises hold across an update too, forth and back, and while the machines run different versions. `EDGE_OLD=<commit>,<commit>` puts one or two older versions beside this one, for the stories in `internal/edge/updates_test.go` and for worlds with `-old`, in which each replaced machine changes its version. A file that one version writes and the other misreads shows only there.

The net is still wide-meshed, so a quiet run does not show that a change is safe. On 2026-12-22 it noticed 27 of 40 planted faults that its author had read before, and only 4 of 24 that he had not. Later that day new sets that he had not read gave 11 of 14 for the turns that go through a box, and 9 of 14 and then 13 of 16 for logins. The other areas have not been measured again. A number holds only for the code that it was measured on: of 16 faults in the front for the boxes, the same net saw 4, and with the front's own tests 11.

### Warm chat stays

A chat answered within the hour keeps its account through a restart, a deploy, a closed lid, a network drop, a silent Keychain, a limit for which a reset is claimed, and up to two minutes of waiting for the turns of other chats, as long as the account can serve it, its owner's share is not reached and the chat stays on its main model. A chat that goes back to a model within an hour finds the account that served it on that model.

Held by `place-and-stay`, `an-account-is-full-again-after-seconds`, `a-failing-provider-is-asked-again`, `a-restart-keeps-the-chats`, `a-deploy-under-a-turn`, `a-chat-is-placed-during-a-deploy`, `a-closed-lid`, `the-lid-closes-on-a-box`, `esc-on-a-box`, `a-keychain-that-says-nothing`, `no-reading-after-a-claim`, `a-chat-that-only-the-box-can-serve`, `codex-is-throttled-for-a-moment`, `codex-is-throttled-for-a-moment-on-its-socket`, `a-box-lends-a-turn-while-its-account-rests`, `a-new-chat-is-put-off`, `a-chat-changes-its-main-model`, `a-chat-asks-another-model-in-between`, `a-chats-account-has-room-again-while-the-laptop-is-quiet`, `many-subagents-begin-at-once`, `both-boxes-start-anew-under-a-chat` and every world. In the worlds `reboots` a chat has long moved to another account when two or three machines start anew together, and what each of them wrote down last is older than what the others know.

### Own outage moves nothing

An outage of your own machine moves no chat: a closed lid, a restart with no network yet, or a gateway that refuses new connections.

Held by `a-closed-lid`, `an-outage-of-an-hour`, `the-lid-closes-on-a-box`, `the-laptop-is-offline-for-a-while`, `a-gateway-refuses-new-connections`, `no-provider-for-a-rented-machine`, `a-box-cannot-renew-for-a-moment` and the worlds `restarts`, `a-box` and `rented`.

### Served while anyone can

A turn is served while any account on any reachable box can serve it, except the turn of a warm chat that waits for its silent box. An account whose organization the provider has barred counts as one that can only once its owner has signed in again or pinned a turn to it: `a-login-is-barred-and-can-be-renewed`.

Held by every turn of every scenario and world, by `a-box-has-room-again-while-the-laptop-is-quiet`, `a-box-takes-turns-and-shows-no-page`, by the stories `new-chats-begin-...` for a line that is slow or gone for a moment, by `both-boxes-are-away-for-an-evening` for a machine that is alone with its accounts, by `an-account-puts-a-chat-off-without-a-word-of-when` for a chat that waits for its account for a minute, by `TestAPlainRefusalIsTakenToTheOtherBox`, `codex-at-its-limit-while-the-other-account-runs-low` for an account that refuses with a 403, and for a claude that somebody starts without Subrouter by `where-a-bare-claude-starts`. For the providers that take a key, on this machine or on a box, by `what-each-answer-does-to-a-turn-by-key` and `a-key-that-lies-on-the-box`, and for Codex with nothing but Azure left by `azure-goes-on-when-no-codex-account-can`.

### Outage waited out

A turn waits out an outage of up to 8 minutes, and a pause of up to a minute: the turn of a warm chat waits for its own account, and any other for the first that has rested, if none has room. Then the client gets a status that it tries again: never a 401 of a provider or of another machine, and never a wait of over 60 seconds.

Held by `an-outage-of-five-minutes`, `packets-vanish-for-five-minutes`, `an-outage-of-an-hour`, `the-provider-is-gone-for-the-laptop-alone`, `forty-chats-begin-while-only-the-box-has-a-way-out`, `more-chats-wait-than-a-daemon-keeps`, `ten-long-chats-and-one-account-that-pauses`, `who-waits-for-a-pause-and-who-does-not`, `a-hundred-chats-and-one-account`, `no-login-is-left`, `no-account-of-a-box-is-left-to-try` and the worlds with faults.

### Answer whole

An answer arrives whole or visibly broken, and only the client sends a turn again that a box may be running. What a provider says of a request itself, such as a 400, reaches the client as it is. Nobody is asked any more for a turn whose client has left.

Held by `a-turn-arrives-long-after-it-was-sent`, `a-box-is-updated-while-it-thinks`, `nobody-can-ask-the-box-while-it-thinks`, `a-box-sleeps-while-it-has-a-turn`, the worlds `late-answers`, `a-failing-provider-is-asked-again`, `a-provider-hangs-up`, `a-long-answer-from-a-box`, `an-answer-breaks-on-its-way-from-a-box`, `a-box-drops-out-under-a-turn`, `a-lent-turn-breaks-off`, `codex-meets-its-limit-in-mid-answer`, `an-agent-leaves-in-the-middle`, `a-codex-agent-leaves-in-the-middle`, `a-codex-socket-lasts-an-hour` and every turn of the worlds, and for Azure, Bedrock and the paid Fable key by `TestAPaidAnswerThatBreaksOffLooksBroken`. What becomes of a turn after each answer that a provider can give is on the tapes of `what-each-answer-does-to-a-claude-turn` and `what-each-answer-does-to-a-codex-turn`.

### Refresh token once

A refresh token is presented once, by one machine, by Subrouter or by Claude Code but not both, and its successor is kept whoever leaves.

Held by `a-login-is-renewed-once`, `a-login-is-kept-though-its-asker-left`, `a-renewal-that-takes-forty-seconds`, `claude-code-renews-first`, `claude-code-keeps-a-login-in-a-locked-keychain`, `only-an-account-on-hold-has-room`, `a-codex-token-ends-early` and the worlds `logins`, `kimi-and-grok-stay-signed-in`, where each login runs out within the hour.

### Login survives commands

A command that fails or is cut short never costs a login that worked.

Held by `a-sign-in-for-a-box-is-cut-short`, which breaks the way to the box at each packet of a sign-in in turn, by `tailscale-fails-in-a-sign-in`, by `a-move-meets-a-better-login`, `a-command-for-a-box-that-cannot-be-found`, `he-types-a-part-of-a-name` `an-old-name-goes-to-a-new-account` and `a-new-login-waits-for-a-slow-renewal`, and by the worlds `sign-ins`.

### Own login untouched

Subrouter never writes, renews or spends the login that you use yourself, and a session on the pool never changes to it.

Held by `your-own-codex-login`, `two-logins-of-one-codex-account` and `a-login-of-the-pool-is-copied-by-hand`, for the login of Codex, and by `your-own-claude-login`, also while the pool has no room.

The login of Google's own program is not even read. The daemon starts nothing of Google's and asks nobody there: `TestThePageWaitsForNobodyAtGoogle`. What is left of its limits stands among the accounts, and no turn goes there: `the-login-of-googles-program-takes-no-turn`. Another Google account is signed in by that program, in a folder of its own, and leaves that login alone: `a-second-google-account-is-added`, and `an-agy-that-mixes-its-accounts` for a version that can't keep them apart. Chats, runs and pictures of `sr` begin on the account that loses most and go on where they began: `google-accounts-take-turns`. When Google closes an account, no other beside that login is used until the person says so: `google-closes-an-account`.

### Logins stay here

No login leaves a machine until you name the place it goes to.

Held by a look for refresh tokens, setup tokens and Claude's access tokens in every file of every machine, after each world and each story that plays in virtual time (those that play in real time alone have one machine each), by `logins-stay-where-somebody-put-them`, whose tape says where each login lies, and by `a-machine-that-ssh-reaches-uses-the-pool`.

### Fable last

Fable becomes Opus only when every reachable box has said that it has no Fable left. A chat that became Opus stays on its account, and goes back to Fable once an account has some. A fork gets Opus where its session is.

Held by `fable-is-opus-only-at-the-end`, `no-fable-is-left-and-a-box-has-the-most-to-lose`, `the-only-fable-is-at-its-number-of-chats`, `the-box-with-the-only-fable-is-silent-for-a-while`, `a-fork-sends-fable-while-its-account-awaits-its-reset`, `a-fork-whose-account-has-no-fable-left` and the worlds.

A Claude model that came out today works by its family. So does a family that nobody knows, once Anthropic's usage page shows its limit: `a-family-that-nobody-knows-has-a-limit-of-its-own`.

### Nothing internal leaks

Nothing that only Subrouter reads goes to a provider: no `X-Subrouter-*` name, `X-Pool-Hop`, `X-Model` or `X-User-Email`, on any exit, sockets included.

Held by every request that a scenario or a world sends to a provider. Each turn carries an invented name too.

### Pooled like plain

A Claude Code session on the pool sends what a plain one on the same plan sends.

Held by `a-plain-claude-code-and-one-on-the-pool` for the headers, and by [Bytes as sent](#bytes-as-sent) for the body. A box's refusal of the laptop never reaches an agent as its own: `a-box-forgets-the-tokens-for-a-moment`. Not tested yet: what a plain one says of its account in the body, and the pool can't.

### Silent box

A chat waits for a box that answers nothing until its prompt cache there is gone: an hour after its last answer, or five minutes for a chat that asks for the short cache. Then it goes on elsewhere for good, at another box first, and at this machine only when every other box has been silent for a quarter of an hour or has no room. What this machine's own lid or network does moves no chat earlier. A chat with which somebody goes on on another machine meanwhile starts anew there, if neither that machine nor a box that answers has had it before: nobody can know then that it is warm.

Held by `a-chat-waits-for-its-box-while-its-cache-lives`, `a-lid-is-no-silence-of-a-box`, `an-update-while-a-chat-waits-for-its-box`, `a-chat-goes-on-elsewhere-while-its-box-is-silent`, `a-box-is-gone-for-a-rented-machine`, `one-of-two-boxes-dies`, `a-box-that-takes-and-never-answers`, `the-laptops-network-refuses-for-twenty-minutes`, `nobody-has-room-and-a-box-is-gone`, `every-connection-to-the-box-is-dead`, `thirty-chats-of-a-box-that-is-gone`, `two-turns-of-a-chat-while-it-gets-a-new-place`, `a-chat-gives-up-on-its-box-and-comes-back` and the worlds `a-box`, `two-boxes` and `rented`. Most sessions run behind a plain tunnel to one box, where nothing of ours holds a turn: the worlds `tunnels`.

### Reset once, never lapses

A saved reset is claimed at most once. Where claims are on, it is claimed in its last hour at the latest, if it still adds something, and its chats stay. One that is good for some days after the free refill is used on the side of it where less is lost, and the account is burned down for that in time. A usage page that takes long, up to 30 seconds, changes none of this.

Held by `a-reset-is-claimed-at-the-wall`, `the-answer-to-a-claim-is-lost`, `a-restart-right-after-a-claim`, `one-credit-ends-as-another-comes`, `no-reading-after-a-claim`, `twelve-resets-end-while-nobody-can-read-them-and-an-answer-is-lost`, `an-account-that-is-never-idle-holds-a-reset`, `a-reset-that-needs-a-limit-in-its-last-hour`, `empty-accounts-hold-resets-and-nobody-looks`, `two-boxes-and-one-need`, `a-chat-from-elsewhere-meets-the-limit-of-an-account-with-a-reset`, `the-record-of-a-claim-is-torn`, `a-week-refills-before-its-reset-ends`, `a-reading-says-that-the-week-is-spent-before-a-chat-does`, `two-accounts-meet-their-limits-one-after-the-other`, `an-account-meets-its-limit-just-after-an-update` and the worlds `saved-resets` and `shared-resets`. `when-a-saved-reset-is-used` and the tables `what-uses-up-a-saved-reset`, `the-last-hour-of-a-saved-reset` and `the-last-hour-and-one-thing-more` hold the owner's rules for when a reset is used, and `what-a-claim-is-answered` what follows each answer to a claim. None is used for nobody: `a-refusal-that-passes-uses-up-no-reset`, `a-turn-that-a-box-puts-off-uses-up-no-reset`, `chats-of-long-ago-are-no-work-on-an-account` and, for a share that its owner keeps, `a-reset-on-an-account-whose-owner-keeps-a-share`. When a provider fails or refuses in the last hour: `anthropic-fails-in-the-last-hour-of-a-reset`, `openai-refuses-in-the-last-hour-of-a-credit`, `a-provider-fails-for-most-of-the-last-hour-of-a-reset` and `a-claim-without-an-answer-holds-back-no-other-reset`. When a provider is slow: `the-usage-pages-get-slow-in-the-evening` and `a-short-pool-is-empty-and-its-usage-pages-take-six-seconds`. By hand: `he-uses-a-saved-reset-himself`, `he-uses-the-resets-of-all-codex-accounts`, `he-uses-a-reset-of-a-box-from-his-laptop`, `he-sends-a-claim-again-whose-answer-was-lost`, `he-and-the-daemon-use-a-reset-at-once`, `he-asks-for-a-reset-after-a-refusal`, `he-asks-again-when-the-account-was-not-as-he-saw-it`, `he-asks-again-after-the-daemons-own-claim-came-first`, `he-uses-a-reset-while-only-the-answers-tell-his-limits`, `another-reset-comes-first-after-a-claim-that-failed` and, for a machine that goes back, `what-the-older-version-makes-of-a-claim-by-hand`. What five minutes of refused readings do today is on the tape of `readings-are-refused-for-five-minutes`: new chats leave the account that holds the reset.

### Nothing spent unasked

Subrouter spends a saved reset only for somebody who asked for that. It asks nothing of an account whose organization is barred. A page about an account's limits or resets is asked for once at a time, however many wait for it, and one that never comes no more often than one that comes at once. A daemon that starts again asks no more often than one that goes on: it knows when each account was asked last and what that said, and so do the two workers of an update of each other. With somebody's accounts only Claude Code and Codex call a provider, but for what stands on the tape of `what-the-daemon-asks-by-itself`: the daemon never sends one anything else by itself, nor more often, nor in another name.

By itself the daemon reads the usage page and the saved resets of each account, or what a provider says of a key, and renews each login; where you have switched it on, it also claims a saved reset (`claim_resets`), starts a Codex week with a tiny turn (`start_codex_weeks`) or asks AWS for a higher Bedrock quota (`--bedrock-autobump`). It also asks a model a question of one token about a Claude account: every 15 minutes at most while the account waits for a limit, and with each reading, so every two to ten minutes, where the usage page fails, names no limit for Fable or may not be read, as with a setup token. At Anthropic its readings, its claims and that question carry Claude Code's User-Agent, and at OpenAI its lists and claims of resets carry Codex's and a week that it starts says `codex_exec`; a renewal carries the ID of the program that the login was made for, and every other reading names no program.

Held by `no-reset-is-used-unasked`, for a machine whose setting says no, or says nothing. The look at each request to Anthropic holds the second, in every story and world, and the look at each request for a page the third, except that a new worker doesn't know what the last one still waits for. `a-usage-page-takes-long-or-never-comes` has a page that never comes, and `five-restarts-ask-nothing-anew` has the starts. The last is held by `what-the-daemon-asks-by-itself`, and by `ops/askcheck` for what the lab does not play: each place in the source that makes a request stands there with its reason.

### Paid last

No turn costs money while a plan or a credit of any machine that can be reached could serve it, and none beside a plan until somebody has said on the machine with the key that it may: `sr config set pay_when_plans_are_spent on`. Where no machine has a plan of a provider, its key serves without a word, and `off` ends that. The extra usage of a Claude plan always needs its own word, `extra_usage` in place of `on`. A Codex account's own credits come after every plan and before anything that costs money, and are never switched off. A turn that names a key, or that is for a provider whose only way is a key, has said so itself. A refusal that passes within a minute costs nothing either, nor does a turn that could not leave this machine: both wait.

Held by every turn of every story and world: the made-up providers book what a key costs, and which turns took credits. By `nothing-costs-money-until-somebody-says-so`, `a-key-alone-serves`, `azure-goes-on-when-no-codex-account-can`, `fable-costs-money-only-when-no-box-has-any`, `codex-goes-on-with-its-credits`, `codex-goes-on-with-its-credits-on-its-socket` and `claude-goes-on-with-its-extra-usage`, by the worlds `codex` and `hearsay`, in which plans run dry and some accounts have credits or extra usage, and by `TestWhoAsksTheBoxesChoosesAsOneThatKnowsAll` for the order across machines. What OpenAI answers an account on credits is assumed: the assumptions stand at `CreditsInfo.Left` in `internal/accounts/codex_usage.go`, and the daemon logs the first answers of that kind.

### Begins where it was named

A chat of `sr claude <name>`, and each of its subagents, begins on that account wherever it lives, for as long as it takes chats, and stays there while it does. Once the account has run out they go on like any chat, and do not come back for having been named. Nothing is refused or waits because the account is full, and whoever starts such a chat is told why it begins elsewhere.

Held by the stories `a-name-is-where-chats-begin`, `a-name-that-takes-no-chats` and `a-name-on-a-box`, whose tapes say who answers and what is told, and by every first turn of a chat whose launch names an account with room. Unlike a [pin](#pin-served-or-refused), it is a wish.

### Haiku on spent week

Haiku goes on where the week is spent for the big models.

Held by `haiku-goes-on` and `haiku-when-every-week-is-spent`, and for an account whose five hours are used up by `haiku-is-refused-once-by-a-full-account`.

### Week spent to the end

An account is used to the last percent of its week, and one that would lose a week is used first, however far off its roll is. Accounts whose weeks end in the same half of their last day share the new chats by what each has left, so fewer chats have to move when one is spent. A Codex Pro is spent in step with the Plus accounts beside it, and chats go to it before their five-hour limits are met, as long as their weeks can spare a window. One that somebody has put first goes before all others, for as long as he said. One whose owner has it go last gets a new chat only when no other has room or no box answers, and the chats that run there stay.

Held by every turn of every scenario and world that begins a chat or moves one: it never passes over an account that nobody has used for an hour, whose week is lost sooner and of which more is left. By `a-chat-leaves-its-account-on-a-box-that-has-another` and `a-chat-leaves-a-box-that-knows-another-one`, for a chat whose account is used up. By `accounts-that-end-together-share-the-chats`. By `a-codex-pro-is-used-beside-plus-accounts`. By `an-account-that-goes-last`, also on a full line, and by some of the worlds `two-boxes`, `tunnels` and `late-answers`. By `nobody-may-look-at-the-limits-for-an-hour`, for a box whose limits only its answers tell. By `a-page-refuses-and-chats-go-on-to-its-account`, `a-small-question-misjudges-an-account`, for an account of a box whose usage page refuses. By `somebody-puts-an-account-first` and the worlds `crowds`: many chats begin at once, on accounts of plans of every size, of which some are kept in part, while five hours are nearly used up and refill soon, while a usage page is silent, and while somebody has put an account first. There the account that is lost first has to get them for as long as it surely has room, chats on it or not.

### Pin served or refused

A pin gets its account wherever it lives, or a refusal that names it and that the client does not send again. While a box that may have it is out of reach, the turn waits.

Held by `a-pin`, by `a-pin-on-a-box` for an account that lives there, by `a-pin-follows-its-account` for one that moves, and by `a-pin-on-an-account-that-cannot-serve` for what is said then. `a-pinned-chat-whose-box-is-gone` has the box out of reach. The name of an account counts only from a machine with a daemon of its own: from a client's token a box drops it (PATCHES §43).

### Pinned only untouched

An account that you keep for pinned sessions serves those and nothing else.

Held by `an-account-for-pins`, also for the profile that a bare claude starts on.

### Burst fits

A burst puts no more chats on an account than it takes while another account has room.

Held by `forty-chats-at-once`, `twenty-chats-while-a-login-is-renewed`, `chats-that-come-together`, `thirty-chats-of-a-box-that-is-gone`, `a-big-plan-takes-more-chats` and the worlds `crowds` for plans of other sizes and, for chats that leave a spent account together, `the-chats-of-a-spent-account-go-on-where-there-is-room`.

### Holdout kept

What you keep back on an account stays back, from chats that run there too, until the last 24 hours of its week.

Held by `a-share-that-is-kept` and `a-share-is-kept-and-fable-runs-low`: the share is one of the week, whatever is left of its Fable. It is one of that account's own week, whatever its plan, and what is not kept goes to everybody: the worlds `crowds`.

### No token, no service

Beyond this machine nothing answers without a token but health and readiness. On this machine a program needs none, and a web page needs one for a turn. A client's token opens turns, and tells it neither which accounts there are nor which one served it.

Held by `who-may-call`, for the programs of this machine, by `who-may-call-a-box`, for a stranger at a box's public address and at its private port, by `TestAWebPageNeedsATokenForATurn`, and by `a-machine-that-ssh-reaches-uses-the-pool`, for one that was attached and detached again.

The owner decides about a gap: a daemon with neither an admin token nor an import token takes any caller of its private address as its administrator (his ruling of 2026-09-24), and the one shared proxy token also reads addresses and spend.

### Refusal names all

A refusal names every account, the reason, and a time still to come. It says that the provider refused a login only when the provider did, and else what is wrong on the machine that holds it, and what helps.

Held by every refusal with a time in it, and by `both-windows-are-spent`: an account must be free at that time. An account that no time brings back is named with what does, for as long as that is so: `a-login-ends-while-its-account-is-spent`, `only-an-account-on-hold-has-room`, `your-own-codex-login`, `a-login-of-the-pool-is-copied-by-hand`. `a-refusal-names-every-account` has six accounts, each shut for another reason: today the refusal names one of them.

### Shown as told

What a daemon says of an account is what its provider said last, by the usage page or with an answer: each limit, when it rolls, and each saved reset with its end. It says so at the second look at the latest, and what it heard earlier never replaces what it heard later. It also says which account answered each chat last, and whether an account takes a new chat, as its books have it.

Held by `what-the-page-says`, `what-the-daemon-says-of-its-chats`, `what-each-account-has-used`, `the-pool-list-names-who-comes-next`, `another-login-under-the-same-name`, `accounts-that-openai-counts-otherwise`, `a-week-that-waits-for-its-first-turn`, `what-lies-on-another-day-than-the-week`, `a-login-is-barred-and-can-be-renewed`, `what-a-daemon-knows-when-it-starts`, `what-was-spent-is-known-after-a-restart`, `a-new-login-while-the-usage-page-holds-off-the-old-one`, `a-seat-that-costs-money-and-nobody-can-read-it`, `haiku-meets-the-five-hours-on-a-spent-week`, and by each story and world in which somebody reads the page every minute, `saved-resets`, `shared-resets` and `hearsay` among them. The list of the pool, which `sr status --why`, `sr plot` and `sr claude first` read, by the worlds `crowds`: whether an account takes chats, how many are on it, who has put it first, and what it spends in an hour. What a refusal is worth until the limit rolls, over a restart, an update and on a box, is on the tapes of `what-a-refusal-teaches` and `what-a-refusal-on-a-box-teaches`, and what is left when a file of the daemon is torn on that of `what-the-daemon-wrote-down-is-torn`. What a status line, a launcher and the scripts of a deploy read is on that of `what-other-programs-read`.

### Update without a gap

An update, a changed setting or a refused build cuts no answer and closes no address. A new build that does not serve its clients, or that loses an account, makes way for the build before by itself. What a provider, a box or a person does takes no good build back. Whatever becomes of either, a machine that has a build that starts has a daemon.

Held by `a-supervisor-exchanges-its-worker-under-turns` and `a-release-comes-by-itself`, for the program as it is installed, and by `a-deploy-under-a-turn`, `an-update-while-a-long-chat-goes-out`, `a-chat-moves-while-the-daemon-is-replaced` and `a-rented-machine-is-updated-while-a-turn-waits`, without the supervisor. When a box moves to another computer, each chat finds its account again: `a-box-moves-and-its-first-readings-are-refused`, `a-box-moves-within-seven-minutes` and `a-box-moves-and-lacks-its-tokens-for-ten-seconds`. When the system of a box restarts its daemon, the answer under way ends whole and the others wait, but for Codex behind a tunnel, which gives up before that: `the-system-restarts-the-daemon-of-a-box`. Whoever comes from upstream's program, or from the last release, keeps their settings, tokens, addresses and the account of each chat, and can go back: `somebody-comes-from-upstream-by-hand`, `somebody-comes-from-upstream-with-systemd`, `somebody-comes-from-upstream-with-launchd` and `somebody-comes-from-upstream-with-its-supervisor`, which begin with upstream's real program (`EDGE_UPSTREAM=<commit>`), and `somebody-comes-from-the-last-release-on-a-mac`, which begins with that of the release (`EDGE_RELEASE=<commit>`). The supervisor and the build that makes way have `TestUpdate` and `TestABuildThatFailsItsClientsIsTakenBack` in `cmd/subrouter/update_test.go`, and the rule by which it is judged has `TestWhatABuildIsJudgedBy` in `internal/proxy/trial_test.go` and, at the end of every story and world, the check that no daemon counts what others did as its own failure.

### Bytes as sent

The provider gets a turn as its agent wrote it, to the last byte, whatever became of it on the way: packed, sent in pieces, sent again. Where subrouter puts Opus in the place of Fable, every other field is as it was sent. It is told how long the turn is. A turn that comes through a box has the same headers, in the same order and letters, as one that its agent's own machine serves.

Held by every story and world in which an agent has its answer by HTTP. A chat whose whole history goes again after a pause: `a-long-chat-pauses`, `the-line-breaks-in-a-long-send`, `an-update-while-a-long-chat-comes`. The headers: `what-a-provider-sees-behind-a-box`, and each world in which a chat is served at home and on a box.

### One real turn first

No client is pointed at a new daemon before a real turn has gone through it.

Held by `a-new-daemon-serves-before-anybody-is-pointed-at-it`: `ops/bin/subrouter-quickstart` against a daemon without an account, with a login that has ended, and with one that serves. Its other steps have tests of their own in `ops/deploy/tests`.

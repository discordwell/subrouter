# Google's models, and what Google allows

Google's login serves in Google's own program alone. So Subrouter starts that program, the Antigravity CLI (`agy`), as it is, and never has the login. A Gemini API key is another thing, and goes into the pool like any other key.

## What one may do

Read on 2027-01-01. The binding text is the terms. The documents explain them, and what somebody from Google says in its forum binds nobody.

| May one | Says who | So here |
|---|---|---|
| start `agy` without a window | [Antigravity's terms](https://antigravity.google/terms), 6: "using the Antigravity CLI in headless mode [...] is permitted". The [FAQ](https://antigravity.google/docs/faq/) says the same of `agy -p` | `sr agent gemini` |
| have another agent start it | The terms, 6: "calling it as a tool or subagent from another harness [...] is permitted" | Claude and Codex may run `sr agent gemini` |
| use its login in another program | No. The terms, 6 (a): not "using entitlements or credentials (such as OAuth tokens) provided by the Antigravity service directly within third-party software, tools, or services outside the official Antigravity runtime" | Subrouter reads no token, no Keychain and no file of the login, and no turn of `agy` goes through the daemon |
| make a model of it for another agent's loop | No. The terms, 6 (b): not "repurposing the Antigravity harness to act as a raw model proxy for an external agent loop or inference backend" | There is no address at the daemon that leads to `agy`. A run gets a brief and gives back what the agent did |
| share it | No. The terms, 6 (c): not "sharing, pooling, or reselling individual entitlements across multiple users" | The login stays out of the pool, and no box or other person gets to it |
| have several accounts as one person, and change between them | **The terms are silent.** What Google's people say does not agree: see below | Left out |
| use a Google AI Ultra plan in other programs | Only in the seven that [Google lists](https://ai.google.dev/gemini-api/docs/google-ai-plan-in-other-apps), in a trial until 2027-01-09: "Using your subscription in unlisted apps, unofficial plugins, or proxies may result in permanent loss of access to this feature" | Subrouter is none of them, and does not try |
| buy more when a limit is used up | [Plans](https://antigravity.google/docs/plans/): yes, with AI credits, where somebody turned them on | `sr agent gemini` turns them off for its runs, since they cost money |
| use a Gemini API key in any program | [The API's terms](https://ai.google.dev/gemini-api/terms): yes, for people of 18 or more, "for professional or business purposes, not for consumer use" | `sr add-key --provider gemini` |

**What Google does with what it is sent.** With a login, the terms, 5: "Google employees and contractors may access, view, review and use Interactions", unless you turn that off in the settings of Antigravity. With an API key the same holds for what costs nothing. Google does not use what a paid key sends to improve its products. So send Gemini nothing that nobody else may read. `sr agent gemini` keeps the logins of the pool and `~/.ssh` out of its reach.

[Google One's terms](https://one.google.com/terms-of-service), under which the Ultra plan is sold, say nothing of programs or agents. They leave that to the terms of each service.

## The login in another program was tried, and Google refuses it

On 2027-01-01 somebody signed their own account, with a Google AI Ultra plan, in to a build of Subrouter that said its own name in each request. Google took the sign-in and gave a token. Then it was asked for the account's project, which every turn has to name (`v1internal:loadCodeAssist`), and answered:

> Client is not eligible for Gemini Code Assist for individuals. Client does not support Google TOS.

So Google goes by the program that asks. Only one that passes for Antigravity would get further, and Subrouter does not do that. There is nothing left to try here.

## Several accounts of one person

| Day | What somebody answered in [Google's forum](https://discuss.ai.google.dev/c/antigravity/64) |
|---|---|
| 2026-07-15 | Changing between two active, paid accounts "is not considered a violation" ([174378](https://discuss.ai.google.dev/t/174378)) |
| 2026-10-19 | It is permitted for two paid accounts, by hand and "without automated account-rotation scripts or third-party tools" ([190436](https://discuss.ai.google.dev/t/190436)) |
| 2026-11-16 | Several accounts at once on one machine are "not supported", and "automating account rotation/switching is not permitted" ([200536](https://discuss.ai.google.dev/t/200536)) |
| 2026-12-01 | The terms are written anew. They speak of "multiple users" and not of one person |
| 2026-12-09 | One "may not pool or cycle multiple accounts to bypass or expand Antigravity usage limits", even by hand ([209838](https://discuss.ai.google.dev/t/209838)). There it was about somebody else's account |
| 2026-12-09 | "automated account-switching launchers are not supported", and may set off the checks for abuse ([211347](https://discuss.ai.google.dev/t/211347)) |
| 2026-12-16 | There is "no published confirmation permitting that setup" ([212418](https://discuss.ai.google.dev/t/212418)). On 12-18 and 12-30 two more who ask get no ruling either ([215376](https://discuss.ai.google.dev/t/215376), [219600](https://discuss.ai.google.dev/t/219600)) |

A Subrouter that chooses in which home `agy` starts would be such a launcher. So it knows one login, the one that `agy` has. It will stay so until Google's terms say that one person may have several and choose between them.

## A risk that is left

Two people write that Google shut them out of Antigravity after a few runs of the unchanged `agy`, started by a script or by another agent, which the terms permit ([212134](https://discuss.ai.google.dev/t/212134), [216115](https://discuss.ai.google.dev/t/216115)). Nobody from Google said why. By the terms this touches Antigravity alone and not the Google account, and there is one form to appeal.

Before the terms of 2026-12-01 somebody of Google's wrote that an outside program may not hand tasks to Antigravity "as a backend worker" on a personal plan ([200536](https://discuss.ai.google.dev/t/200536)). The terms and the FAQ of today permit it, and they count.

So Subrouter does nothing of its own accord: no timer, no try after a limit, no second account. Each run is one that somebody asked for.

## How it is built

- **`sr agy`**, also `sr gemini`, is `agy` with your words.
- **What is left** comes from `agy usage --json`, and from nowhere else. The last answer lies in `agy-usage.json` in the state folder. The daemon shows that file on its page, and as the account `google:agy` of `/_subrouter/usage-status`, where `sr status` takes it from. It starts nothing.
- **`sr status` never waits for `agy`**, which needs more than two seconds. It shows the last answer, with its time. When nobody has asked for five minutes and a person looks, so at a terminal alone, it leaves a process behind that asks anew for the next look, for 20 seconds at most. So the first look ever shows nothing of Google, and the second one does. With `--json`, and where its words go into a pipe or a file, as those of a script or an agent do, it starts nothing. Bare `sr` shows the same page. `sr agent gemini` asks before a run and after it, and waits for that.
- Where `agy` leaves out how much is left, that is unknown and not zero.
- **A limit that is used up** refuses a run with exit code 75 and the time at which it is back. Nobody asks Google again before that. `agy` itself tries a refused turn again and says nothing of it, so the look before the run is what saves the wait.
- **Access** is held by `agy`'s own sandbox and rules, which a run is given with `--settings`:

  | | `read` | `write` | `full` |
  |---|---|---|---|
  | A command of its shell | sees the disk read-only, but for temporary folders, and no network | writes in the folder, its git folders and temporary ones, and has no network | as you |
  | Its tools for files | read | write in the folder | as you |
  | MCP servers and web pages | no | no | as you |

  Google's sandbox leaves `/tmp` open at every level. The run's own folder is closed to one that may only read, also where it lies in `/tmp`.
- **Rules of yours that are wider.** Those of `settings.json` do not count in a run. Those that you gave Antigravity for every session (`~/.gemini/config/config.json`) or for a project (`~/.gemini/config/projects`) are added to the run's, and nothing takes them back. With `unsandboxed(*)` among them, a run that may only read wrote where it liked. So `sr agent gemini` does not start below `full` while one of them allows commands, or, for `write`, files.
- **What `agy` would have to ask you** ends its turn without an answer. The result then says `failed` and names what was refused, and `sr agent resume` goes on. `agy` itself says `SUCCESS`, and gives as its `response` all that the model said on the way, such as "Waiting for step 3". So the list `denied_actions` decides and not the words. The same happens when a helper (a subagent) is refused.
- **The brief begins with what the run may not do.** `agy` tells its model of the sandbox, and also to ask for a way around it, which ends the turn. Claude Code and Codex tell theirs enough, so their briefs go as they are.
- **`sr image`** is one such run with a fixed brief and the smallest model, since `agy` has no way to its tool for pictures but through a model. Rules take every other tool from it, and what a rule denies ends no turn. The picture is the last one in the folder that `agy` has for the conversation (`~/.gemini/antigravity-cli/brain/<conversation>`), whatever the model says. `sr` copies it, and makes a `.png` of it where that is wanted.
- **A command or a helper that still runs** does not end a turn: `agy` waits for it, however long that takes, and then wakes the model. Only a server that the model declared as one (`IsDaemon`) ends with the turn.

All of this was measured with `agy` 1.6.7 on Linux, without a login: its documented settings for an API key and an address led it to a made-up Gemini. With a real login on a Mac, a run, its resume, its stop, `read` and `write` did the same on 2027-01-01. `TestARealAgyKeepsToItsAccess` does that again for any version:

```bash
SUBROUTER_TEST_AGY_BINARY="$(command -v agy)" go test ./internal/agentrun -run TestARealAgy -v
```

On a Mac the sandbox is another one (`sandbox-exec`), so run it there as well, from a checkout that lies in no temporary folder. Name the program itself and not a wrapper that looks for it on `PATH`.

# subrouter

Go service for routing AI coding-agent traffic across subscription accounts and API keys.

## This fork

This repository is a maintained fork of manaflow-ai/subrouter (see `README.md`). Its `main` is canonical: it holds everything one person needs to run their own subrouter, on a Mac and optionally on a Linux box of their own. Every change lands on `main` through a pull request, and its commit text says what changed and why. `ops/PATCHES.md` is the closed log of the changes before 2026-12-22, by § number: add no section to it. A rule that has to last goes into a design note under `docs/design/`, and a dated ruling of the owner also gets a row in `docs/design/rulings.tsv`.

Where things live:

| Path | What it holds |
|---|---|
| `cmd/`, `internal/` and the other Go packages | subrouter itself: upstream's code with the fork's patches. |
| `README.md`, `docs/` | The front page, at most 1,200 words, and the documents it links to. `docs/README.md` is the index. |
| `ops/GETTING-STARTED.md` | The tutorial: from a fresh Mac to a working pool, and adding a box. |
| `ops/OPERATING.md` | Day-to-day operation: status and meters, dangerous commands, deploys, peers, troubleshooting. |
| `ops/LAPTOP.md`, `ops/deploy/macos/` | The laptop's LaunchAgent and supervisor, and its deploy and rollback scripts. |
| `ops/deploy/lightsail/` | Make, bootstrap, measure, resize and deploy a box on AWS Lightsail. An agent that sets one up follows `GUIDE.md` there. |
| `ops/deploy/tests/` | The tests for the deploy scripts and the setup tools. |
| `ops/bin/` | Operator tools: `srq`, `claude-route`, `sr-local-ci`, `subrouter-quickstart`, `subrouter-remote-key` and the rest (`ops/README.md` lists them). |
| `ops/skills/` | Claude Code skills for agents that operate subrouter. |
| `ops/hooks/` | Privacy hooks. Install them with `git config core.hooksPath ops/hooks`. |
| `docs/design/` | What holds and why, in six notes, and `rulings.tsv`: where each ruling of the owner, each section of the log and each known issue lives. `cd ops && go test ./docscheck` fails when one has no place. |
| `ops/PATCHES.md`, `ops/KNOWN-ISSUES.md` | The closed log of the changes before 2026-12-22; known problems and misleading meters. |

The repository is public. Never commit a real account name or email, tailnet or public address, hostname, token, or a path under your own home. Use placeholders: `100.64.x.x` for tailnet addresses, `203.0.113.x` for public ones, `example.com`, and names like `box` and `laptop`. The hooks in `ops/hooks/` refuse a commit or push that adds a value they can find on your machine.

## Development

- Before handing off changes, run the tests in Docker: `make docker-test` for the Go suite, and `ops/bin/sr-local-ci --docker deploy` for the deploy-script tests in `ops/`. Never run `go test` in `ops/` on a Mac outside a sandbox: those tests drive the laptop's launchd scripts, and a stopped plain run once unloaded the developer's live service (`ops/PATCHES.md` §76). On a Mac, `ops/bin/sr-local-ci` runs them sandboxed, and their Go test refuses to run there without a sandbox.
- Keep credential handling read-only unless a command explicitly delegates to the upstream account manager, such as `cx`.
- Do not log access tokens, refresh tokens, API keys, request bodies, or complete Authorization headers.
- Prefer standard-library networking primitives unless a dependency removes meaningful complexity.

## Never run this project's own commands against your host

`sr setup`, `sr storage`, `sr server add|use`, `sr login`, `sr logout`, and
`subrouter serve` rewrite the files the machine's agents authenticate through:
`~/.claude/settings.json`, `~/.codex/config.toml`, and
`~/.config/subrouter/cloud.json`. Run any of them to "just check" a change and
the local proxy token can rotate underneath configs that are already written.

That failure is total, not partial. `ANTHROPIC_AUTH_TOKEN` overrides the
native claude.ai login, so a token the daemon rejects does not degrade a
session — it 401s **every** running Claude Code session on the machine
simultaneously, including the one you are working in, which means the command
that would undo it is trapped inside a session that can no longer run it. This
has happened three times.

Use the container instead. It never mounts the host home:

    make docker-test                          # whole suite
    ./deploy/docker/test.sh ./cmd/subrouter -run TestFoo

If you genuinely must exercise a real command end to end, give it a throwaway
home rather than your own — and account for all five paths. `SUBROUTER_STATE_DIR`,
`SUBROUTER_CLOUD_CONFIG`, and `CODEX_HOME` fall back to `HOME` when unset, but
an exported host value OVERRIDES that fallback and punches straight through
your `HOME` sandbox, so clear or re-point each one explicitly:

    env -u SUBROUTER_STATE_DIR -u SUBROUTER_CLOUD_CONFIG -u CODEX_HOME \
      HOME=$(mktemp -d) CLAUDE_CONFIG_DIR=$(mktemp -d) sr setup --plan

Prefer a Go test around the writer over running the CLI at all. And when a
change touches `broker.Config.Validate`, remember that tightening it
reclassifies existing on-disk configs as invalid; see the token-preservation
tests in `cmd/subrouter/cloud_mode_test.go`.

## The deliverable is a command the owner can run on their Mac

Work is not done when the server is correct. It is done when there is a command
the owner can paste into their own terminal, on their own machine, and see the
thing work.

Every handoff states, in this order:

1. The exact command(s) to run locally. No `ssh`, no `gcloud compute ssh`, no
   admin token, no "first export this". If onboarding needs those, onboarding is
   the bug.
2. What they should see when it works.
3. Anything that is *not* runnable by them, named explicitly, with the reason.

Before claiming something works, run it the way they would: from a client machine,
through the public endpoint, as a user without privileged credentials. Verifying
from inside the VM, over SSH, or with an admin token proves the server works and
says nothing about whether anyone can use it. Those are different claims and
only the second one is the deliverable.

An interactive OAuth login is the one thing an agent genuinely cannot complete.
When a change depends on it, say so up front rather than at the end of a long
report, because that sentence is the difference between them testing it now and
them discovering they cannot after reading everything else.

If a change cannot be exercised from their machine at all, say that plainly in the
first line of the handoff. "Deployed and verified server-side, not yet testable
by you, because X" is an acceptable status. Implying it is ready when it is not
wastes the one thing they cannot get back.

## Never report a green suite you did not actually see

`main` was broken by a change whose test run was reported as passing. The
command was:

```
go test ./... 2>&1 | grep -vE '^ok|no test files' | head -5; echo SUITE_OK
```

Three defects, all in the verification rather than the code. A pipeline's exit
status is its last command, so `head` masked the failure. `echo` was joined with
`;` rather than `&&`, so the success marker printed unconditionally. And
`head -5` was consumed by unrelated install output, so the `--- FAIL` line was
never displayed.

So: never print a success marker that is not gated on the exit status, never
truncate test output in a way that can hide a failure line, and grep *for*
`FAIL` rather than filtering `ok` away. Prefer:

```
go test ./... > /tmp/test.log 2>&1 && echo PASS || { echo FAIL; grep -E '^(---|FAIL|panic)' /tmp/test.log | head -20; }
```

## Never merge before the run finishes

The same change reached `main` because it was merged while its CI run was still
going, and the next PR was merged on top of a run that had already failed. A
local pass is not a merge signal, and a queued run is not a passing run.

`main` has no merge queue, so `gh pr merge` lands the pull request on `main`
at once. Wait for the pull request's whole run to complete and pass, then merge
exactly the head that passed, and check that it merged:

```
gh pr checks <PR> --repo discordwell/subrouter --watch --fail-fast
gh pr merge <PR> --repo discordwell/subrouter --rebase --match-head-commit "$(gh pr view <PR> --repo discordwell/subrouter --json headRefOid --jq .headRefOid)"
gh pr view <PR> --repo discordwell/subrouter --json state,mergedAt
```

Where `glaeda-gh` is installed, wait on the checks with it instead of polling
`gh`. Every session on a machine shares one GitHub API quota, and `glaeda-gh`
is the one poller that serves all of them. It exits 1 at the first failed
check:

```
glaeda-gh wait pr discordwell/subrouter#<PR> --sha "$(git rev-parse HEAD)"
```

Update the branch only for a real conflict or for a failure that comes from
`main`. When a branch does need `main`, merge it locally:

```
git fetch origin && git merge origin/main && git push
```

If CI is red on `main`, fixing it comes before any other work, including work
that was already in progress.

## Commit messages

One plain sentence of at most 72 characters, with no trailers such as `Co-Authored-By`. Attribution in the pull request body is fine.

## When to stop, and what stopping means

Stop only when the next step needs something only the owner can supply:

- **Their identity.** A browser OAuth login, a 2FA prompt, a Slack invite, an
  approval that must be made as them.
- **Their judgment on the product.** Does this feel right, is this the UX we want,
  should this be the default. That is dogfooding, and it is the only kind of
  review worth their time.
- **Their authority.** Spending money, deleting customer data, publishing
  something public, anything irreversible that affects other people.
- **Their hardware.** A physical device, a cable, a machine that is not reachable.

Do not stop for anything else. Verification, CI runs, PR review, deployment,
cleanup, monitoring, infrastructure naming, or a choice between two reasonable
options are all the agent's job. When two options are defensible, pick the
better one, say which and why in one sentence, and keep going. A question that
the filesystem, the API, or a test could answer is not a question for them.
If a check, deployment, or background command is still queued or running,
monitor it to a completed success or failure instead of handing the wait to
them.

Never ask them to run a verification command. If a command proves the work, run
it and report the output. Never ask them to review a pull request; if the code
needs a second opinion, that is what review bots and tests are for.

When stopping is genuinely warranted, the handover is an invitation to use the
product, not a checklist:

- one command that exercises the thing, copy-pasteable, that works from their
  machine with no ssh, no admin token, and no environment setup
- what they should see, in one line
- the single question being asked, if there is one
- anything still unverified, named as such

"Review PR 118 and confirm CI is green" is homework. "Run `sr login`, you should
get a browser prompt and land back at a shell that says which team you are in"
is a handover.

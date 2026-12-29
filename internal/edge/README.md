# The net

`go test -short ./internal/edge` runs the whole program against made-up providers, and fails when a promise of [docs/design/promises.md](../../docs/design/promises.md) breaks. It reaches no real provider, login or daemon. A **story** is a fixed play with a tape. A **world** is a day made up from a number.

With `-short` it plays in minutes what each push plays: every story but the long ones, and one world of each kind. Without it, and with `-timeout 60m`, it plays all of them, five worlds of each kind, and one of each kind twice. Each night `.github/workflows/big.yml` plays 25.

On Linux the run needs a network of its own: `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0`.

## Add a story

1. **Write it** into the list of a file that is about the same thing: `scenarios_test.go` one machine, `boxes_test.go` a laptop and its boxes, `logins_test.go`, `fable_test.go`, `resets_test.go`, `record_test.go` what the pages say, `installed_test.go` the program with its supervisor.

   ```go
   {"a-chat-leaves-a-spent-account", virtual, func(s *Stage) {
   	mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")}) // a laptop and a box, with an account each
   	c := mac.chat("s1", opus)
   	c.turn() // goes to b1, whose week is lost first
   	s.set("b1", func(a *Account) { a.Week = 100 }) // what its provider thinks from now on
   	s.say("b1 has used up its week")
   	c.turn()
   }},
   ```

2. **Play it:** `go test ./internal/edge -v -run 'TestScenarios/^a-chat-leaves-a-spent-account$'`. It is red, since it has no tape, and shows the one that it made. Read that: is each line what a person should get? Then the same command with `-update` writes `testdata/a-chat-leaves-a-spent-account.tape`.
3. **See it fail:** plant the fault that it is there for (below). A story that no fault turns red goes.
4. **Name it** under its promise in `docs/design/promises.md`.

The judge looks at every turn and every login by itself. Call `s.judge.broke(promise, "what happened")` for what it can't know: the promises stand in `judge_test.go`. The tape is for the rest, so let it say results and not transcripts.

| Word | What it does |
|---|---|
| `s.lab.machine("mac")`, `.box()`, `s.lab.rented`, `.tunnelled` | a computer with a daemon; with a public door; one with a relay and no accounts; one with a plain tunnel |
| `m.up()`, `restart`, `deploy`, `lid(d)`, `leaves()` | starts, starts anew, is updated under its turns, sleeps, has no more part in the story |
| `m.hold(accounts...)`, `m.knows(boxes...)` | gives a machine accounts, and tells it of its boxes |
| `s.daemon(name)` | a machine alone that is up already, and the only one that a `real` or `both` story can have |
| `liked`, `disliked` | an account that chats go to first, and one that they go to when they must. Give an `Account` of your own a `Week` (percent used, not left) and `WeekRolls`: a new chat goes where most of a week is lost soonest |
| `m.settle()` | the daemon reads its accounts now. Else it learns of `s.set` by its next reading or a chat's answer |
| `m.chat(name, model, headers...)`, `turn`, `SocketTurn`, `until(pause, tries)` | a conversation, its next turn, one on Codex's socket, one that its agent sends again. `c.pin` names an account; the other fields stand at `Chat` |
| `s.set(name, change)`, `a.Next = []Answer{...}` | what the provider thinks of an account, and its next answers |
| `s.lab.off`, `refuses`, `closed`, `lose` | a machine is silent, refuses, a way is shut for a while, connections break |
| `m.says(args...)`, `m.tries(args...)` | runs `sr` there |
| `s.say`, `s.quietly(play)` | writes on the tape, and plays without it |
| `s.watch(m)` | somebody reads the usage page every minute, and the judge compares |

`virtual` is the usual way to run: the clock jumps over `time.Sleep`, and a daemon costs about two seconds for each day that it lives through. `real` and `both` run the built program in real time, for what the lab leaves out. Keep a story under three seconds. One that has to take over ten says `long` in place of `virtual`, and no push plays it.

## Read a red one

- `broken: warm-chat-stays: ...` is a promise, with the turn and the time in the lab, whose clock begins on 2000-01-01. If the program was right, the judge does not know your situation yet: `judged` in `client_test.go`.
- `another tape than ...` shows lines that went (`-`) and came (`+`). If they are right, `-update`, and the pull request shows them.
- `what-the-daemon-asks-by-itself` has another tape when the daemon sends a provider something new, more often or in other words. That is for the owner to allow, so ask before `-update`.
- `it wrote to a path that is not whole`: a path that was meant for a made-up machine is a relative one.
- To look closer: `go test ./internal/edge -v -run TestScenarios -kind NAME -seed 1` keeps the folder that it prints. In there is one for the play, such as `v15`, with the `tape`, and with `m1/log`, `m2/log` for the machines in the order in which they were made, each with its home.

## Worlds

A world draws accounts, chats and mishaps from its number, and the same number gives the same world. `-run TestWorlds -kind two-boxes -worlds 25` plays the numbers 1 to 25, with `-from 26` the next ones, and `-seed 7` that one again. New numbers also find what was broken before your change, as 9 of 292 did on 2026-12-29, so play a red one on main as well. With `-short` only the third number is played. The kinds stand in `worlds_test.go`. A failure prints the command that plays it. `testdata/known-breaks` lists what breaks today: a line goes when it is mended, and none comes.

## Plant a fault

    git diff FILE > /tmp/f.patch && git checkout -- FILE     # once you have broken FILE of the program by hand
    EDGE_FAULT=/tmp/f.patch go test ./internal/edge -v -run 'TestScenarios/^NAME$'

The path is a whole one. The first line of the run names the fault: no such line, no fault. `plant.sh <folder>` plants every patch of a folder in turn and says which the net sees.

`EDGE_OLD=<commit>` lets the stories of `updates_test.go` go from that build to this one and back, and `EDGE_UPSTREAM=<commit>` and `EDGE_RELEASE=<commit>` those of `upstream_test.go` from the program that this one was forked from and from the last release. `big.yml` names all three. `EDGE_PROFILE=1` with `-seed` keeps a processor profile beside the folder of the play.

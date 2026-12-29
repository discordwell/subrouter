# Contributing

Small changes are welcome. What would help the [original project](https://github.com/manaflow-ai/subrouter) too is best sent there.

## The most useful thing

If you have a plan or a key that is not from Claude or Codex, try it, and write into [Providers](docs/providers.md) what happened. That page says what nobody has seen yet.

## Build

You need Go 1.26, and on a Mac the Xcode command-line tools.

```bash
make build                                                # on a Mac: bin/subrouter, signed for this machine
CGO_ENABLED=0 go build -o bin/subrouter ./cmd/subrouter   # on Linux
```

Do not try your build against your own setup. `sr setup`, `sr login`, `sr storage` and `subrouter serve` write into the files that your running agents sign in with. [AGENTS.md](AGENTS.md#never-run-this-projects-own-commands-against-your-host) shows how to give a command a home folder of its own.

## Test

```bash
go test -short ./internal/edge                   # the whole program against made-up providers, in two minutes
./deploy/docker/test.sh -short ./...             # every quick test, in a container without a network. Without -short all of them
./deploy/docker/test.sh ./cmd/subrouter -run TestPlot
./deploy/docker/test.sh ops ./deploy/tests       # the scripts in ops/
(cd ops && go test ./docscheck ./publiccheck)    # names and links in documents, private addresses
```

On a Mac run no other package with a plain `go test`. Some reach your Keychain and your running daemon. The quick tests run on GitHub at each push, and all of them each night.

`internal/edge` tells you most. A story there plays several machines, updates and lost connections, and writes down what a user would see. If your change is meant to alter that, run it with `-update` and show the difference.

**When to write a test:** when somebody could change one thing rightly and break something far away that they could not have known. Or for a promise to a user, or a fault that somebody met. Go in where a user does, and see the test fail without your change. No test of a constant or of a wording.

## Where things are

| Path | What it holds |
|---|---|
| `cmd/subrouter` | the commands, and the start of the daemon. Each command is one row in `commands.go`, which the help, Tab and "Did you mean" read |
| `internal/proxy` | one request from its arrival to its answer |
| `internal/relay` | the front, which brings a request to the right machine and waits |
| `internal/budget`, `selectacct` | which account comes first |
| `session` | which account each conversation has |
| `internal/agents`, `internal/accounts` | logins and saved resets |
| `internal/config` | the settings |
| `internal/models/table.go` | every model, with its price. A new one is one row |
| `internal/providers` | the providers beside Claude and Codex. A new one is [one row](docs/provider-adapters.md) |
| `internal/edge` | the test of the whole |
| `ops` | tools and scripts, a Go module of its own |
| `docs` | the documents. `docs/design/promises.md` says what has to hold |

A comment such as `PATCHES §72` points into [ops/PATCHES.md](ops/PATCHES.md), a long diary of why things are as they are.

## Send a change

- One thing in each pull request. Say what was wrong, what you changed, and how you know that it works.
- Correct the document that your change makes wrong. Add a line to the [changelog](CHANGELOG.md) if a user would notice.
- The first line of a commit is one plain sentence of at most 72 characters.
- Your work comes under the [MIT license](LICENSE) of this repository.

**Everything here is public.** Never commit the name or address of a real account, a host name, a token or a path in your home folder. Take `alice@example.com`, `203.0.113.10`, `100.64.0.10`, `box` and `laptop`. The [hooks](ops/hooks/README.md) stop a commit that has such a value of your machine:

```bash
git config core.hooksPath "$(git rev-parse --show-toplevel)/ops/hooks"
```

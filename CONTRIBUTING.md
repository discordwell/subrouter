# Contributing

Bug reports and small, focused pull requests are welcome. For a larger change, open an issue first, so that we can agree on the shape before you write it.

A change that would also help [upstream](https://github.com/manaflow-ai/subrouter) is best sent there. This fork merges upstream's commits.

## Build

You need Go 1.26 or newer.

```bash
make build                                             # on a Mac: bin/subrouter, signed for this machine
CGO_ENABLED=0 go build -o bin/subrouter ./cmd/subrouter   # on Linux
```

**Do not try a command of your build against your own setup.** `sr setup`, `sr login`, `sr server use` and `subrouter serve` rewrite the files that your running agents sign in with. [AGENTS.md](AGENTS.md#never-run-this-projects-own-commands-against-your-host) shows how to run one with a home folder of its own.

## Test

Run the tests in Docker. The container never sees your home folder and has no network:

```bash
make docker-test                                       # everything
./deploy/docker/test.sh ./selectacct                   # one package
./deploy/docker/test.sh ./cmd/subrouter -run TestPlot
ops/bin/sr-local-ci --docker deploy                    # the deploy scripts in ops/
```

Do not run plain `go test` on `./cmd/subrouter`, `./internal/proxy`, `./internal/agents/claude` or in `ops/` on a Mac. Those tests can reach your Keychain and your running daemon.

After a change to a document, run the checks on names, links and private addresses:

```bash
docker run --rm -e GOCACHE=/tmp/go-cache -e GOPATH=/tmp/go -v "$PWD:/src:ro" -w /src/ops golang:1.26-bookworm \
  sh -c 'git config --global --add safe.directory /src && go test -count=1 ./docscheck ./publiccheck ./skills'
```

The command needs a plain clone. In a `git worktree`, the container cannot see the repository's history.

## Where things are

| Path | What it holds |
|---|---|
| `cmd/subrouter` | The command line, and the start of the daemon. |
| `internal/proxy` | One request from arrival to answer: selection, failover, holds, peers and the HTTP routes. |
| `selectacct` | The ranking of accounts. |
| `session` | Which account each conversation has. |
| `internal/agents`, `internal/accounts` | Logins: reading, refreshing and storing them. |
| `internal/budget`, `internal/poolsim` | The budget model, and the simulator that judges it. |
| `internal/burnpace`, `internal/agentrun`, `internal/relay` | `sr plot`, `sr agent` and `subrouter relay`. |
| `ops` | Tools, deploy scripts and their tests, in a Go module of their own. |

[The design notes](docs/README.md#design) explain the parts that are hard to read from the code.

## A pull request

- One change in each. Say what was wrong, what you changed, and how you know that it works.
- A bug that a person met comes with a test that fails without the fix.
- Update the document that your change makes wrong. Add a line to [CHANGELOG.md](CHANGELOG.md) when a user would notice.
- A commit subject is one plain sentence of at most 72 characters.
- Your contribution is under the repository's [MIT license](LICENSE).

**The repository is public.** Never commit a real account name, email, host name, tailnet or public address, token, or a path under your home folder. Use `alice@example.com`, `100.64.x.x`, `203.0.113.x`, `box` and `laptop`. The [hooks](ops/hooks/README.md) refuse a commit with a private value that they can find on your machine:

```bash
git config core.hooksPath "$(git rev-parse --show-toplevel)/ops/hooks"
```

## Draw the pictures again

The pictures in the README are the output of `sr status` and `sr plot` on invented accounts. After a change to either command, draw them again:

```bash
sh docs/images/draw.sh
```

It needs Go and Docker. The accounts are in [`docs/images/draw.go`](docs/images/draw.go).

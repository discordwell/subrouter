# Let one agent start another

`sr agent` starts Claude Code or Codex in its own unmodified CLI, through the pool, and prints the answer as one JSON object. A Claude agent can start a Codex agent with it, and a Codex agent a Claude one:

```bash
sr agent codex -m gpt-6-luna -e low -f brief.md
```

```json
{
 "id": "codex-d4cf55",
 "turn": 1,
 "status": "done",
 "answer": "heron",
 "cli": "codex",
 "model": "gpt-6-luna",
 "effort": "low",
 "access": "read",
 "dir": "/work",
 "conversation": "01900000-0000-7000-8000-000000000001",
 "accounts": ["you@example.com"],
 "usage": {"input": 22794, "cached": 15202, "output": 41},
 "seconds": 24.8,
 "files": "/home/you/.subrouter/agents/codex-d4cf55/1",
 "next": "sr agent resume codex-d4cf55"
}
```

The agent may change nothing unless you pass `--access write` or `--access full`. It goes on when the command that started it ends. `sr agent wait` prints the result later, and `sr agent resume` asks the same agent something more with the same settings. `sr agent help` has the options and the exit codes.

It launches through the `claude` and `codex` shims that `ops/bin/claude-route install` sets up, on a Mac, and never uses your own login. An agent that runs in a sandbox needs one permission first ([Let one agent start another](../../ops/OPERATING.md#let-one-agent-start-another)).

  provider renews c1
  provider messages as a2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
$ sr status   [exit 0]

    Codex · Plus ($20) · % left
    Account         Week    5h  Rolls
    ──────────────  ────  ────  ─────
    c1@example.com   60%  100%  1d6h

    Claude · Max 20x ($200) · % left
    Account  Week  Fable    5h  Rolls   Resets       Status
    ───────  ────  ─────  ────  ──────  ───────────  ──────
    a1        80%   100%  100%  4d4h                 active
    a2        40%    20%  100%  20h29m  1 left DATE

    Total: 1 Codex, 2 Claude profiles (3 accounts)
$ sr list   [exit 0]

      c1@example.com  plus (added DATE)

    * = currently active in ~/.codex/auth.json
$ sr claude list   [exit 0]

    a1 (active)
      logged in. Its email and plan are not known, since Claude Code does not answer here

    a2
      logged in. Its email and plan are not known, since Claude Code does not answer here
$ sr codex list   [exit 0]

      c1@example.com  plus (added DATE)

    * = currently active in ~/.codex/auth.json
$ sr claude env a1   [exit 0]
    export CLAUDE_CONFIG_DIR=$HOME/.subrouter/codex/claude/a1-f55ff16f66f43360
$ sr nonsense   [exit 1]
    subrouter: unknown command "nonsense". subrouter help all shows every one
$ sr claude rename a1 work   [exit 0]
    Renamed "a1" to "work".
$ sr claude list   [exit 0]

    a2
      logged in. Its email and plan are not known, since Claude Code does not answer here

    work (active)
      logged in. Its email and plan are not known, since Claude Code does not answer here
$ sr claude remove a2   [exit 0]
    Removed Claude profile: a2
$ sr claude list   [exit 0]

    work (active)
      logged in. Its email and plan are not known, since Claude Code does not answer here
$ sr token mint laptop --role membership   [exit 0]
    KEY
    minted access token "laptop" (membership, KEY) in $HOME/.subrouter/access-tokens.json, expires TIME. It is shown once: store it now.
    Revoke with: subrouter token revoke laptop --sessions $HOME/.subrouter/sessions.json
$ sr token list   [exit 0]
    Access tokens in $HOME/.subrouter/access-tokens.json
    NAME     ROLE        STATE   PREFIX        CREATED     EXPIRES
    laptop   membership  active  KEY  DATE  DATE (89d left)
    the-lab  admin       active  KEY      DATE  DATE (999d left)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account work; x-subrouter-pool local)
read usage: a1 a2 c1

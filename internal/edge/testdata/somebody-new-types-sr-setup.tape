  provider messages as a1 (model claude-haiku-4-5)
  provider responses as c1 (model gpt-5.6-sol)
$ sr setup --no-background
    Subrouter will:
      - run in this terminal, for as long as it is open (as you asked)
      - open your browser to sign in to Claude Code; the login that it has stays as it is
      - have Claude Code answer one short message through it
      - open your browser to sign in to Codex; the login that it has stays as it is
      - have Codex answer one short message through it
    
    Enter to start, q to leave everything as it is:
    
    Subrouter runs at http://127.0.0.1:PORT/v1.
    Opening Claude OAuth login...
    Authorize in the browser, then paste the code back here.
    
    Opening the browser
    
    Added Claude profile "a1@example.com". (a1@example.com)
    
      sr claude switch a1@example.com
      sr claude run a1@example.com
    Asking Claude Code for one short answer ...
    Claude Code answered, on a1@example.com. While this stays open: /subrouter claude
    Opening isolated Codex OAuth login...
    
    Added Codex account c1@example.com (Plus ($20)) to this machine's pool.
    Your own Codex login (~/.codex) was not touched.
    See it with: subrouter status
    Asking Codex for one short answer ...
    Codex answered, on c1@example.com. While this stays open: /subrouter codex
    
    Subrouter runs in this terminal until you end it with Ctrl-C. The next time: /subrouter setup --no-background
  provider messages as a1 (model claude-haiku-4-5)
  provider responses as c1 (model gpt-5.6-sol)
$ sr setup --no-background
    Subrouter will:
      - run in this terminal, for as long as it is open (as you asked)
      - have Claude Code answer one short message through it
      - have Codex answer one short message through it
    
    Enter to start, q to leave everything as it is:
    
    Subrouter runs at http://127.0.0.1:PORT/v1.
    Asking Claude Code for one short answer ...
    Claude Code answered, on a1@example.com. While this stays open: /subrouter claude
    Asking Codex for one short answer ...
    Codex answered, on c1@example.com. While this stays open: /subrouter codex
    
    Subrouter runs in this terminal until you end it with Ctrl-C. The next time: /subrouter setup --no-background
  provider messages as a1 (model claude-haiku-4-5)
$ sr setup claude --no-background
    Subrouter will:
      - run in this terminal, for as long as it is open (as you asked)
      - have Claude Code answer one short message through it
    
    Enter to start, q to leave everything as it is:
    
    Subrouter runs at http://127.0.0.1:PORT/v1.
    Asking Claude Code for one short answer ...
    Claude Code got no answer through Subrouter: each account is at its limit. /subrouter status says until when.
    ~/.claude/settings.json was not changed, so it works as before. When that is mended: /subrouter setup claude
read usage: a1 c1

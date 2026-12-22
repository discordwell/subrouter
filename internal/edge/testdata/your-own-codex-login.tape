  provider renews copper
you use another account in ~/.codex, and run sr import
Imported account: yours@example.com
yours@example.com is your own Codex login (~/.codex), so the pool does not serve it. To give the pool its own login for it: subrouter codex add yours@example.com
  provider renews copper
  provider responses as copper (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from copper (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
your own Codex renews its login
  provider renews copper
  provider responses as copper (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from copper (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
your own Codex renews its login
  provider renews copper
  provider responses as copper (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from copper (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
your own Codex renews its login
you hand copper to your own Codex
Switched to copper@example.com
copper@example.com is now your own Codex login (~/.codex), so the pool no longer serves it. To give the pool its own login for it: subrouter codex add copper@example.com
Restart any running Codex sessions to use the new account.
turn x1 gpt-5.6-codex -> 503 "subrouter: the login of account \"codex-owner-HASH\" and of account \"codex-owner-HASH\" cannot be used on the machine that holds it (your own Codex (~/.codex) may be using it, and two" (x-subrouter-reason login_unusable)
your own Codex renews its login
turn x1 gpt-5.6-codex -> 503 "subrouter: the login of account \"codex-owner-HASH\" and of account \"codex-owner-HASH\" cannot be used on the machine that holds it (your own Codex (~/.codex) may be using it, and two" (x-subrouter-reason login_unusable)
your own Codex renews its login
turn x1 gpt-5.6-codex -> 503 "subrouter: the login of account \"codex-owner-HASH\" and of account \"codex-owner-HASH\" cannot be used on the machine that holds it (your own Codex (~/.codex) may be using it, and two" (x-subrouter-reason login_unusable)
your own Codex renews its login
sr status says, <nil>:
Codex                                   
Account             Resets   Status     
──────────────────  ───────  ───────────
copper@example.com  unknown  not serving
yours@example.com   unknown  not serving

  copper@example.com does not serve the pool: it is your own Codex login (~/.codex). Its usage is not read, since the copy here has run out and only Codex renews that login. Give the pool its own login: subrouter codex add copper@example.com
  yours@example.com does not serve the pool: it came from your own Codex login (~/.codex). Its usage is not read, since the copy here has run out and only Codex renews that login. Give the pool its own login: subrouter codex add yours@example.com
  All at once: subrouter codex migrate-isolation

Total: 2 Codex (2 accounts)
is your own Codex still signed in: true
read usage: copper yours

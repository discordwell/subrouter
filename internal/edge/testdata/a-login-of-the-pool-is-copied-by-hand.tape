  provider renews copper
somebody copied copper's login from the pool into ~/.codex, and works with it
turn x1 gpt-5.6-codex -> 503 "subrouter: the login of account \"codex-owner-HASH\" cannot be used on the machine that holds it (your own Codex (~/.codex) may be using it, and two that renew one login end it; re-add it with 'sr add codex'), and no other account took this t" (x-subrouter-reason login_unusable)
turn x1 gpt-5.6-codex -> 503 "subrouter: the login of account \"codex-owner-HASH\" cannot be used on the machine that holds it (your own Codex (~/.codex) may be using it, and two that renew one login end it; re-add it with 'sr add codex'), and no other account took this t" (x-subrouter-reason login_unusable)
turn x1 gpt-5.6-codex -> 503 "subrouter: the login of account \"codex-owner-HASH\" cannot be used on the machine that holds it (your own Codex (~/.codex) may be using it, and two that renew one login end it; re-add it with 'sr add codex'), and no other account took this t" (x-subrouter-reason login_unusable)
sr status says, <nil>:
Codex                                   
Account             Resets   Status     
──────────────────  ───────  ───────────
copper@example.com  unknown  not serving

  copper@example.com does not serve the pool: it holds the same login as your own Codex login (~/.codex). Its usage is not read, since the copy here has run out and only Codex renews that login. Give the pool its own login: subrouter codex add copper@example.com
read usage: copper

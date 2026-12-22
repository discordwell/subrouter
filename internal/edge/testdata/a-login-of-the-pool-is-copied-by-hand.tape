  provider renews copper
somebody copied copper's login from the pool into ~/.codex, and works with it
turn x1 gpt-5.6-codex -> 503 "refresh selected account: stored Codex credential is not proven isolated from interactive auth; re-add or repair it with an isolated Codex login" (x-subrouter-reason account_selection)
turn x1 gpt-5.6-codex -> 503 "subrouter: codex refused the login of account \"codex-owner-HASH\" (re-add it with 'sr add codex'), and no other account took this turn" (x-subrouter-reason login_refused)
turn x1 gpt-5.6-codex -> 503 "subrouter: codex refused the login of account \"codex-owner-HASH\" (re-add it with 'sr add codex'), and no other account took this turn" (x-subrouter-reason login_refused)
sr status says, <nil>:
Codex                                   
Account             Resets   Status     
──────────────────  ───────  ───────────
copper@example.com  unknown  not serving

  copper@example.com does not serve the pool: it holds the same login as your own Codex login (~/.codex). Its usage is not read, since the copy here has run out and only Codex renews that login. Give the pool its own login: subrouter codex add copper@example.com
read usage: copper

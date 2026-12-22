  provider renews c1
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
OpenAI ends the token before its date, as after a change of the plan
0 minutes later
  provider refuses the login of a turn
turn x1 gpt-5.6-codex -> 503 "subrouter: codex refused the login of account \"codex-owner-HASH\" (re-add it with 'sr add codex'), and no other account took this turn" (x-subrouter-account codex-owner-HASH; x-subrouter-pool local; x-subrouter-reason login_refused)
1 minutes later
  provider refuses the login of a turn
turn x1 gpt-5.6-codex -> 503 "subrouter: codex refused the login of account \"codex-owner-HASH\" (re-add it with 'sr add codex'), and no other account took this turn" (x-subrouter-account codex-owner-HASH; x-subrouter-pool local; x-subrouter-reason login_refused)
  provider renews c1
15 minutes later
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
120 minutes later
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
read usage: c1

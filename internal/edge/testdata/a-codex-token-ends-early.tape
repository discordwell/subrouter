  provider renews c1
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
OpenAI ends the token before its date, as after a change of the plan
0 minutes later
  provider refuses the login of a turn
turn x1 gpt-5.6-codex -> 401 "{\"error\":{\"code\":\"token_expired\",\"message\":\"Provided authentication token is expired. Please try signing in again.\"}}" (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
1 minutes later
  provider refuses the login of a turn
turn x1 gpt-5.6-codex -> 401 "{\"error\":{\"code\":\"token_expired\",\"message\":\"Provided authentication token is expired. Please try signing in again.\"}}" (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider renews c1
15 minutes later
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
120 minutes later
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
read usage: c1

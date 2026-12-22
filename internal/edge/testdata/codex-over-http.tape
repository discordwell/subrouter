  provider renews c1
  provider renews c2
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
  provider responses as c2 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c2 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c2 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 429 usage_limit_reached: The usage limit has been reached (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
read usage: c1 c2

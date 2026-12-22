  provider renews c1
  provider renews c2
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
the five hours of both accounts were used up for ten minutes, and three minutes ago they rolled
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider responses as c2 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
read usage: a1 a2 c1 c2

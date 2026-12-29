  provider renews c1
  provider renews c2
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
turn s2 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 10m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider messages as a2 (model any Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1 (model any Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
the five hours of three accounts were used up for ten minutes, and two seconds ago they rolled
  provider messages as a1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
three minutes later the chats that live there go on
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
read usage: a1 a2 c1 c2

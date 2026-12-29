turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 10h30m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider messages as a1 (model claude-haiku-5)
turn s2 claude-haiku-5 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-haiku-5)
turn s2 claude-haiku-5 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
read usage: a0 a1 a2

  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider refuses the login of a turn
  provider messages as a2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
  provider messages as a2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
  provider refuses the login of a turn
turn s1 claude-opus-5-6 -> 401 authentication_error: invalid bearer token (x-subrouter-account a2; x-subrouter-pool local)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
read usage: a1 a2

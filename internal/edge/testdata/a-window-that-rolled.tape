turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 25m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider messages as a2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
both five-hour windows rolled two seconds ago
  provider messages as a1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
read usage: a1 a2

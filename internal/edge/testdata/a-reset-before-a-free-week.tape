turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 10h30m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider messages as a2 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
turn s2 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 10h10m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
read usage: a1 a2

  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after 60; x-subrouter-account a1; x-subrouter-pool local)
a1 waits for its five hours, and its login ends
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 2h10m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h50m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h30m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h10m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 50m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 30m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 10m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider refuses the login of a turn
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a1\" (re-auth it with 'sr claude addr a1'), and no other account took this turn" (x-subrouter-account a1; x-subrouter-pool local; x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a1\" (re-auth it with 'sr claude addr a1'), and no other account took this turn" (x-subrouter-reason login_refused)
read usage: a1

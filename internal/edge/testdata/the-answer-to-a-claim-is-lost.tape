  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
  provider claims week_reset_0 of a1, whose week was 100% used
turn s1 claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after HOURS; x-subrouter-account a1; x-subrouter-pool local)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 4d4h (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 4d4h (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 4d4h (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 4d4h (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
1 resets are left of two
read profile: a1
read usage: a1

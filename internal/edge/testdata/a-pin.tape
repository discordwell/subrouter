  provider messages as a1 (model claude-opus-5-6)
turn p-a1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a2 (model claude-opus-5-6)
turn p-a2 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
  provider messages as a2 (model claude-opus-5-6)
turn p-a2 claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after HOURS; x-subrouter-account a2; x-subrouter-pool local)
turn p-none claude-opus-5-6 -> 503 "requested account \"nobody\" not found" (x-subrouter-reason account_not_found)
read usage: a1 a2

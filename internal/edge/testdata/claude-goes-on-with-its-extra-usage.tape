  provider messages as a1 (model claude-opus-5-6)
turn x claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
nobody has a plan left, and a1 has extra usage:
turn x claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 4d4h (retry after Ns); set up here and not used, since it costs money by use: the extra usage of a Claude plan. \"sr config set pay_when_plans_are_spent extra_usage\" has turns go there once no plan has room" (retry-after 60; x-subrouter-reason pool_exhausted)
  he hears: no non-exhausted claude accounts available; next account frees up in 4d4h (retry after Ns); set up here and not used, since it costs money by use: the extra usage of a Claude plan. "sr config set pay_when_plans_are_spent extra_usage" has turns go there once no plan has room

turn x claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 4d4h (retry after Ns); set up here and not used, since it costs money by use: the extra usage of a Claude plan. \"sr config set pay_when_plans_are_spent extra_usage\" has turns go there once no plan has room" (retry-after 60; x-subrouter-reason pool_exhausted)
he said on, which is for keys: 503
he said extra_usage:
  provider messages as a1 (model claude-opus-5-6)
  a turn costs money as extra usage of a1
turn x claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-claude-extra-usage true; x-subrouter-pool local)
  provider messages as a1 (model claude-fable-5-2)
  a turn costs money as extra usage of a1
turn y claude-fable-5-2 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-claude-extra-usage true; x-subrouter-pool local)
sr status: a1 ... on extra usage
the box has a plan again:
  provider messages as b1 (model claude-opus-5-6)
turn x claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
it has none any more, and a1 has a saved reset, which may be used:
  provider claims saved of a1, whose week was 100% used
  provider messages as a1 (model claude-opus-5-6)
turn x claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
that week is gone too, and the last of the extra usage goes:
  provider messages as a1 (model claude-opus-5-6)
  a turn costs money as extra usage of a1
turn x claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-claude-extra-usage true; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
  a turn costs money as extra usage of a1
turn x claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-claude-extra-usage true; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
  a turn costs money as extra usage of a1
turn x claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-claude-extra-usage true; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
  a turn costs money as extra usage of a1
turn x claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-claude-extra-usage true; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn x claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after 60; x-subrouter-account a1; x-subrouter-pool local)
turn x claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 4d4h (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
he has bought more, and looks at sr status:
  provider messages as a1 (model claude-opus-5-6)
  a turn costs money as extra usage of a1
turn x claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-claude-extra-usage true; x-subrouter-pool local)
read profile: a1
read usage: a1 b1

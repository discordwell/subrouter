  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
a2 has used up its week. Anthropic puts a1 on hold, and then its token runs out
  provider messages as a2 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a2 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a2 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider has a1 on hold and does not renew it
  provider messages as a2 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
turn s1 claude-opus-5-6 -> 503 "refresh selected account: Claude OAuth refresh failed: 403 Forbidden: {\"error\":{\"message\":\"account_on_hold: this account is restricted\",\"type\":\"account_on_hold\"}}" (x-subrouter-reason account_selection)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 3m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "refresh selected account: Claude OAuth refresh failed: 403 Forbidden: {\"error\":{\"message\":\"account_on_hold: this account is restricted\",\"type\":\"account_on_hold\"}}" (x-subrouter-reason account_selection)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 3m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider messages as a2 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "refresh selected account: Claude OAuth refresh failed: 403 Forbidden: {\"error\":{\"message\":\"account_on_hold: this account is restricted\",\"type\":\"account_on_hold\"}}" (x-subrouter-reason account_selection)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 3m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
read usage: a1 a2

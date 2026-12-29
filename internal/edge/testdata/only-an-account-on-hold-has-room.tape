  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
a2 has used up its week. Anthropic puts a1 on hold, and then its token runs out
  provider messages as a2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider has a1 on hold and does not renew it
  provider messages as a2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 5d19h (retry after Ns); claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 5d19h (retry after Ns); claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 5d19h (retry after Ns); claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 5d19h (retry after Ns); claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider messages as a2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 5d18h (retry after Ns); claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 5d18h (retry after Ns); claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
read usage: a1 a2

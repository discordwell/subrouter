  provider messages as a0 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from a0 (x-subrouter-account a0; x-subrouter-pool local)
  provider messages as a0 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after 60; x-subrouter-account a0; x-subrouter-pool local)
a0 waits for its five hours, and its login ends
turn s0 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a0\" (re-auth it with 'sr claude addr a0'), and no other account took this turn" (x-subrouter-reason login_refused)
  provider refuses to renew a0
turn s0 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a0\" (re-auth it with 'sr claude addr a0'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s0 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a0\" (re-auth it with 'sr claude addr a0'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s0 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a0\" (re-auth it with 'sr claude addr a0'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s0 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a0\" (re-auth it with 'sr claude addr a0'), and no other account took this turn" (x-subrouter-reason login_refused) (and on)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after 60; x-subrouter-account a1; x-subrouter-pool local)
a1 waits for its five hours, and Anthropic puts it on hold, and then its token runs out
  provider messages as a1 (model any Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1 (model any Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1 (model any Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h44m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it (and on)
read usage: a0 a1

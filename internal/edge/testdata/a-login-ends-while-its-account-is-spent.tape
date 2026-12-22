  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after 60; x-subrouter-account a1; x-subrouter-pool local)
a1 waits for its five hours, and its login ends
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a1\" (re-auth it with 'sr claude addr a1'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a1\" (re-auth it with 'sr claude addr a1'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a1\" (re-auth it with 'sr claude addr a1'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a1\" (re-auth it with 'sr claude addr a1'), and no other account took this turn" (x-subrouter-reason login_refused) (and on)
read usage: a1

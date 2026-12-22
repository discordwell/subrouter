  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider refuses the login of a turn
  provider messages as a2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
  provider messages as a2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
  provider refuses the login of a turn
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a1\" (re-auth it with 'sr claude addr a1') and of account \"a2\" (re-auth it with 'sr claude addr a2'), and no other account took this turn" (x-subrouter-account a2; x-subrouter-pool local; x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"a1\" (re-auth it with 'sr claude addr a1') and of account \"a2\" (re-auth it with 'sr claude addr a2'), and no other account took this turn" (x-subrouter-reason login_refused)
read usage: a1 a2

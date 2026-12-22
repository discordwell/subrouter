  provider messages as harbor (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from harbor (x-subrouter-account harbor; x-subrouter-pool local)
half of the list of Claude profiles is gone, while the daemon runs: 1 file
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"harbor\" (re-auth it with 'sr claude addr harbor') and of account \"meadow\" (re-auth it with 'sr claude addr meadow'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s2 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"harbor\" (re-auth it with 'sr claude addr harbor') and of account \"meadow\" (re-auth it with 'sr claude addr meadow'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"harbor\" (re-auth it with 'sr claude addr harbor') and of account \"meadow\" (re-auth it with 'sr claude addr meadow'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s2 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"harbor\" (re-auth it with 'sr claude addr harbor') and of account \"meadow\" (re-auth it with 'sr claude addr meadow'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"harbor\" (re-auth it with 'sr claude addr harbor') and of account \"meadow\" (re-auth it with 'sr claude addr meadow'), and no other account took this turn" (x-subrouter-reason login_refused)
turn s2 claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"harbor\" (re-auth it with 'sr claude addr harbor') and of account \"meadow\" (re-auth it with 'sr claude addr meadow'), and no other account took this turn" (x-subrouter-reason login_refused)
sr status says, <nil>:
No accounts configured. Run 'subrouter add' to add one.
read usage: harbor meadow

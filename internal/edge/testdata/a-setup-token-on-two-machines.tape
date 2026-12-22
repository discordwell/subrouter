  provider messages as harbor (model claude-fable-5)
sr claude add harbor: Verifying the token with Anthropic...

Added Claude profile "harbor" from a setup token.
Expires DATE (in 365 days). Re-run 'sr add claude harbor' before then; setup tokens do not renew.

  sr claude switch harbor
  sr claude run harbor <nil>
  provider messages as harbor (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from harbor (x-subrouter-account harbor; x-subrouter-pool local)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
sr claude push harbor box --copy: ✓ Copied Claude setup-token profile harbor to server box and switched local runs to the server pool. A setup token does not refresh, so the two copies do not race. <nil>
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream) (and on)
  provider renews meadow
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream) (and on)
  provider renews meadow
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream) (and on)
  provider renews meadow
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream) (and on)
  provider messages as harbor (model claude-opus-5-6; changed messages)
  provider messages as harbor (model claude-opus-5-6; changed messages)
a day later the laptop goes by the new login, the box by the new
  provider messages as harbor (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
sr status says, <nil>:
Local (this machine)

Claude · % left                                                     
Account  Plan            Week  Fable    5h  Rolls   Resets  Status  
───────  ──────────────  ────  ─────  ────  ──────  ──────  ────────
meadow   Max 20x ($200)    0%   100%  100%  2d12h           week out
harbor   unknown          80%   100%  100%  10h29m  n/a     active  

Server: box (http://100.64.0.2:31415)

Claude · % left                                   
Account  Week  Fable    5h  Rolls   Resets  Status
───────  ────  ─────  ────  ──────  ──────  ──────
harbor    80%   100%  100%  10h29m  n/a     active

Total: 3 Claude profiles (3 accounts)
somebody revokes the token
  provider refuses the login of a turn
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 2d12h (retry after Ns); claude refused the login of account \"harbor\" (re-auth it with 'sr claude addr harbor')" (retry-after 60; x-subrouter-account harbor; x-subrouter-pool local; x-subrouter-reason pool_exhausted)
sr status says, <nil>:
Local (this machine)

Claude · Max 20x ($200) · % left                   
Account  Week  Fable    5h  Rolls  Resets  Status  
───────  ────  ─────  ────  ─────  ──────  ────────
meadow     0%   100%  100%  2d12h          week out
harbor                             n/a     error   

  harbor [claude]: fable probe failed: 401 Unauthorized (re-add with: sr claude add harbor)

Server: box (http://100.64.0.2:31415)

Claude · % left                                   
Account  Week  Fable    5h  Rolls   Resets  Status
───────  ────  ─────  ────  ──────  ──────  ──────
harbor    80%   100%  100%  10h29m  n/a     active

Total: 3 Claude profiles (3 accounts)
read usage: meadow

turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 2h30m (retry after Ns); claude refused the login of account \"ended\" (re-auth it with 'sr claude addr ended')" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 2h29m (retry after Ns); claude refused the login of account \"ended\" (re-auth it with 'sr claude addr ended')" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider messages as hours (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as fable (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
$ sr status
    Claude · Max 20x ($200) · % left                             
    Account  Week  Fable    5h  Rolls  Resets  Status            
    ───────  ────  ─────  ────  ─────  ──────  ──────────────────
    kept      25%   100%  100%  3d18h          holdout           
    pinned    90%   100%  100%  3d8h           active            
    fable      0%     0%  100%  3d8h           week out          
    hours     60%   100%    0%  2d12h          5h out, back 2h28m
    spent      0%   100%  100%  2d2h           week out          
    ended                              ?       error             
    
      ended [claude]: fable probe failed: 401 Unauthorized (re-auth with: sr claude addr ended)
    
      not a fresh reading (the daemon's latest read failed or its sweep was cut; these show its last good one, up to 15 min old): fable, hours, spent
    
    Total: 6 Claude profiles (6 accounts)
read usage: ended fable hours kept pinned spent

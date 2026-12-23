  provider renews c1
  provider renews c2
  provider renews c3
c1 has a week and no five hours, c2 has both, and c3 costs money
  provider responses as c1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x2 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x3 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
the week of c1 is used up
  provider responses as c1 (model gpt-5.6-codex)
  provider responses as c2 (model gpt-5.6-codex)
turn x4 gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c2 (model gpt-5.6-codex)
turn x5 gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c2 (model gpt-5.6-codex)
turn x6 gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
so are the five hours of c2
  provider responses as c2 (model gpt-5.6-codex)
  provider responses as c3 (model gpt-5.6-codex)
turn x7 gpt-5.6-codex -> 200 hello from c3 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c3 (model gpt-5.6-codex)
turn x8 gpt-5.6-codex -> 200 hello from c3 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c3 (model gpt-5.6-codex)
turn x9 gpt-5.6-codex -> 200 hello from c3 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
the money of c3 is spent
  provider responses as c3 (model gpt-5.6-codex)
turn x10 gpt-5.6-codex -> 429 usage_limit_reached: Your workspace has reached its limit (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x11 gpt-5.6-codex -> 429 usage_limit_reached: The usage limit has been reached (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c2 (model gpt-5.6-codex)
turn x12 gpt-5.6-codex -> 429 usage_limit_reached: The usage limit has been reached (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
$ sr status
    Codex · % left                                                        
    Account         Plan              Week  5h  Rolls   Status            
    ──────────────  ────────────────  ────  ──  ──────  ──────────────────
    c3@example.com  self_serve_bu...    0%      16d16h  spend cap reached 
    c2@example.com  Plus ($20)         40%  0%  2d12h   5h out, back 2h54m
    c1@example.com  Plus ($20)          0%      1d6h    week out          
    
    Total: 3 Codex (3 accounts)
read usage: c1 c2 c3

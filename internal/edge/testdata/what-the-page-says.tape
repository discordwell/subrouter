  provider renews c1
  provider renews c2
in the beginning
    Codex · Plus ($20) · % left                 
    Account         Week   5h  Rolls  Resets    
    ──────────────  ────  ───  ─────  ──────────
    c2@example.com   92%       3d18h            
    c1@example.com   36%  69%  2d22h  1 left DATE
    
    Claude · Max 20x ($200) · % left                     
    Account  Week  Fable   5h  Rolls  Resets     Status  
    ───────  ────  ─────  ───  ─────  ─────────  ────────
    a2         0%    45%  97%  4d4h   1 +1F 1/3  week out
    a1        59%    77%  88%  1d6h              active  
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
somebody uses a1 and c1 elsewhere
    Codex · Plus ($20) · % left                               
    Account         Week   5h  Rolls  Resets      Status      
    ──────────────  ────  ───  ─────  ──────────  ────────────
    c2@example.com   92%       3d18h                          
    c1@example.com   29%  20%  2d22h  1 left DATE  5h burn high
    
    Claude · Max 20x ($200) · % left                     
    Account  Week  Fable   5h  Rolls  Resets     Status  
    ───────  ────  ─────  ───  ─────  ─────────  ────────
    a2         0%    45%  97%  4d4h   1 +1F 1/3  week out
    a1        48%    70%  40%  1d6h              active  
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
  provider messages as a2 (model the newest Fable)
Anthropic refuses the readings of a1
    Codex · Plus ($20) · % left                               
    Account         Week   5h  Rolls  Resets      Status      
    ──────────────  ────  ───  ─────  ──────────  ────────────
    c2@example.com   92%       3d18h                          
    c1@example.com   29%  20%  2d22h  1 left DATE  5h burn high
    
    Claude · Max 20x ($200) · % left                     
    Account  Week  Fable   5h  Rolls  Resets     Status  
    ───────  ────  ─────  ───  ─────  ─────────  ────────
    a2         0%    45%  97%  4d4h   1 +1F 1/3  week out
    a1        48%    70%  40%  1d6h              active  
    
      not a fresh reading (the daemon's latest read failed or its sweep was cut; these show its last good one, up to 15 min old): a1
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
a1 answers a turn, which says how much is used
    Codex · Plus ($20) · % left                               
    Account         Week   5h  Rolls  Resets      Status      
    ──────────────  ────  ───  ─────  ──────────  ────────────
    c2@example.com   92%       3d18h                          
    c1@example.com   29%  20%  2d22h  1 left DATE  5h burn high
    
    Claude · Max 20x ($200) · % left                     
    Account  Week  Fable   5h  Rolls  Resets     Status  
    ───────  ────  ─────  ───  ─────  ─────────  ────────
    a2         0%    45%  97%  4d4h   1 +1F 1/3  week out
    a1        45%    70%  40%  1d6h              active  
    
      not a fresh reading (the daemon's latest read failed or its sweep was cut; these show its last good one, up to 15 min old): a1
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
  provider messages as a2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
the daemon is updated
    Codex · Plus ($20) · % left                               
    Account         Week   5h  Rolls  Resets      Status      
    ──────────────  ────  ───  ─────  ──────────  ────────────
    c2@example.com   92%       3d18h                          
    c1@example.com   29%  20%  2d22h  1 left DATE  5h burn high
    
    Claude · Max 20x ($200) · % left                     
    Account  Week  Fable   5h  Rolls  Resets     Status  
    ───────  ────  ─────  ───  ─────  ─────────  ────────
    a2         0%    45%  97%  4d4h   1 +1F 1/3  week out
    a1        45%    70%  40%  1d6h   ?          active  
    
      not a fresh reading (the daemon's latest read failed or its sweep was cut; these show its last good one, up to 15 min old): a1
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
  provider messages as a2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
the daemon is restarted
    Codex · Plus ($20) · % left                               
    Account         Week   5h  Rolls  Resets      Status      
    ──────────────  ────  ───  ─────  ──────────  ────────────
    c2@example.com   92%       3d18h                          
    c1@example.com   29%  20%  2d22h  1 left DATE  5h burn high
    
    Claude · Max 20x ($200) · % left                     
    Account  Week  Fable   5h  Rolls  Resets     Status  
    ───────  ────  ─────  ───  ─────  ─────────  ────────
    a2         0%    45%  97%  4d4h   1 +1F 1/3  week out
    a1        45%    70%  40%  1d6h   ?          active  
    
      not a fresh reading (the daemon's latest read failed or its sweep was cut; these show its last good one, up to 15 min old): a1
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
  provider claims week_reset of a2, whose week was 100% used
the five hours of a1 have rolled
    Codex · Plus ($20) · % left                               
    Account         Week   5h  Rolls  Resets      Status      
    ──────────────  ────  ───  ─────  ──────────  ────────────
    c2@example.com   92%       3d16h                          
    c1@example.com   29%  20%  2d20h  1 left DATE  5h burn high
    
    Claude · Max 20x ($200) · % left                       
    Account  Week  Fable    5h  Rolls  Resets        Status
    ───────  ────  ─────  ────  ─────  ────────────  ──────
    a2       100%   100%   97%  4d2h   1 Fable 2/20        
    a1        45%    70%  100%  1d4h                 active
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
  provider claims fable_reset of a2, whose week was 0% used
the reset for the week of a2 is used
    Codex · Plus ($20) · % left                               
    Account         Week   5h  Rolls  Resets      Status      
    ──────────────  ────  ───  ─────  ──────────  ────────────
    c2@example.com   92%       3d16h                          
    c1@example.com   29%  20%  2d20h  1 left DATE  5h burn high
    
    Claude · Max 20x ($200) · % left         
    Account  Week  Fable    5h  Rolls  Status
    ───────  ────  ─────  ────  ─────  ──────
    a2       100%   100%   97%  4d2h         
    a1        45%    70%  100%  1d4h   active
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
  provider renews a1
  provider renews a2
  provider renews a1
  provider renews a2
  provider renews a1
  provider renews a2
the week of a1 has rolled
    Codex · Plus ($20) · % left                  
    Account         Week    5h  Rolls  Resets    
    ──────────────  ────  ────  ─────  ──────────
    c2@example.com   92%        2d11h            
    c1@example.com   29%  100%  1d15h  1 left DATE
    
    Claude · Max 20x ($200) · % left         
    Account  Week  Fable    5h  Rolls  Status
    ───────  ────  ─────  ────  ─────  ──────
    a1       100%   100%  100%  6d23h  active
    a2       100%   100%  100%  2d21h        
    
    Total: 2 Codex, 2 Claude profiles (4 accounts)
read profile: a2
read usage: a1 a2 c1 c2

  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
Anthropic puts off every renewal and every look at the limits. The box's token is good for another half an hour
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
sr status says, <nil>:
Local (this machine)

Claude · Max 20x ($200) · % left         
Account  Week  Fable    5h  Rolls  Status
───────  ────  ─────  ────  ─────  ──────
m1        40%   100%  100%  5d19h  active

Server: box (via this machine's peer link, https://198.51.100.2:8443)

Claude · Max 20x ($200) · % left                  
Account  Week  Fable    5h  Rolls   Resets  Status
───────  ────  ─────  ────  ──────  ──────  ──────
b1        70%   100%  100%  19h29m  ?       active

Total: 2 Claude profiles (2 accounts)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
the token has run out, and for some minutes it cannot be renewed
  provider is too busy to renew a login: 429
  provider is too busy to renew a login: 429
  provider messages as m1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
sr status says, <nil>:
Local (this machine)

Claude · Max 20x ($200) · % left         
Account  Week  Fable    5h  Rolls  Status
───────  ────  ─────  ────  ─────  ──────
m1        40%   100%  100%  5d19h  active

Server: box (via this machine's peer link, https://198.51.100.2:8443)

Claude                          
Account  Resets  Status         
───────  ──────  ───────────────
b1       ?       usage throttled

  b1 [claude]: Claude OAuth refresh failed: 429 Too Many Requests: {"error":{"message":"Overloaded","type":"overloaded_error"}} (re-auth on that server with: sr claude addr b1)

Total: 2 Claude profiles (2 accounts)
  provider renews b1
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
sr status says, <nil>:
Local (this machine)

Claude · Max 20x ($200) · % left         
Account  Week  Fable    5h  Rolls  Status
───────  ────  ─────  ────  ─────  ──────
m1        40%   100%  100%  5d19h  active

Server: box (via this machine's peer link, https://198.51.100.2:8443)

Claude · Max 20x ($200) · % left                  
Account  Week  Fable    5h  Rolls   Resets  Status
───────  ────  ─────  ────  ──────  ──────  ──────
b1        70%   100%  100%  19h19m  ?       active

Total: 2 Claude profiles (2 accounts)
read usage: b1 m1

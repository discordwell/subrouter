  provider messages as harbor (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from harbor (x-subrouter-account harbor; x-subrouter-pool local)
Renamed "harbor" to "lantern".
  provider messages as meadow (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from meadow (x-subrouter-account meadow; x-subrouter-pool local)
  provider renews meadow
  provider renews harbor
  provider messages as harbor (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from harbor (x-subrouter-account lantern; x-subrouter-pool local)
sr status says, <nil>:
Claude · Max 20x ($200) · % left          
Account  Week  Fable    5h  Rolls   Status
───────  ────  ─────  ────  ──────  ──────
meadow    40%   100%  100%  5d11h   active
lantern   70%   100%  100%  11h29m        

Total: 2 Claude profiles (2 accounts)
Removed Claude profile: lantern
  provider messages as meadow (model claude-opus-5-6)
turn s3 claude-opus-5-6 -> 200 hello from meadow (x-subrouter-account meadow; x-subrouter-pool local)
  provider messages as meadow (model claude-opus-5-6)
turn s3 claude-opus-5-6 -> 200 hello from meadow (x-subrouter-account meadow; x-subrouter-pool local)
sr status says, <nil>:
Claude · Max 20x ($200) · % left         
Account  Week  Fable    5h  Rolls  Status
───────  ────  ─────  ────  ─────  ──────
meadow    40%   100%  100%  5d11h  active
read usage: harbor meadow

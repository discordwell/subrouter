  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
b1 has too many requests at once and rests for half a minute, and the provider lets nobody in with b2
  provider messages as b1 (model claude-opus-5-6)
  provider refuses the login of a turn
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
read usage: b1 b2 m1

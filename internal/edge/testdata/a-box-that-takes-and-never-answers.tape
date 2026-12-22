  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn n0 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
a new chat has its answer within ten seconds: false
  provider messages as m1 (model claude-opus-5-6)
turn n1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
a new chat has its answer within ten seconds: true
  provider messages as m1 (model claude-opus-5-6)
turn n2 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
a new chat has its answer within ten seconds: true
read usage: b1 m1

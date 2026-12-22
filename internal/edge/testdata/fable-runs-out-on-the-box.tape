  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
the box has no Fable left, and the laptop's account has
  provider messages as b1 (model claude-fable-5-2)
  provider messages as m1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
now nobody has
  provider messages as m1 (model claude-fable-5-2)
  provider messages as m1 (model claude-opus-5-6; changed model)
turn s1 claude-fable-5-2 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
read usage: b1 m1

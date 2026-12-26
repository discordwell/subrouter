  provider messages as a (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a (x-subrouter-account a; x-subrouter-pool local)
  provider messages as a (model claude-opus-5-6)
  provider messages as b (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from b (x-subrouter-account b; x-subrouter-pool local)
  provider messages as a (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a (x-subrouter-account a; x-subrouter-pool local)
read usage: a b

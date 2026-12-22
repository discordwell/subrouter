  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
b1 has used up its five hours, and the chat goes on from another rented machine
  provider messages as b1 (model claude-opus-5-6)
  provider messages as d1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from d1 (x-subrouter-pool local)
then from the first one again
  provider messages as d1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from d1 (x-subrouter-pool local)
  provider messages as d1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from d1 (x-subrouter-pool local)
read usage: b1 c1 d1

  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
the box does not take the laptop's token any more
  provider messages as m1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
a new chat is served here: true
turn s1 claude-opus-5-6 -> no answer
the old one is not told to sign in: true
read usage: b1 m1

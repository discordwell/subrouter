  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
answered within a minute of its end: true
turn s1 claude-opus-5-6 -> 502 "upstream request failed"
sent on a connection that was dead already, and it took 10 minutes
  provider messages as a2 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
read usage: a1 a2
